package framework

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/DataDog/ddtest/internal/testoptimization"
	"github.com/stretchr/testify/require"
)

// collectionExecutor runs a fake pytest: each call gets the environment the plugin sees, writes the discovery
// file and the plugin's report as the scenario says, and returns the scenario's error.
type collectionExecutor struct {
	calls []map[string]string
	run   func(call int, env map[string]string) error
}

func (e *collectionExecutor) CombinedOutput(_ context.Context, _ string, _ []string, env map[string]string) ([]byte, error) {
	e.calls = append(e.calls, env)
	return nil, e.run(len(e.calls), env)
}

func (e *collectionExecutor) Run(context.Context, string, []string, map[string]string) error {
	panic("collection must capture the command output")
}

const collectedCaseTest = `{"module":"checks","suite":"check_case.py","name":"test_case","suiteSourceFile":"checks/check_case.py"}`

func writeCollectionFile(t *testing.T, path, contents string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(contents), 0o644))
}

// pytestExit is the error of a command that exited with code.
func pytestExit(t *testing.T, code string) error {
	t.Helper()
	err := exec.Command("sh", "-c", "exit "+code).Run()
	require.Error(t, err)
	return err
}

func TestPyTestCollectCommandLoadsThePluginBesideTheProjectsOwn(t *testing.T) {
	t.Chdir(t.TempDir())
	platform := &testPlatform{env: map[string]string{"PYTEST_ADDOPTS": "--ddtrace", "PYTHONPATH": "project-path", "PYTEST_PLUGINS": "project_plugin"}}
	executor := &collectionExecutor{run: func(_ int, env map[string]string) error {
		directory := filepath.Dir(env[collectionReportEnvVar])
		require.Equal(t, directory+string(os.PathListSeparator)+"project-path", env["PYTHONPATH"])
		require.Equal(t, collectionReportModule+",project_plugin", env["PYTEST_PLUGINS"])
		plugin, err := os.ReadFile(filepath.Join(directory, collectionReportModule+".py"))
		require.NoError(t, err)
		require.Equal(t, pytestCollectionReportPlugin, string(plugin))
		writeCollectionFile(t, env["DD_TEST_OPTIMIZATION_DISCOVERY_FILE"], collectedCaseTest)
		writeCollectionFile(t, env[collectionReportEnvVar], `{"finished":true,"errors":[]}`)
		return nil
	}}
	pytest := &PyTest{platform: platform, executor: executor}
	tests, report, err := pytest.CollectCommand(t.Context(), []string{"python", "-m", "pytest"}, RuntimeOptions{})
	require.NoError(t, err)
	require.Len(t, tests, 1)
	require.Equal(t, &CollectionReport{Errors: []CollectionError{}}, report)
	require.Equal(t, "project-path", platform.env["PYTHONPATH"], "the platform's environment is unchanged")
	require.NoDirExists(t, filepath.Dir(executor.calls[0][collectionReportEnvVar]), "the plugin's directory is removed")
}

func TestPyTestCollectCommandKeepsTheTestsOfTheFilesThatCollected(t *testing.T) {
	broken := CollectionError{File: "checks/check_broken.py", Message: "ModuleNotFoundError: No module named 'missing'"}
	for _, scenario := range []struct {
		name   string
		exit   string
		report string
		tests  bool
		want   *CollectionReport
		calls  int
	}{
		// ddtrace 4.17 and later write the tests that collected, then exit 2.
		{name: "pytest failed on a file", exit: "2", report: `{"finished":true,"errors":[{"file":"checks/check_broken.py","message":"ModuleNotFoundError: No module named 'missing'"}]}`, tests: true, want: &CollectionReport{Errors: []CollectionError{broken}}, calls: 1},
		// Older ddtrace, and --continue-on-collection-errors, exit 0 without the file.
		{name: "pytest succeeded without a file", exit: "0", report: `{"finished":true,"errors":[{"file":"checks/check_broken.py","message":"ModuleNotFoundError: No module named 'missing'"}]}`, tests: true, want: &CollectionReport{Errors: []CollectionError{broken}}, calls: 1},
		{name: "pytest failed, but not on a file", exit: "3", report: `{"finished":true,"errors":[]}`, want: &CollectionReport{Errors: []CollectionError{}}, calls: 1},
		{name: "the session ended before collection", exit: "4", report: `{"finished":false,"errors":[]}`, calls: 1},
		// Such as a Python that ignores PYTHONPATH and can't import the plugin.
		{name: "pytest failed without the plugin", exit: "1", calls: 2},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			executor := &collectionExecutor{run: func(call int, env map[string]string) error {
				writeCollectionFile(t, env["DD_TEST_OPTIMIZATION_DISCOVERY_FILE"], collectedCaseTest)
				if call == 1 && scenario.report != "" {
					writeCollectionFile(t, env[collectionReportEnvVar], scenario.report)
				}
				if scenario.exit == "0" {
					return nil
				}
				return pytestExit(t, scenario.exit)
			}}
			pytest := &PyTest{platform: &testPlatform{}, executor: executor}
			tests, report, err := pytest.CollectCommand(t.Context(), []string{"python", "-m", "pytest"}, RuntimeOptions{})
			if scenario.exit == "0" {
				require.NoError(t, err)
			} else {
				var exitErr *exec.ExitError
				require.ErrorAs(t, err, &exitErr)
			}
			require.Equal(t, scenario.want, report)
			if scenario.tests {
				require.Len(t, tests, 1)
				require.Equal(t, "checks/check_case.py", tests[0].SuiteSourceFile)
			} else {
				require.Nil(t, tests)
			}
			require.Len(t, executor.calls, scenario.calls)
			if scenario.calls == 2 {
				_, plugin := executor.calls[1][collectionReportEnvVar]
				require.False(t, plugin, "the second collection runs without the plugin")
				require.NotContains(t, executor.calls[1]["PYTEST_PLUGINS"], collectionReportModule)
			}
		})
	}
}

