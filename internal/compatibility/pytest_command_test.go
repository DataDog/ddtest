package compatibility

import (
	"context"
	"os"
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
	for _, scenario := range []struct {
		name, config, toml string
		args               []string
		collectionErrors   bool
		noTracer           bool
		noTracerOption     bool
		entryPoint         bool
	}{
		{name: "alternate config", args: []string{"--config-file=alternate.ini"}},
		{name: "bundled override", args: []string{"-qo", "python_files=check_*.py", "checks"}},
		{name: "file selector", args: []string{"checks/check_case.py"}},
		{name: "node selector", args: []string{"checks/check_case.py::test_case"}},
		{name: "pytest entry point", args: []string{"checks/check_case.py"}, entryPoint: true},
		{name: "configured positional selector", config: "[pytest]\naddopts=checks\ntestpaths=tests/unit\npython_files=check_*.py\n"},
		{name: "configured wildcard", config: "[pytest]\ntestpaths=checks/*\npython_files=check_*.py\n"},
		{name: "TOML argument boundary", toml: "[tool.pytest.ini_options]\ntestpaths=[\"checks\"]\npython_files=[\"check_*.py\"]\naddopts=[\"--junitxml=reports/O'Reilly.xml\"]\n"},
		{name: "collection errors", config: "[pytest]\npython_files=check_*.py\n", args: []string{"--maxfail=0", "checks"}, collectionErrors: true},
		{name: "missing instrumentation", args: []string{"checks/check_case.py"}, noTracer: true},
		{name: "disabled instrumentation", args: []string{"checks/check_case.py"}, noTracerOption: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			root := t.TempDir()
			writeFixture(t, root, "checks/check_case.py", `from pathlib import Path
import pytest

@pytest.fixture
def setup_case():
    Path("fixture-executed").touch()

def test_case(setup_case):
    Path("test-body-executed").touch()
`)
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
			if scenario.collectionErrors {
				writeFixture(t, root, "checks/check_broken.py", "import missing_package_for_collection\n")
			}
			writeFixture(t, root, ".testoptimization/runner/parallel-runners.txt", "saved worker plan")
			writeFixture(t, root, ".testoptimization/tests-discovery/tests.json", "saved discovery report")
			t.Chdir(root)
			pytest := framework.NewPytest(platform.NewPython())
			options := framework.RuntimeOptions{Env: map[string]string{
				"PYTEST_ADDOPTS":                       "--ddtrace --maxfail=1 --import-mode=importlib",
				"PYTEST_PLUGINS":                       "",
				"DD_INSTRUMENTATION_TELEMETRY_ENABLED": "false",
			}}
			if scenario.noTracer || scenario.noTracerOption {
				options.Env["PYTEST_DISABLE_PLUGIN_AUTOLOAD"] = "1"
				options.Env["PYTEST_ADDOPTS"] = "--ddtrace --import-mode=importlib"
				if scenario.noTracerOption {
					options.Env["PYTEST_ADDOPTS"] = "-q"
				}
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			argv := append([]string{python, "-m", "pytest"}, scenario.args...)
			if scenario.entryPoint {
				argv = append([]string{filepath.Join(filepath.Dir(python), "pytest")}, scenario.args...)
			}
			report, err := pytest.DiscoverCommand(ctx, argv, options)
			tests := report.Tests
			require.NoFileExists(t, filepath.Join(root, "fixture-executed"))
			require.NoFileExists(t, filepath.Join(root, "test-body-executed"))
			switch {
			case scenario.collectionErrors && report.Collection != nil:
				// ddtrace's collection summary names the file that failed, so the other file keeps its tests.
				require.NoError(t, err)
				requireTestSources(t, tests, []string{"checks/check_case.py"})
				require.Len(t, report.Collection.Errors, 1)
				require.Equal(t, "checks/check_broken.py", report.Collection.Errors[0].File)
				require.Contains(t, report.Collection.Errors[0].Message, "missing_package_for_collection")
			case scenario.collectionErrors:
				requirePytestExitCode(t, err, 2)
				require.Nil(t, tests)
			case scenario.noTracerOption:
				require.ErrorIs(t, err, os.ErrNotExist)
				require.Nil(t, tests)
			case scenario.noTracer:
				requirePytestExitCode(t, err, 4)
				require.Nil(t, tests)
			default:
				require.NoError(t, err)
				expected := []string{"checks/check_case.py"}
				requireTestSources(t, tests, expected)
				for _, test := range tests {
					require.Equal(t, filepath.Base(test.SuiteSourceFile), test.Suite)
				}
			}
			for _, file := range []struct{ path, contents string }{
				{".testoptimization/runner/parallel-runners.txt", "saved worker plan"},
				{".testoptimization/tests-discovery/tests.json", "saved discovery report"},
			} {
				contents, readErr := os.ReadFile(file.path)
				require.NoError(t, readErr)
				require.Equal(t, file.contents, string(contents))
			}
			for _, pattern := range []string{".testoptimization/command-discovery-*"} {
				files, globErr := filepath.Glob(pattern)
				require.NoError(t, globErr)
				require.Empty(t, files)
			}
		})
	}
}

// TestPyTestCommandDiscoveryCollectionSummary collects with real pytest and a ddtrace that writes a collection
// summary a project in which a file fails to import and another holds only a skipped test: the summary names the
// broken file, lists the files pytest collected from and the skipped test, and the tests of the other files stay.
func TestPyTestCommandDiscoveryCollectionSummary(t *testing.T) {
	python := requireEnv(t, "DDTEST_PYTHON_BINARY")
	resetSettingsAfterTest(t)
	for _, scenario := range []struct {
		name string
		args []string
	}{
		{name: "a file fails to collect", args: []string{"checks"}},
		{name: "continue on collection errors", args: []string{"--continue-on-collection-errors", "checks"}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			root := t.TempDir()
			writeFixture(t, root, "checks/check_case.py", "def test_case():\n    raise AssertionError('test body executed')\n")
			writeFixture(t, root, "checks/check_skipped.py", "import pytest\n\n@pytest.mark.skip(reason='always')\ndef test_skipped():\n    raise AssertionError('test body executed')\n")
			writeFixture(t, root, "checks/check_broken.py", "import missing_package_for_collection\n")
			writeFixture(t, root, "pytest.ini", "[pytest]\npython_files=check_*.py\n")
			t.Chdir(root)
			pytest := framework.NewPytest(platform.NewPython())
			options := framework.RuntimeOptions{Env: map[string]string{
				"PYTEST_ADDOPTS":                       "--ddtrace --import-mode=importlib",
				"PYTEST_PLUGINS":                       "",
				"DD_INSTRUMENTATION_TELEMETRY_ENABLED": "false",
			}}
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			report, err := pytest.DiscoverCommand(ctx, append([]string{python, "-m", "pytest"}, scenario.args...), options)
			if report.Collection == nil {
				t.Skip("the installed ddtrace writes no collection summary")
			}
			require.NoError(t, err)
			require.NotNil(t, report.Collection)
			requireTestSources(t, report.Tests, []string{"checks/check_case.py"})
			require.Len(t, report.Collection.Errors, 1)
			require.Equal(t, "checks/check_broken.py", report.Collection.Errors[0].File)
			require.Contains(t, report.Collection.Errors[0].Message, "missing_package_for_collection")
			require.Equal(t, []string{"checks/check_case.py", "checks/check_skipped.py"}, report.Collection.CollectedFiles)
			requireTestSources(t, report.Collection.StaticSkips, []string{"checks/check_skipped.py"})
			require.Equal(t, "test_skipped", report.Collection.StaticSkips[0].Name)
		})
	}
}
