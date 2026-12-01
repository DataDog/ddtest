package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/DataDog/ddtest/internal/framework"
	"github.com/DataDog/ddtest/internal/git"
	"github.com/DataDog/ddtest/internal/onboard"
	"github.com/DataDog/ddtest/internal/platform"
	"github.com/DataDog/ddtest/internal/settings"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

const describeRuntimeTags = `{"runtime.name":"CPython","runtime.version":"3.12.9","os.platform":"Linux","os.architecture":"x86_64","os.version":"worker"}`

func describeTestSettings(t *testing.T) {
	t.Helper()
	viper.Reset()
	t.Cleanup(func() { viper.Reset(); settings.Init(); git.ResetCheckout() })
	viper.Set("runtime_tags", describeRuntimeTags)
	settings.Init()
	git.ResetCheckout()
}

func describeTestFile(t *testing.T, name, contents string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(name), 0755))
	require.NoError(t, os.WriteFile(name, []byte(contents), 0644))
}

func TestDescribePytestFiles(t *testing.T) {
	t.Chdir(t.TempDir())
	describeTestSettings(t)
	describeTestFile(t, "pytest.ini", "[pytest]\ntestpaths = defaults\npython_files = check_*.py\n")
	for _, name := range []string{"tests/check_one.py", "tests/nested/check_two.py", "tests/test_ignored.py",
		"tests/conftest.py", "tests/.venv/check_dependency.py", "other/check_other.py"} {
		describeTestFile(t, name, "raise RuntimeError('must not import tests')\n")
	}
	files, roots, err := framework.NewPytest(platform.NewPython()).CandidateFiles(context.Background(), []string{"tests/", "tests/../tests/nested/"})
	require.NoError(t, err)
	require.Equal(t, []string{"tests/check_one.py", "tests/nested/check_two.py"}, files)
	require.Equal(t, []string{"tests", "tests/nested"}, roots)
	viper.Set("tests_exclude_pattern", "**/nested/**")
	settings.Init()
	files, _, err = framework.NewPytest(platform.NewPython()).CandidateFiles(context.Background(), []string{"tests"})
	require.NoError(t, err)
	require.Equal(t, []string{"tests/check_one.py"}, files)
}

func TestDescribeRejectsInvalidRootsAndEmptyInventory(t *testing.T) {
	t.Chdir(t.TempDir())
	describeTestSettings(t)
	describeTestFile(t, "empty/helper.py", "")
	for _, root := range []string{"", "../outside", filepath.Join(string(filepath.Separator), "outside"), "missing", "empty/helper.py", "empty"} {
		_, _, err := framework.NewPytest(platform.NewPython()).CandidateFiles(context.Background(), []string{root})
		require.Error(t, err, root)
	}
}

func TestDescribePytestArgv(t *testing.T) {
	actual, err := framework.PytestCommandArguments([]string{"pytest", "-k", "alpha and not beta", "tests"}, "--ddtrace -m 'fast or smoke'")
	require.NoError(t, err)
	require.Equal(t, []string{"pytest", "--ddtrace", "-m", "fast or smoke", "-k", "alpha and not beta", "tests"}, actual)
	actual, err = framework.PytestCommandArguments([]string{"python", "-m", "pytest", "tests"}, "--ddtrace")
	require.NoError(t, err)
	require.Equal(t, []string{"python", "-m", "pytest", "--ddtrace", "tests"}, actual)
	for _, args := range [][]string{{}, {"bash", "-c", "pytest"}, {"pytest", "tests", "&&", "publish"}} {
		_, err = framework.PytestCommandArguments(args, "")
		require.Error(t, err)
	}
	_, err = framework.PytestCommandArguments([]string{"pytest"}, "'unclosed")
	require.Error(t, err)
}

func TestDescribeDiscoversProjectCatalog(t *testing.T) {
	sha := describeRepositoryFixture(t)
	describeTestSettings(t)
	describeTestFile(t, "pytest.ini", "[pytest]\ntestpaths = checks\npython_files = check_*.py\n")
	describeTestFile(t, "checks/check_one.py", "raise AssertionError('must not import')\n")
	describeTestFile(t, "checks/test_ignored.py", "raise AssertionError('must not import')\n")
	describeTestFile(t, ".testoptimization/runner/parallel-runners.txt", "saved plan")
	t.Setenv("DD_SERVICE", "svc")
	t.Setenv("DD_ENV", "ci")
	t.Setenv("_CI_DD_ENV", "worker-ci")
	t.Setenv("PYTEST_ADDOPTS", "--ddtrace -k smoke")
	command := newDescribeCommand()
	var output bytes.Buffer
	command.SetOut(&output)
	command.SetArgs([]string{"--output", "catalog.json"})
	require.NoError(t, command.Execute())
	var catalog onboard.PythonCICommandCatalog
	require.NoError(t, json.Unmarshal(output.Bytes(), &catalog))
	require.Equal(t, onboard.CommandCatalogSchemaVersion, catalog.SchemaVersion)
	require.Equal(t, sha, catalog.SHA)
	require.Len(t, catalog.Jobs, 1)
	entry := catalog.Jobs[0].Commands[0]
	require.Equal(t, "pytest", entry.ID)
	require.Equal(t, []string{"pytest", "--ddtrace", "-k", "smoke"}, entry.Argv)
	require.Equal(t, []string{"checks"}, entry.TestRoots)
	require.Equal(t, []string{"checks/check_one.py"}, entry.CandidateTestFiles)
	require.Equal(t, "3.12", entry.PythonVersion)
	require.Equal(t, "suite", entry.TestLevel)
	require.Equal(t, "svc", entry.Service)
	require.Equal(t, "worker-ci", entry.Env)
	require.Empty(t, entry.Unresolved)
	written, err := os.ReadFile("catalog.json")
	require.NoError(t, err)
	require.Equal(t, output.Bytes(), written)
	saved, err := os.ReadFile(".testoptimization/runner/parallel-runners.txt")
	require.NoError(t, err)
	require.Equal(t, "saved plan", string(saved))
}

