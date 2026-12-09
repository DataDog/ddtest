package framework

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPyTestDiscoverMarkedCommandLoadsThePluginAfterTheProjectsPaths(t *testing.T) {
	t.Chdir(t.TempDir())
	argv := []string{"worker/python", "-m", "pytest", "tests"}
	platform := &testPlatform{env: map[string]string{
		"PYTEST_ADDOPTS": "--ddtrace --collect-only", "PYTHONPATH": "project-path", "PYTEST_PLUGINS": "project_plugin",
	}}
	executor := &jestCommandExecutor{}
	var directory string
	executor.onExecution = func(name string, args []string) {
		require.Equal(t, argv[0], name)
		require.Equal(t, argv[1:], args)
		env := executor.capturedEnvMap
		require.Equal(t, "--ddtrace --collect-only -p ddtest_unskippable_markers", env["PYTEST_ADDOPTS"])
		require.Equal(t, "project_plugin", env["PYTEST_PLUGINS"])
		paths := filepath.SplitList(env["PYTHONPATH"])
		require.Len(t, paths, 2)
		require.Equal(t, "project-path", paths[0])
		directory = paths[1]
		require.True(t, filepath.IsAbs(directory))
		require.FileExists(t, filepath.Join(directory, "ddtest_unskippable_markers.py"))
		require.Equal(t, filepath.Join(directory, "markers.json"), env["DDTEST_PYTEST_MARKERS_REPORT"])
		root, err := os.Getwd()
		require.NoError(t, err)
		report := map[string]any{"collected": true, "files": []string{filepath.Join(root, "tests/test_case.py")}, "unskippable": []string{filepath.Join(root, "tests/test_case.py")}}
		data, err := json.Marshal(report)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(env["DDTEST_PYTEST_MARKERS_REPORT"], data, 0644))
		require.NoError(t, os.WriteFile(env["DD_TEST_OPTIMIZATION_DISCOVERY_FILE"], []byte(`{"module":"tests","suite":"test_case.py","name":"test_case","suiteSourceFile":"tests/test_case.py"}`), 0644))
	}
	pytest := &PyTest{platform: platform, executor: executor}
	tests, unskippable, err := pytest.DiscoverMarkedCommand(t.Context(), argv, RuntimeOptions{})
	require.NoError(t, err)
	require.Len(t, tests, 1)
	require.Equal(t, []string{"tests/test_case.py"}, unskippable)
	require.Equal(t, "project-path", platform.env["PYTHONPATH"])
	require.Equal(t, "--ddtrace --collect-only", platform.env["PYTEST_ADDOPTS"])
	require.NoDirExists(t, directory)
}

// The plugin, run by a real pytest, reports the markers a conftest hook adds, as dd-trace-py's tests/conftest.py adds
// skipif(False, reason="datadog_itr_unskippable") to the tests it runs in subprocesses, and not the tests it leaves.
// requirePytest returns a python3 that can import pytest, and skips the test without one.
func requirePytest(t *testing.T) string {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("requires python3")
	}
	if err := exec.Command(python, "-c", "import pytest").Run(); err != nil {
		t.Skip("requires pytest")
	}
	return python
}

func TestPytestMarkersPluginReportsMarkersConftestHooksAdd(t *testing.T) {
	python := requirePytest(t)
	project := t.TempDir()
	plugin := t.TempDir()
	write := func(directory, name, contents string) {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(directory, name)), 0755))
		require.NoError(t, os.WriteFile(filepath.Join(directory, name), []byte(contents), 0644))
	}
	write(plugin, "ddtest_unskippable_markers.py", pytestMarkersScript)
	write(project, "pytest.ini", "[pytest]\nmarkers =\n    subprocess: runs in a subprocess\n    snapshot: compares with a snapshot\n")
	write(project, "tests/conftest.py", strings.Join([]string{
		"import pytest",
		`ITR_UNSKIPPABLE_REASON = "datadog_itr_unskippable"`,
		// dd-trace-py's hook is tryfirst; a plain one runs later, and the plugin must still see its markers.
		"def pytest_collection_modifyitems(session, config, items):",
		"    for item in items:",
		`        if item.get_closest_marker("subprocess") is not None:`,
		"            item.add_marker(pytest.mark.skipif(False, reason=ITR_UNSKIPPABLE_REASON))",
		"",
	}, "\n"))
	// A hook wrapper adds its markers after every ordinary hook, trylast ones included.
	write(project, "tests/wrapped/conftest.py", strings.Join([]string{
		"import pytest",
		"@pytest.hookimpl(hookwrapper=True)",
		"def pytest_collection_modifyitems(session, config, items):",
		"    yield",
		"    for item in items:",
		`        if item.get_closest_marker("snapshot") is not None:`,
		`            item.add_marker(pytest.mark.skipif(False, reason="datadog_itr_unskippable"))`,
		"",
	}, "\n"))
	write(project, "tests/wrapped/test_wrapped.py", "import pytest\n@pytest.mark.snapshot\ndef test_wrapped(): pass\n")
	write(project, "tests/test_plain.py", "def test_plain(): pass\n")
	write(project, "tests/test_marked.py", "import pytest\n@pytest.mark.subprocess\ndef test_marked(): pass\ndef test_plain(): pass\n")
	report := filepath.Join(t.TempDir(), "markers.json")
	command := exec.Command(python, "-m", "pytest", "--collect-only", "-q", "-p", "ddtest_unskippable_markers", "tests")
	command.Dir = project
	command.Env = append(os.Environ(), "PYTHONPATH="+plugin, "PYTEST_DISABLE_PLUGIN_AUTOLOAD=1", "PYTEST_ADDOPTS=", "DDTEST_PYTEST_MARKERS_REPORT="+report)
	output, err := command.CombinedOutput()
	require.NoError(t, err, string(output))
	data, err := os.ReadFile(report)
	require.NoError(t, err)
	var markers pytestMarkersReport
	require.NoError(t, json.Unmarshal(data, &markers))
	resolved, err := filepath.EvalSymlinks(project)
	require.NoError(t, err)
	for i, file := range markers.Files {
		markers.Files[i] = reportedSourceFile(resolved, file)
	}
	for i, file := range markers.Unskippable {
		markers.Unskippable[i] = reportedSourceFile(resolved, file)
	}
	require.True(t, markers.Collected)
	require.Equal(t, []string{"tests/test_marked.py", "tests/test_plain.py", "tests/wrapped/test_wrapped.py"}, markers.Files)
	require.Equal(t, []string{"tests/test_marked.py", "tests/wrapped/test_wrapped.py"}, markers.Unskippable)
}