func TestPyTestCollectCommandRejectsAnUnreadableReport(t *testing.T) {
	t.Chdir(t.TempDir())
	executor := &collectionExecutor{run: func(_ int, env map[string]string) error {
		writeCollectionFile(t, env["DD_TEST_OPTIMIZATION_DISCOVERY_FILE"], collectedCaseTest)
		writeCollectionFile(t, env[collectionReportEnvVar], `{"finished":`)
		return nil
	}}
	pytest := &PyTest{platform: &testPlatform{}, executor: executor}
	tests, report, err := pytest.CollectCommand(t.Context(), []string{"python", "-m", "pytest"}, RuntimeOptions{})
	require.ErrorContains(t, err, "parse collection report")
	require.Nil(t, tests)
	require.Nil(t, report)
}

func TestPyTestCollectCommandPropagatesEnvironmentErrors(t *testing.T) {
	t.Chdir(t.TempDir())
	failure := errors.New("tracer unavailable")
	executor := &collectionExecutor{run: func(int, map[string]string) error {
		t.Fatal("collection ran after an environment failure")
		return nil
	}}
	pytest := &PyTest{platform: &testPlatform{discoveryErr: failure}, executor: executor}
	_, _, err := pytest.CollectCommand(t.Context(), []string{"python", "-m", "pytest"}, RuntimeOptions{})
	require.ErrorIs(t, err, failure)
	_, _, err = pytest.CollectCommand(t.Context(), nil, RuntimeOptions{})
	require.ErrorContains(t, err, "requires a command")
}

func TestPyTestCollectCommandReadsTheCollectedFilesAndStaticSkips(t *testing.T) {
	skipped := testoptimization.Test{Name: "test_skipped", Suite: "check_skipped.py", Module: "checks", Parameters: "", SuiteSourceFile: "checks/check_skipped.py"}
	for _, scenario := range []struct {
		name        string
		report      string
		files       []string
		staticSkips []testoptimization.Test
	}{
		{name: "both listed", report: `{"finished":true,"errors":[],"collected_files":["checks/check_case.py","checks/check_skipped.py"],"static_skips":[{"name":"test_skipped","suite":"check_skipped.py","module":"checks","parameters":"","suiteSourceFile":"checks/check_skipped.py"}]}`,
			files: []string{"checks/check_case.py", "checks/check_skipped.py"}, staticSkips: []testoptimization.Test{skipped}},
		// An empty list says there are none, unlike a list left out.
		{name: "none of either", report: `{"finished":true,"errors":[],"collected_files":[],"static_skips":[]}`, files: []string{}, staticSkips: []testoptimization.Test{}},
		// A ddtrace without the functions its discovery uses can't name the static skips.
		{name: "static skips unknown", report: `{"finished":true,"errors":[],"collected_files":["checks/check_case.py"],"static_skips":null}`, files: []string{"checks/check_case.py"}},
		{name: "neither reported", report: `{"finished":true,"errors":[]}`},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			executor := &collectionExecutor{run: func(_ int, env map[string]string) error {
				writeCollectionFile(t, env["DD_TEST_OPTIMIZATION_DISCOVERY_FILE"], collectedCaseTest)
				writeCollectionFile(t, env[collectionReportEnvVar], scenario.report)
				return nil
			}}
			pytest := &PyTest{platform: &testPlatform{}, executor: executor}
			tests, report, err := pytest.CollectCommand(t.Context(), []string{"python", "-m", "pytest"}, RuntimeOptions{})
			require.NoError(t, err)
			require.Len(t, tests, 1, "the static skips stay out of the tests")
			require.Equal(t, &CollectionReport{Errors: []CollectionError{}, Files: scenario.files, StaticSkips: scenario.staticSkips}, report)
		})
	}
}
