package selection

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/DataDog/ddtest/internal/environment"
	"github.com/DataDog/ddtest/internal/settings"
	"github.com/DataDog/ddtest/internal/telemetry"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

// runCISelect selects like the select command does with --ci-provider gitlab.
func runCISelect(t *testing.T, config, output string, out io.Writer) error {
	t.Helper()
	return New(nil, nil, telemetry.NoopClient()).Select(t.Context(), Options{Output: output, CIProvider: "gitlab", CIConfig: config}, out)
}

func TestCISelectionUsesWorkerContextsWithoutChangingSavedPlan(t *testing.T) {
	t.Chdir(t.TempDir())
	viper.Reset()
	settings.Init()
	environment.ResetCITags()
	t.Cleanup(func() { viper.Reset(); settings.Init(); environment.ResetCITags() })
	for _, args := range [][]string{
		{"init", "-q"}, {"remote", "add", "origin", "https://example.com/org/repo.git"},
		{"-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", "commit", "--allow-empty", "-qm", "initial"},
	} {
		output, err := exec.Command("git", args...).CombinedOutput()
		require.NoError(t, err, string(output))
	}
	planTestFile(t, "tests/feature/test_case.py", "def test_case(): raise AssertionError('must not execute')\n")
	planTestFile(t, "generated.yml", `feature:
  script: [scripts/run-tests]
  variables:
    TEST_SUITE: feature
    TEST_ENVIRONMENTS_1: "py312 py313 missing mismatch"
support:
  script: [build]
`)
	tags := map[string]string{}
	require.NoError(t, json.Unmarshal([]byte(planRuntimeTags), &tags))
	tags["test.configuration.variant"] = "first"
	other := map[string]string{}
	require.NoError(t, json.Unmarshal([]byte(planRuntimeTags), &other))
	other["runtime.version"] = "3.13.1"
	python, err := exec.LookPath("python3")
	require.NoError(t, err)
	report := `import json,os; open(os.environ["DD_TEST_OPTIMIZATION_DISCOVERY_FILE"],"w").write(json.dumps({"module":"tests.feature","suite":"test_case.py","name":"test_case","suiteSourceFile":"tests/feature/test_case.py"})+"\n")`
	discoveryArgv := []string{python, "-c", report}
	metadata := map[string]any{"suites": []any{map[string]any{"name": "feature", "venvs": []any{
		map[string]any{"hash": "py312", "python_version": "3.12", "command": "pytest tests/feature {cmdargs}", "discovery_argv": discoveryArgv, "configurations": tags},
		map[string]any{"hash": "py313", "python_version": "3.13", "command": "pytest tests/feature {cmdargs}", "discovery_argv": discoveryArgv, "configurations": other},
		map[string]any{"hash": "missing", "python_version": "3.12", "command": "pytest tests/feature {cmdargs}"},
		map[string]any{"hash": "mismatch", "python_version": "3.12", "command": "pytest tests/feature {cmdargs}", "discovery_argv": discoveryArgv, "configurations": other},
	}}}}
	data, err := json.Marshal(metadata)
	require.NoError(t, err)
	planTestFile(t, "environments.json", string(data))
	writeListingRunner(t, "environments.json")
	sentinel := ".testoptimization/cache/http/settings.json"
	planTestFile(t, sentinel, "existing cache")
	planTestFile(t, ".testoptimization/runner/test-files.txt", "existing worker plan")
	var mu sync.Mutex
	configurations := []map[string]any{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v2/libraries/tests/services/setting":
			_, _ = w.Write([]byte(`{"data":{"attributes":{"itr_enabled":true,"tests_skipping":true}}}`))
		case "/api/v2/ci/tests/skippable":
			var body struct {
				Data struct {
					Attributes struct {
						Level          string         `json:"test_level"`
						Configurations map[string]any `json:"configurations"`
					} `json:"attributes"`
				} `json:"data"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			if body.Data.Attributes.Level != "suite" {
				t.Error("expected suite-level request")
			}
			mu.Lock()
			configurations = append(configurations, body.Data.Attributes.Configurations)
			mu.Unlock()
			if body.Data.Attributes.Configurations["runtime.version"] == "3.12.9" {
				_, _ = w.Write([]byte(`{"data":[{"type":"suite","attributes":{"suite":"test_case.py","configurations":{"test.bundle":"tests.feature"}}}]}`))
			} else {
				_, _ = w.Write([]byte(`{"data":[]}`))
			}
		case "/api/v2/ci/ddtest/test_suite_durations":
			_, _ = w.Write([]byte(`{"data":{"attributes":{"test_suites":{"tests.feature":{"test_case.py":{"source_file":"tests/feature/test_case.py"}}}}}}`))
		default:
			_, _ = w.Write([]byte(`{"data":[]}`))
		}
	}))
	defer server.Close()
	t.Setenv("DD_CIVISIBILITY_AGENTLESS_ENABLED", "true")
	t.Setenv("DD_CIVISIBILITY_AGENTLESS_URL", server.URL)
	t.Setenv("DD_API_KEY", "fixture")
	t.Setenv("DD_TAGS", "test.configuration.host:must-not-leak")
	t.Setenv("DD_INSTRUMENTATION_TELEMETRY_ENABLED", "false")
	guard := t.TempDir()
	gitBinary, err := exec.LookPath("git")
	require.NoError(t, err)
	require.NoError(t, os.Symlink(gitBinary, filepath.Join(guard, "git")))
	t.Setenv("PATH", guard)
	var output bytes.Buffer
	require.NoError(t, runCISelect(t, "generated.yml", "selection.json", &output))
	var result catalogSelection
	require.NoError(t, json.Unmarshal(output.Bytes(), &result))
	require.Len(t, result.Commands, 4)
	require.Equal(t, "skip", result.Commands[0].Decision)
	require.Empty(t, result.Commands[0].RunnableFiles)
	require.NotNil(t, result.Commands[0].RunnableFiles)
	require.Equal(t, "run", result.Commands[1].Decision)
	require.Equal(t, []string{"tests/feature/test_case.py"}, result.Commands[1].RunnableFiles)
	require.Contains(t, result.Commands[2].Reason, "runner did not declare a collection command")
	require.Contains(t, result.Commands[3].Reason, "worker runtime version differs")
	require.Equal(t, "run", result.Jobs[0].Decision)
	require.Equal(t, "run", result.Jobs[1].Decision)
	mu.Lock()
	require.Len(t, configurations, 2)
	require.Equal(t, map[string]any{"variant": "first"}, configurations[0]["custom"])
	require.NotContains(t, configurations[1], "custom")
	mu.Unlock()
	existing, err := os.ReadFile(sentinel)
	require.NoError(t, err)
	require.Equal(t, "existing cache", string(existing))
	existing, err = os.ReadFile(".testoptimization/runner/test-files.txt")
	require.NoError(t, err)
	require.Equal(t, "existing worker plan", string(existing))
	written, err := os.ReadFile("selection.json")
	require.NoError(t, err)
	require.Equal(t, output.Bytes(), written)
	config, err := os.ReadFile("generated.yml")
	require.NoError(t, err)
	planTestFile(t, "generated.yml", strings.ReplaceAll(string(config), "py312 py313 missing mismatch", "py312"))
	output.Reset()
	require.NoError(t, runCISelect(t, "generated.yml", "selection.json", &output))
	require.NoError(t, json.Unmarshal(output.Bytes(), &result))
	require.Equal(t, "skip", result.Jobs[0].Decision)
	require.Equal(t, "run", result.Jobs[1].Decision)
}

func TestDiscoverGitLabCommandsWithoutWorkerRuntime(t *testing.T) {
	t.Chdir(t.TempDir())
	planTestSettings(t)
	viper.Set("runtime_tags", "")
	settings.Init()
	for _, args := range [][]string{
		{"init", "-q"}, {"remote", "add", "origin", "https://example.com/org/repo.git"},
		{"-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-qm", "initial"},
	} {
		out, err := exec.Command("git", args...).CombinedOutput()
		require.NoError(t, err, string(out))
	}
	planTestFile(t, "tests/test_one.py", "raise RuntimeError('must not execute')\n")
	planTestFile(t, "ci.yml", "feature:\n  script: [scripts/run-tests -- --ddtrace]\n  variables:\n    TEST_SUITE: feature\n    TEST_ENVIRONMENTS_1: fixed\n")
	planTestFile(t, "envs.json", "{\"suites\":[{\"name\":\"feature\",\"venvs\":[{\"hash\":\"fixed\",\"python_version\":\"3.12\",\"command\":\"pytest {cmdargs} tests\"}]}]}")
	planTestFile(t, ".testoptimization/runner/parallel-runners.txt", "saved plan")
	writeListingRunner(t, "envs.json")
	catalog, err := discoverCI(t.Context(), "gitlab", "ci.yml")
	require.NoError(t, err)
	require.Len(t, catalog.Jobs, 1)
	require.Len(t, catalog.Jobs[0].Commands, 1)
	entry := catalog.Jobs[0].Commands[0]
	require.Empty(t, entry.Unresolved)
	require.Equal(t, []string{"pytest", "--ddtrace", "tests"}, entry.Argv)
	require.Empty(t, entry.CandidateTestFiles)
	require.Equal(t, "https://example.com/org/repo.git", catalog.RepositoryURL)
	require.Len(t, catalog.SHA, 40)
	saved, err := os.ReadFile(".testoptimization/runner/parallel-runners.txt")
	require.NoError(t, err)
	require.Equal(t, "saved plan", string(saved))
}

func writeListingRunner(t *testing.T, metadata string) {
	t.Helper()
	planTestFile(t, "scripts/run-tests", "#!/bin/sh\n[ \"$1 $2\" = \"--list --all-suites\" ] || exit 97\n/bin/cat "+metadata+"\n")
	require.NoError(t, os.Chmod("scripts/run-tests", 0755))
}
