package compatibility

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/DataDog/ddtest/internal/framework"
	"github.com/DataDog/ddtest/internal/platform"
	"github.com/stretchr/testify/require"
)

func TestPyTestCommandDiscovery(t *testing.T) {
	python := requireEnv(t, "DDTEST_PYTHON_BINARY")
	resetSettingsAfterTest(t)
	runtimeOutput, err := exec.Command(python, "-c", `import json,platform; print(json.dumps({"runtime.name":platform.python_implementation(),"runtime.version":platform.python_version(),"os.platform":platform.system(),"os.architecture":platform.machine(),"os.version":platform.release()}))`).Output()
	require.NoError(t, err)
	var actualRuntime map[string]string
	require.NoError(t, json.Unmarshal(runtimeOutput, &actualRuntime))
	for _, scenario := range []struct {
		name, config, toml string
		args               []string
		partialErrors      bool
		noTracer           bool
		entryPoint         bool
		unskippable        bool
	}{
		{name: "alternate config", args: []string{"--config-file=alternate.ini"}},
		{name: "bundled override", args: []string{"-qo", "python_files=check_*.py", "checks"}},
		{name: "file selector", args: []string{"checks/check_case.py"}},
		{name: "node selector", args: []string{"checks/check_case.py::test_case"}},
		{name: "pytest entry point", args: []string{"checks/check_case.py"}, entryPoint: true},
		{name: "dynamic unskippable marker", config: "[pytest]\npython_files=check_*.py\n", args: []string{"checks"}, unskippable: true},
		{name: "configured positional selector", config: "[pytest]\naddopts=checks\ntestpaths=tests/unit\npython_files=check_*.py\n"},
		{name: "configured wildcard", config: "[pytest]\ntestpaths=checks/*\npython_files=check_*.py\n"},
		{name: "TOML argument boundary", toml: "[tool.pytest.ini_options]\ntestpaths=[\"checks\"]\npython_files=[\"check_*.py\"]\naddopts=[\"--junitxml=reports/O'Reilly.xml\"]\n"},
		{name: "partial collection errors", config: "[pytest]\npython_files=check_*.py\n", args: []string{"--continue-on-collection-errors", "--maxfail=0", "checks"}, partialErrors: true},
		{name: "missing instrumentation", args: []string{"checks/check_case.py"}, noTracer: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			root := t.TempDir()
			writeFixture(t, root, "checks/check_case.py", "def test_case():\n    raise AssertionError('test body executed during discovery')\n")
			writeFixture(t, root, "tests/unit/test_unit.py", "def test_unit():\n    raise AssertionError('unselected test executed')\n")
			writeFixture(t, root, "alternate.ini", "[pytest]\ntestpaths=checks\npython_files=check_*.py\n")
			if scenario.toml != "" {
				writeFixture(t, root, "pyproject.toml", scenario.toml)
			} else {
				config := scenario.config
				if config == "" {
					config = "[pytest]\ntestpaths=tests/unit\n"
				}
				writeFixture(t, root, "pytest.ini", config)
			}
			if scenario.unskippable {
				writeFixture(t, root, "checks/check_other.py", "def test_other():\n    raise AssertionError('test body executed during discovery')\n")
				writeFixture(t, root, "checks/conftest.py", `import pytest

def pytest_collection_modifyitems(items):
    for item in items:
        if item.path.name == "check_case.py":
            item.add_marker(getattr(pytest.mark, "datadog_itr_" + "unskippable"))
`)
			}
			if scenario.partialErrors {
				writeFixture(t, root, "checks/check_broken.py", "import missing_package_for_collection_guard\n")
			}
			writeFixture(t, root, ".testoptimization/runner/parallel-runners.txt", "saved worker plan")
			writeFixture(t, root, ".testoptimization/tests-discovery/tests.json", "saved discovery report")
			t.Chdir(root)
			pytest := framework.NewPytest(platform.NewPython())
			options := framework.RuntimeOptions{Env: map[string]string{
				"DD_TEST_OPTIMIZATION_RUNNER_RUNTIME_TAGS": `{"runtime.version":"0.0.0","os.platform":"not-the-worker"}`,
				"PYTEST_ADDOPTS":                       "--ddtrace --maxfail=1 --import-mode=importlib",
				"PYTEST_PLUGINS":                       "",
				"DD_INSTRUMENTATION_TELEMETRY_ENABLED": "false",
			}}
			if scenario.noTracer {
				options.Env["PYTEST_DISABLE_PLUGIN_AUTOLOAD"] = "1"
				options.Env["PYTEST_ADDOPTS"] = "--import-mode=importlib"
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			argv := append([]string{python, "-m", "pytest"}, scenario.args...)
			if scenario.entryPoint {
				argv = append([]string{filepath.Join(filepath.Dir(python), "pytest")}, scenario.args...)
			}
			collected, err := pytest.DiscoverCommand(ctx, argv, options)
			tests := collected.Tests
			switch {
			case scenario.partialErrors:
				requirePytestExitCode(t, err, 2)
				require.Nil(t, tests)
			case scenario.noTracer:
				requirePytestExitCode(t, err, 3)
				require.Nil(t, tests)
			default:
				require.NoError(t, err)
				expected := []string{"checks/check_case.py"}
				if scenario.unskippable {
					expected = append(expected, "checks/check_other.py")
				}
				requireTestSources(t, tests, expected)
				for _, test := range tests {
					require.Equal(t, filepath.Base(test.SuiteSourceFile), test.Suite)
					require.Equal(t, scenario.unskippable && test.SuiteSourceFile == "checks/check_case.py", test.Unskippable)
				}
				require.Equal(t, actualRuntime, collected.Configurations)
			}
			for _, file := range []struct{ path, contents string }{
				{".testoptimization/runner/parallel-runners.txt", "saved worker plan"},
				{".testoptimization/tests-discovery/tests.json", "saved discovery report"},
			} {
				contents, readErr := os.ReadFile(file.path)
				require.NoError(t, readErr)
				require.Equal(t, file.contents, string(contents))
			}
			for _, pattern := range []string{".testoptimization/command-discovery-*", ".testoptimization/pytest-discovery-*"} {
				files, globErr := filepath.Glob(pattern)
				require.NoError(t, globErr)
				require.Empty(t, files)
			}
		})
	}
}