// pytest imports -p plugins before it loads the initial conftest files, so when one of those fails to import, the
// plugin has already reported that it loaded, and ddtest treats the failure as the command's own instead of
// collecting again without the plugin.
func TestPytestMarkersPluginReportsThatItLoadedBeforeAConftestFails(t *testing.T) {
	python := requirePytest(t)
	project, plugin := t.TempDir(), t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(plugin, pytestMarkersModule+".py"), []byte(pytestMarkersScript), 0644))
	require.NoError(t, os.MkdirAll(filepath.Join(project, "tests"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(project, "tests", "conftest.py"), []byte("import missing_module\n"), 0644))
	report := filepath.Join(t.TempDir(), "markers.json")
	command := exec.Command(python, "-m", "pytest", "--collect-only", "-q", "-p", pytestMarkersModule, "tests")
	command.Dir = project
	command.Env = append(os.Environ(), "PYTHONPATH="+plugin, "PYTEST_DISABLE_PLUGIN_AUTOLOAD=1", "PYTEST_ADDOPTS=", pytestMarkersReportEnv+"="+report)
	output, err := command.CombinedOutput()
	require.Error(t, err, string(output))
	require.Contains(t, string(output), "missing_module")
	data, err := os.ReadFile(report)
	require.NoError(t, err, string(output))
	require.JSONEq(t, `{"collected":false}`, string(data))
}

// pytest skips pytest_collection_modifyitems, and with it the markers conftest hooks add, when it stops collecting
// early, as with --maxfail, yet it still calls pytest_collection_finish. The plugin then reports that collection
// didn't finish, so the source checks decide.
func TestPytestMarkersPluginReportsCollectionThatStoppedEarly(t *testing.T) {
	python := requirePytest(t)
	project, plugin := t.TempDir(), t.TempDir()
	write := func(directory, name, contents string) {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(directory, name)), 0755))
		require.NoError(t, os.WriteFile(filepath.Join(directory, name), []byte(contents), 0644))
	}
	write(plugin, pytestMarkersModule+".py", pytestMarkersScript)
	write(project, "pytest.ini", "[pytest]\nmarkers =\n    subprocess: runs in a subprocess\n")
	write(project, "tests/conftest.py", strings.Join([]string{
		"import pytest",
		"def pytest_collection_modifyitems(session, config, items):",
		"    for item in items:",
		`        if item.get_closest_marker("subprocess") is not None:`,
		`            item.add_marker(pytest.mark.skipif(False, reason="datadog_itr_unskippable"))`,
		"",
	}, "\n"))
	write(project, "tests/test_a.py", "import pytest\n@pytest.mark.subprocess\ndef test_marked(): pass\n")
	write(project, "tests/test_b.py", "import missing_module\n")
	write(project, "tests/test_c.py", "def test_plain(): pass\n")
	report := filepath.Join(t.TempDir(), "markers.json")
	command := exec.Command(python, "-m", "pytest", "--collect-only", "-q", "--maxfail=1", "-p", pytestMarkersModule, "tests")
	command.Dir = project
	command.Env = append(os.Environ(), "PYTHONPATH="+plugin, "PYTEST_DISABLE_PLUGIN_AUTOLOAD=1", "PYTEST_ADDOPTS=", pytestMarkersReportEnv+"="+report)
	output, err := command.CombinedOutput()
	require.Error(t, err, string(output))
	data, err := os.ReadFile(report)
	require.NoError(t, err, string(output))
	require.JSONEq(t, `{"collected":false}`, string(data), string(output))
}
