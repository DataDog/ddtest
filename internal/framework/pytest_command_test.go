package framework

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPyTestDiscoverCommandPreservesSelectionAndEnvironment(t *testing.T) {
	t.Chdir(t.TempDir())
	argv := []string{"worker/python", "-m", "pytest", "--config-file", "alternate.ini", "--maxfail=1", "checks/case.py::test_case"}
	options := RuntimeOptions{Env: map[string]string{"CUSTOM_WORKER": "selected"}}
	platform := &testPlatform{env: map[string]string{
		"PYTEST_ADDOPTS": "--ddtrace -qo python_files=case.py", "PYTHONPATH": "project-path", "PYTEST_PLUGINS": "project_plugin",
	}}
	executor := &jestCommandExecutor{}
	var report string
	executor.onExecution = func(name string, args []string) {
		require.Equal(t, argv[0], name)
		require.Equal(t, argv[1:], args)
		env := executor.capturedEnvMap
		require.Equal(t, "selected", env["CUSTOM_WORKER"])
		require.Equal(t, "--ddtrace -qo python_files=case.py", env["PYTEST_ADDOPTS"])
		require.Equal(t, "project_plugin", env["PYTEST_PLUGINS"])
		require.Equal(t, "project-path", env["PYTHONPATH"])
		report = env["DD_TEST_OPTIMIZATION_DISCOVERY_FILE"]
		require.NoError(t, os.WriteFile(report, []byte(`{"module":"checks","suite":"case.py","name":"test_case","suiteSourceFile":"checks/case.py"}`), 0644))
	}
	pytest := &PyTest{platform: platform, executor: executor}
	discovered, err := pytest.DiscoverCommand(t.Context(), argv, options)
	tests := discovered.Tests
	require.NoError(t, err)
	require.Len(t, tests, 1)
	require.Equal(t, "checks/case.py", tests[0].SuiteSourceFile)
	require.Equal(t, options, platform.discoveryOptions)
	require.Equal(t, map[string]string{"CUSTOM_WORKER": "selected"}, options.Env)
	require.Equal(t, "project-path", platform.env["PYTHONPATH"])
	require.NoDirExists(t, filepath.Dir(report))
}

func TestPyTestDiscoverCommandPropagatesEnvironmentErrors(t *testing.T) {
	t.Chdir(t.TempDir())
	failure := errors.New("tracer unavailable")
	pytest := &PyTest{platform: &testPlatform{discoveryErr: failure}, executor: &jestCommandExecutor{onExecution: func(string, []string) {
		t.Fatal("discovery ran after an environment failure")
	}}}
	_, err := pytest.DiscoverCommand(t.Context(), []string{"python", "-m", "pytest"}, RuntimeOptions{})
	require.ErrorIs(t, err, failure)
	require.NoDirExists(t, ".testoptimization")
}