func TestDescribeOverridesAndIdentityDefaults(t *testing.T) {
	describeRepositoryFixture(t)
	describeTestSettings(t)
	describeTestFile(t, "pytest.ini", "[pytest]\n")
	describeTestFile(t, "tests/test_one.py", "raise AssertionError('must not import')\n")
	t.Setenv("DD_SERVICE", "")
	t.Setenv("DD_ENV", "")
	t.Setenv("_CI_DD_ENV", "")
	require.NoError(t, os.Unsetenv("_CI_DD_ENV"))
	t.Setenv("DD_TAGS", "ordinary:ignored,test.configuration.variant:worker")
	command := newDescribeCommand()
	command.SetArgs([]string{"--id", "unit", "--test-root", "tests", "--", "pytest", "tests"})
	var output bytes.Buffer
	command.SetOut(&output)
	require.NoError(t, command.Execute())
	var catalog onboard.PythonCICommandCatalog
	require.NoError(t, json.Unmarshal(output.Bytes(), &catalog))
	entry := catalog.Jobs[0].Commands[0]
	require.Equal(t, "unit", entry.ID)
	require.Equal(t, "repo", entry.Service)
	require.Equal(t, "none", entry.Env)
	require.Equal(t, "worker", entry.Configurations["test.configuration.variant"])
	require.NotContains(t, entry.Configurations, "ordinary")
}

func TestDescribeRequiresCompleteSuppliedRuntime(t *testing.T) {
	describeTestSettings(t)
	viper.Set("runtime_tags", `{"runtime.name":"CPython"}`)
	settings.Init()
	_, _, err := platform.NewPython().CommandConfigurations(t.Context(), "", []string{"pytest"})
	require.ErrorContains(t, err, "missing runtime.version")
	viper.Set("runtime_tags", "invalid")
	settings.Init()
	_, _, err = platform.NewPython().CommandConfigurations(t.Context(), "", []string{"pytest"})
	require.Error(t, err)
}

func TestDescribeRuntimeOverrideAvoidsTheCommandInterpreter(t *testing.T) {
	describeTestSettings(t)
	tags, gap, err := platform.NewPython().CommandConfigurations(t.Context(), "", []string{"missing/python", "-m", "pytest"})
	require.NoError(t, err)
	require.Empty(t, gap)
	require.Equal(t, "3.12.9", tags["runtime.version"])
}

func TestDescribeUnavailableRuntimeRetainsDiscovery(t *testing.T) {
	describeRepositoryFixture(t)
	describeTestSettings(t)
	viper.Set("runtime_tags", "")
	settings.Init()
	describeTestFile(t, "pytest.ini", "[pytest]\ntestpaths = tests\n")
	describeTestFile(t, "tests/test_one.py", "raise AssertionError('must not import')\n")
	command := newDescribeCommand()
	command.SetArgs([]string{"--python", "missing-interpreter"})
	var output bytes.Buffer
	command.SetOut(&output)
	require.NoError(t, command.Execute())
	var catalog onboard.PythonCICommandCatalog
	require.NoError(t, json.Unmarshal(output.Bytes(), &catalog))
	require.Contains(t, catalog.Jobs[0].Commands[0].Unresolved, "runtime discovery unavailable")
	require.Equal(t, []string{"tests/test_one.py"}, catalog.Jobs[0].Commands[0].CandidateTestFiles)
}

func TestDescribeRejectsDiscoveryOverrides(t *testing.T) {
	for _, options := range [][]string{{"-o", "python_files=check_*.py"}, {"-opython_files=check_*.py"}, {"--override-ini=python_files=check_*.py"}, {"--override-ini", "python_files=check_*.py"}, {"-c", "alternate.ini"}, {"-calternate.ini"}} {
		_, err := framework.PytestCommandArguments(append([]string{"pytest"}, options...), "")
		require.ErrorContains(t, err, "unsupported pytest discovery override")
	}
	_, err := framework.PytestCommandArguments([]string{"pytest", "tests"}, "-o python_files=check_*.py")
	require.ErrorContains(t, err, "unsupported pytest discovery override")
}

