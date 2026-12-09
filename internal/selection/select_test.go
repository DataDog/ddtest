package selection

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/DataDog/ddtest/internal/environment"
	"github.com/DataDog/ddtest/internal/framework"
	"github.com/DataDog/ddtest/internal/git"
	"github.com/DataDog/ddtest/internal/platform"
	"github.com/DataDog/ddtest/internal/settings"
	"github.com/DataDog/ddtest/internal/telemetry"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

// runSelect selects like the select command does after resolving the platform and framework.
func runSelect(t *testing.T, output string, out io.Writer) error {
	t.Helper()
	p, err := platform.DetectPlatform()
	require.NoError(t, err)
	fw, err := p.DetectFramework()
	require.NoError(t, err)
	return New(p, fw, telemetry.NoopClient()).Select(t.Context(), Options{Output: output}, out)
}

// fixturePackages is what the collector fixture's Python reports as installed.
const fixturePackages = `{"distributions":["ddtrace==4.16.1","pytest==9.1.1"],"plugins":{"ddtrace":"4.16.1","pytest":"9.1.1"}}`

const planRuntimeTags = `{"runtime.name":"CPython","runtime.version":"3.12.9","os.platform":"Linux","os.architecture":"x86_64","os.version":"worker"}`

func planTestSettings(t *testing.T) {
	t.Helper()
	// The inventory records the environment each test sets, not the one the test binary started with.
	original := collectionEnviron
	collectionEnviron = os.Environ
	t.Cleanup(func() { collectionEnviron = original })
	viper.Reset()
	viper.Set("runtime_tags", planRuntimeTags)
	settings.Init()
	git.ResetCheckout()
	environment.ResetCITags()
	t.Cleanup(func() { viper.Reset(); settings.Init(); git.ResetCheckout(); environment.ResetCITags() })
}
func planTestFile(t *testing.T, name, contents string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(name), 0755))
	require.NoError(t, os.WriteFile(name, []byte(contents), 0644))
}
func installCommandCollector(t *testing.T, status string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell")
	}
	planTestFile(t, "pytest.ini", "[pytest]\n")
	planTestFile(t, "tests/test_actual.py", "def test_actual(): raise AssertionError('must not execute')\n")
	planTestFile(t, "identities.json", `{"module":"actual.module","suite":"actual-suite","name":"actual-test","suiteSourceFile":"tests/test_actual.py"}`+"\n")
	planTestFile(t, "runtime.json", planRuntimeTags)
	planTestFile(t, "packages.json", fixturePackages)
	// Like ddtest's collection report plugin, the collector writes collection-report.json, when a test provides
	// one, to DDTEST_COLLECTION_REPORT, and records the plugins pytest would load.
	planTestFile(t, "collector/python", "#!/bin/sh\nif [ \"$1\" = -c ]; then case \"$2\" in *distributions*) cat packages.json > \"$3\";; *) cat runtime.json > \"$3\";; esac; exit 0; fi\nprintf '%s\\n' \"$@\" > arguments.txt\nprintf '%s\\n' \"$PYTEST_PLUGINS\" > plugins.txt\ncat identities.json > \"$DD_TEST_OPTIMIZATION_DISCOVERY_FILE\"\nif [ -n \"$DDTEST_COLLECTION_REPORT\" ] && [ -f collection-report.json ]; then cat collection-report.json > \"$DDTEST_COLLECTION_REPORT\"; fi\nexit "+status+"\n")
	require.NoError(t, os.Chmod("collector/python", 0755))
	viper.Set("command", "./collector/python -m pytest --maxfail=1 -c alternate.ini tests/test_actual.py::actual-test")
	settings.Init()
}

func TestSelectCollectsOriginalCommandAndSelectsRealIdentities(t *testing.T) {
	sha := planRepositoryFixture(t)
	planTestSettings(t)
	installCommandCollector(t, "0")
	planTestFile(t, ".testoptimization/runner/parallel-runners.txt", "saved worker plan")
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v2/libraries/tests/services/setting":
			_, _ = w.Write([]byte(`{"data":{"attributes":{"itr_enabled":true,"tests_skipping":true}}}`))
		case "/api/v2/ci/tests/skippable":
			requests++
			_, _ = w.Write([]byte(`{"data":[{"type":"suite","attributes":{"suite":"actual-suite","configurations":{"test.bundle":"actual.module"}}}]}`))
		case "/api/v2/ci/ddtest/test_suite_durations":
			_, _ = w.Write([]byte(`{"data":{"attributes":{"test_suites":{"actual.module":{"actual-suite":{"source_file":"tests/test_actual.py"}}}}}}`))
		default:
			_, _ = w.Write([]byte(`{"data":[]}`))
		}
	}))
	defer server.Close()
	t.Setenv("DD_CIVISIBILITY_AGENTLESS_ENABLED", "true")
	t.Setenv("DD_CIVISIBILITY_AGENTLESS_URL", server.URL)
	t.Setenv("DD_API_KEY", "fixture")
	t.Setenv("DD_INSTRUMENTATION_TELEMETRY_ENABLED", "false")
	var output bytes.Buffer
	require.NoError(t, runSelect(t, "selection.json", &output))
	var selection catalogSelection
	require.NoError(t, json.Unmarshal(output.Bytes(), &selection))
	require.Equal(t, sha, selection.SHA)
	require.Len(t, selection.Commands, 1)
	require.Equal(t, "skip", selection.Commands[0].Decision)
	require.Equal(t, "skip", selection.Jobs[0].Decision)
	require.Equal(t, "actual-suite", selection.Commands[0].DiscoveredTests[0].Suite)
	require.Equal(t, []string{"tests/test_actual.py"}, selection.Commands[0].CandidateTestFiles)
	require.Equal(t, []string{}, selection.Commands[0].UnskippableFiles)
	require.Equal(t, 1, requests)
	args, err := os.ReadFile("arguments.txt")
	require.NoError(t, err)
	require.Equal(t, "-m\npytest\n--maxfail=1\n-c\nalternate.ini\ntests/test_actual.py::actual-test\n", string(args))
	saved, err := os.ReadFile(".testoptimization/runner/parallel-runners.txt")
	require.NoError(t, err)
	require.Equal(t, "saved worker plan", string(saved))
}

