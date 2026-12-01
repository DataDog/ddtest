package framework

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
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
	var guardDirectory, report string
	executor.onExecution = func(name string, args []string) {
		require.Equal(t, argv[0], name)
		require.Equal(t, argv[1:], args)
		env := executor.capturedEnvMap
		require.Equal(t, "selected", env["CUSTOM_WORKER"])
		require.Equal(t, "--ddtrace -qo python_files=case.py", env["PYTEST_ADDOPTS"])
		require.Equal(t, "ddtest_pytest_discovery_guard,project_plugin", env["PYTEST_PLUGINS"])
		parts := strings.Split(env["PYTHONPATH"], string(os.PathListSeparator))
		require.Equal(t, "project-path", parts[1])
		guardDirectory = parts[0]
		require.True(t, filepath.IsLocal(guardDirectory))
		require.FileExists(t, filepath.Join(guardDirectory, "ddtest_pytest_discovery_guard.py"))
		report = env["DD_TEST_OPTIMIZATION_DISCOVERY_FILE"]
		require.NoError(t, os.WriteFile(report, []byte(`{"module":"checks","suite":"case.py","name":"test_case","suiteSourceFile":"checks/case.py","unskippable":true}`), 0644))
		require.NoError(t, os.WriteFile(env["DD_TEST_OPTIMIZATION_DISCOVERY_RUNTIME_FILE"], []byte(`{"runtime.name":"CPython","runtime.version":"3.12.9","os.platform":"Linux","os.architecture":"arm64","os.version":"worker"}`), 0644))
	}
	pytest := &PyTest{platform: platform, executor: executor}
	collected, err := pytest.DiscoverCommand(t.Context(), argv, options)
	tests := collected.Tests
	require.NoError(t, err)
	require.Len(t, tests, 1)
	require.Equal(t, "checks/case.py", tests[0].SuiteSourceFile)
	require.True(t, tests[0].Unskippable)
	require.Equal(t, "3.12.9", collected.Configurations["runtime.version"])
	require.Equal(t, "worker", collected.Configurations["os.version"])
	require.Equal(t, options, platform.discoveryOptions)
	require.Equal(t, map[string]string{"CUSTOM_WORKER": "selected"}, options.Env)
	require.Equal(t, "project-path", platform.env["PYTHONPATH"])
	require.NoDirExists(t, guardDirectory)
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

func TestIsPytestCommand(t *testing.T) {
	for _, argv := range [][]string{
		{"pytest", "--unknown-project-option"},
		{".venv/bin/pytest", "--config-file=alternate.ini"},
		{`C:\worker\pytest.exe`, "tests"},
		{"python", "-m", "pytest", "tests"},
		{"python3", "-m", "pytest", "--maxfail=1"},
		{"python3.12", "-mpytest", "tests"},
		{"worker/python3.12", "-m", "pytest"},
		{"python3.14t", "-m", "pytest"},
		{`C:\worker\python.exe`, "-m", "pytest"},
	} {
		require.True(t, IsPytestCommand(argv), argv)
	}
	for _, argv := range [][]string{
		nil, {}, {""}, {"python", "tests/smoke_test.py"},
		{"python", "helper.py", "pytest"}, {"bash", "-c", "pytest"},
		{"python-helper", "-m", "pytest"}, {"python3..12", "-m", "pytest"},
		{"python.py", "-m", "pytest"}, {"python", "-m", "other_module"},
	} {
		require.False(t, IsPytestCommand(argv), argv)
	}
}

func TestPyTestDiscoverCommandRequiresTheCollectedRuntime(t *testing.T) {
	for _, runtime := range []struct{ name, contents string }{
		{name: "missing report"},
		{name: "invalid report", contents: "invalid"},
		{name: "incomplete report", contents: `{"runtime.name":"CPython"}`},
	} {
		t.Run(runtime.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			executor := &jestCommandExecutor{}
			executor.onExecution = func(string, []string) {
				env := executor.capturedEnvMap
				require.NoError(t, os.WriteFile(env["DD_TEST_OPTIMIZATION_DISCOVERY_FILE"], []byte(`{"module":"tests","suite":"case.py","name":"case","suiteSourceFile":"tests/case.py"}`), 0644))
				if runtime.contents != "" {
					require.NoError(t, os.WriteFile(env["DD_TEST_OPTIMIZATION_DISCOVERY_RUNTIME_FILE"], []byte(runtime.contents), 0644))
				}
			}
			pytest := &PyTest{platform: &testPlatform{}, executor: executor}
			collected, err := pytest.DiscoverCommand(t.Context(), []string{"python", "-m", "pytest"}, RuntimeOptions{})
			require.Error(t, err)
			require.Empty(t, collected.Tests)
			require.Empty(t, collected.Configurations)
			paths, err := filepath.Glob(".testoptimization/*-discovery-*")
			require.NoError(t, err)
			require.Empty(t, paths)
		})
	}
}