func TestDescribeRetainsWorkerControls(t *testing.T) {
	describeRepositoryFixture(t)
	describeTestSettings(t)
	describeTestFile(t, "pytest.ini", "[pytest]\ntestpaths=tests\n")
	describeTestFile(t, "tests/test_one.py", "raise AssertionError('must not import')\n")
	t.Setenv("DD_CIVISIBILITY_ITR_ENABLED", "false")
	t.Setenv("_DD_CIVISIBILITY_ITR_PREVENT_TEST_SKIPPING", "1")
	t.Setenv("DD_TAGS", "test.configuration.variant:host")
	t.Setenv("_CI_DD_TAGS", "test.configuration.variant:worker")
	command := newDescribeCommand()
	var output bytes.Buffer
	command.SetOut(&output)
	require.NoError(t, command.Execute())
	var catalog onboard.PythonCICommandCatalog
	require.NoError(t, json.Unmarshal(output.Bytes(), &catalog))
	require.Equal(t, "false", catalog.Jobs[0].Variables["DD_CIVISIBILITY_ITR_ENABLED"])
	require.Equal(t, "1", catalog.Jobs[0].Variables["_DD_CIVISIBILITY_ITR_PREVENT_TEST_SKIPPING"])
	require.Equal(t, "worker", catalog.Jobs[0].Commands[0].Configurations["test.configuration.variant"])
}

func TestDescribeRejectsConfiguredDiscoveryOverrides(t *testing.T) {
	for _, config := range []struct{ name, body string }{
		{"pytest.ini", "[pytest]\naddopts = -o python_files=check_*.py\n"},
		{"pyproject.toml", "[tool.pytest.ini_options]\naddopts = ['-o', 'python_files=check_*.py']\n"},
	} {
		t.Run(config.name, func(t *testing.T) {
			describeRepositoryFixture(t)
			describeTestSettings(t)
			describeTestFile(t, config.name, config.body)
			describeTestFile(t, "tests/test_one.py", "raise AssertionError('must not import')\n")
			command := newDescribeCommand()
			require.ErrorContains(t, command.Execute(), "unsupported pytest discovery override")
		})
	}
}

func TestDescribeRejectsUnsupportedPlatforms(t *testing.T) {
	for _, project := range []struct{ name, manifest, body string }{
		{"javascript", "package.json", `{}`},
		{"ruby", "Gemfile", "source 'https://rubygems.org'\n"},
		{"java", "pom.xml", "<project/>"},
	} {
		t.Run(project.name, func(t *testing.T) {
			describeRepositoryFixture(t)
			describeTestSettings(t)
			describeTestFile(t, project.manifest, project.body)
			describeTestFile(t, "tests/test_one.py", "raise AssertionError('must not import')\n")
			describeTestFile(t, "catalog.json", "existing catalog")
			for _, override := range [][]string{nil, {"--", "pytest", "tests"}} {
				command := newDescribeCommand()
				command.SilenceUsage = true
				command.SetArgs(append([]string{"--output", "catalog.json"}, override...))
				var output bytes.Buffer
				command.SetOut(&output)
				require.ErrorContains(t, command.Execute(), "describe does not support platform "+strconv.Quote(project.name))
				require.Empty(t, output.String())
				written, err := os.ReadFile("catalog.json")
				require.NoError(t, err)
				require.Equal(t, "existing catalog", string(written))
			}
		})
	}
}

func TestDescribeUsesSharedPlatformDetection(t *testing.T) {
	for _, scenario := range []struct {
		name      string
		manifests map[string]string
		platform  string
		framework string
		wantError string
	}{
		{name: "no platform", wantError: "could not detect a supported platform"},
		{name: "ambiguous platforms", manifests: map[string]string{"pytest.ini": "[pytest]\n", "Gemfile": ""}, wantError: "found multiple platforms"},
		{name: "explicit Python", platform: "python"},
		{name: "framework identifies Python", framework: "pytest"},
		{name: "Python resolves ambiguity", manifests: map[string]string{"pytest.ini": "[pytest]\n", "Gemfile": ""}, platform: "python"},
		{name: "explicit Ruby", manifests: map[string]string{"pytest.ini": "[pytest]\n"}, platform: "ruby", wantError: `describe does not support platform "ruby"`},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			describeRepositoryFixture(t)
			describeTestSettings(t)
			for name, body := range scenario.manifests {
				describeTestFile(t, name, body)
			}
			describeTestFile(t, "tests/test_one.py", "raise AssertionError('must not import')\n")
			viper.Set("platform", scenario.platform)
			viper.Set("framework", scenario.framework)
			settings.Init()
			command := newDescribeCommand()
			var output bytes.Buffer
			command.SetOut(&output)
			if scenario.wantError != "" {
				require.ErrorContains(t, command.Execute(), scenario.wantError)
				return
			}
			require.NoError(t, command.Execute())
			var catalog onboard.PythonCICommandCatalog
			require.NoError(t, json.Unmarshal(output.Bytes(), &catalog))
			require.Equal(t, []string{"tests/test_one.py"}, catalog.Jobs[0].Commands[0].CandidateTestFiles)
		})
	}
}