func TestSelectCollectionFailureCannotSkip(t *testing.T) {
	planRepositoryFixture(t)
	planTestSettings(t)
	installCommandCollector(t, "2")
	var output bytes.Buffer
	require.NoError(t, runSelect(t, "selection.json", &output))
	var selection catalogSelection
	require.NoError(t, json.Unmarshal(output.Bytes(), &selection))
	require.Equal(t, "run", selection.Commands[0].Decision)
	require.Contains(t, selection.Commands[0].Reason, "full discovery failed")
	require.Empty(t, selection.Commands[0].CandidateTestFiles)
	require.Equal(t, "run", selection.Jobs[0].Decision)
}

func TestSelectDoesNotExecuteArbitraryScriptsDuringDiscovery(t *testing.T) {
	planRepositoryFixture(t)
	planTestSettings(t)
	planTestFile(t, "pytest.ini", "[pytest]\n")
	viper.Set("command", "python arbitrary.py")
	settings.Init()
	planTestFile(t, "arbitrary.py", "raise AssertionError('must not execute')\n")
	var output bytes.Buffer
	require.NoError(t, runSelect(t, "selection.json", &output))
	var selection catalogSelection
	require.NoError(t, json.Unmarshal(output.Bytes(), &selection))
	require.Equal(t, "run", selection.Commands[0].Decision)
	require.Equal(t, "command planning requires a pytest invocation", selection.Commands[0].Reason)
}

func TestSelectStrictDiscoveryPreservesExistingOutputOnFailure(t *testing.T) {
	for _, scenario := range []string{"failed", "empty"} {
		t.Run(scenario, func(t *testing.T) {
			planRepositoryFixture(t)
			planTestSettings(t)
			installCommandCollector(t, "2")
			if scenario == "empty" {
				installCommandCollector(t, "0")
				planTestFile(t, "identities.json", "")
			}
			viper.Set("strict_discovery", true)
			settings.Init()
			planTestFile(t, "selection.json", "existing selection")
			var output bytes.Buffer
			require.Error(t, runSelect(t, "selection.json", &output))
			require.NotContains(t, output.String(), `"decision"`)
			saved, err := os.ReadFile("selection.json")
			require.NoError(t, err)
			require.Equal(t, "existing selection", string(saved))
		})
	}
}

func TestCollectionRecordsUnskippableFiles(t *testing.T) {
	t.Chdir(t.TempDir())
	planTestFile(t, "tests/test_plain.py", "def test_plain(): pass\n")
	planTestFile(t, "tests/marked/conftest.py", "# datadog_itr_unskippable\n")
	planTestFile(t, "tests/marked/test_case.py", "def test_case(): pass\n")
	fw := framework.NewPytest(nil)
	require.Equal(t, []string{"tests/marked/test_case.py"}, unskippableFiles(fw, []string{"tests/marked/test_case.py", "tests/test_plain.py"}))
	require.Equal(t, []string{}, unskippableFiles(fw, []string{"tests/test_plain.py"}))
}

func TestSelectRejectsPlatformsWithoutCommandSupport(t *testing.T) {
	ruby := platform.NewRuby(settings.TestSkippingLevelSuite)
	err := New(ruby, framework.NewRSpec(ruby), telemetry.NoopClient()).Select(t.Context(), Options{Output: "selection.json"}, io.Discard)
	require.ErrorContains(t, err, `select does not support platform "ruby"`)
}

func TestSelectRecordsTheResolvedCommandAttributes(t *testing.T) {
	planRepositoryFixture(t)
	planTestSettings(t)
	installCommandCollector(t, "0")
	tracker := telemetry.NewCLICommandAttributeTracker(telemetry.NoopClient())
	p, err := platform.DetectPlatform()
	require.NoError(t, err)
	fw, err := p.DetectFramework()
	require.NoError(t, err)
	_ = New(p, fw, tracker).Select(t.Context(), Options{Output: "selection.json"}, io.Discard)
	require.Equal(t, telemetry.CLICommandAttributes{Platform: "python", Framework: "pytest", TestSkippingMode: "suite"}, tracker.Attributes())
}
