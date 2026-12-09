package compatibility

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/DataDog/ddtest/internal/framework"
	"github.com/DataDog/ddtest/internal/platform"
	"github.com/DataDog/ddtest/internal/testoptimization"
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
			tests, err := pytest.DiscoverCommand(ctx, argv, options)
			require.NoFileExists(t, filepath.Join(root, "fixture-executed"))
			require.NoFileExists(t, filepath.Join(root, "test-body-executed"))
			switch {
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

// TestPyTestCollectCommandNamesTheFilesThatFailed collects with real pytest and ddtrace a project in which a file
// fails to import: ddtest's plugin names it with pytest's message, and the other file keeps its tests. A Python
// that ignores PYTHONPATH can't load the plugin, and the command is collected again without it.
func TestPyTestCollectCommandNamesTheFilesThatFailed(t *testing.T) {
	python := requireEnv(t, "DDTEST_PYTHON_BINARY")
	resetSettingsAfterTest(t)
	for _, scenario := range []struct {
		name         string
		argv         []string
		broken       bool
		continueOn   bool
		wantReported bool
	}{
		{name: "a file fails to collect", argv: []string{python, "-m", "pytest", "checks"}, broken: true, wantReported: true},
		{name: "continue on collection errors", argv: []string{python, "-m", "pytest", "--continue-on-collection-errors", "checks"}, broken: true, continueOn: true, wantReported: true},
		{name: "every file collects", argv: []string{python, "-m", "pytest", "checks"}, wantReported: true},
		{name: "python ignores PYTHONPATH", argv: []string{python, "-I", "-m", "pytest", "checks"}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			root := t.TempDir()
			writeFixture(t, root, "checks/check_case.py", "def test_case():\n    raise AssertionError('test body executed')\n")
			writeFixture(t, root, "pytest.ini", "[pytest]\npython_files=check_*.py\n")
			if scenario.broken {
				writeFixture(t, root, "checks/check_broken.py", "import missing_package_for_collection\n")
			}
			t.Chdir(root)
			pytest := framework.NewPytest(platform.NewPython())
			options := framework.RuntimeOptions{Env: map[string]string{
				"PYTEST_ADDOPTS":                       "--ddtrace --import-mode=importlib",
				"PYTEST_PLUGINS":                       "",
				"DD_INSTRUMENTATION_TELEMETRY_ENABLED": "false",
			}}
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			tests, report, err := pytest.CollectCommand(ctx, scenario.argv, options)
			if !scenario.wantReported {
				require.NoError(t, err)
				require.Nil(t, report)
				requireTestSources(t, tests, []string{"checks/check_case.py"})
				return
			}
			require.NotNil(t, report)
			if !scenario.broken {
				require.NoError(t, err)
				require.Empty(t, report.Errors)
				requireTestSources(t, tests, []string{"checks/check_case.py"})
				return
			}
			if scenario.continueOn {
				require.NoError(t, err)
			} else {
				requirePytestExitCode(t, err, 2)
			}
			require.Len(t, report.Errors, 1)
			require.Equal(t, "checks/check_broken.py", report.Errors[0].File)
			require.Contains(t, report.Errors[0].Message, "missing_package_for_collection")
			requireTestSources(t, tests, []string{"checks/check_case.py"})
		})
	}
}

// TestPyTestCollectCommandListsTheFilesAndStaticSkips collects with real pytest and ddtrace a project with static
// skips, a file whose tests are all skipped and a file the command deselects. ddtest's plugin lists every file pytest
// collected from, and names the static skips as ddtrace's discovery names its tests: the same project without the
// skip markers yields exactly the static skips as extra tests.
func TestPyTestCollectCommandListsTheFilesAndStaticSkips(t *testing.T) {
	python := requireEnv(t, "DDTEST_PYTHON_BINARY")
	resetSettingsAfterTest(t)
	collect := func(t *testing.T, markers bool) ([]testoptimization.Test, *framework.CollectionReport) {
		t.Helper()
		skip, skipif, skipifString := "", "", ""
		if markers {
			skip, skipif, skipifString = "@pytest.mark.skip\n", "@pytest.mark.skipif(True, reason='static')\n", "@pytest.mark.skipif('False', reason='evaluated as it runs')\n"
		}
		root := t.TempDir()
		writeFixture(t, root, "pytest.ini", "[pytest]\npython_files=check_*.py\n")
		writeFixture(t, root, "checks/check_case.py", "import pytest\n\n"+
			"def test_case():\n    raise AssertionError('test body executed')\n\n"+
			skip+"def test_skipped():\n    pass\n\n"+
			skipif+"def test_skipped_if():\n    pass\n\n"+
			skipifString+"def test_skipped_if_string():\n    pass\n\n"+
			skip+"@pytest.mark.parametrize('value', [1, 2])\ndef test_parametrized(value):\n    pass\n")
		writeFixture(t, root, "checks/check_all_skipped.py", "import pytest\n\n"+skip+"def test_all_skipped():\n    pass\n")
		writeFixture(t, root, "checks/check_dropme.py", "def test_deselected():\n    pass\n")
		t.Chdir(root)
		pytest := framework.NewPytest(platform.NewPython())
		options := framework.RuntimeOptions{Env: map[string]string{
			"PYTEST_ADDOPTS":                       "--ddtrace --import-mode=importlib",
			"PYTEST_PLUGINS":                       "",
			"DD_INSTRUMENTATION_TELEMETRY_ENABLED": "false",
		}}
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		tests, report, err := pytest.CollectCommand(ctx, []string{python, "-m", "pytest", "-k", "not dropme", "checks"}, options)
		require.NoError(t, err)
		require.NotNil(t, report)
		require.Empty(t, report.Errors)
		return tests, report
	}
	identity := func(test testoptimization.Test) string {
		return test.SuiteSourceFile + "|" + test.Module + "|" + test.Suite + "|" + test.Name + "|" + test.Parameters
	}
	identities := func(tests []testoptimization.Test) []string {
		names := make([]string, 0, len(tests))
		for _, test := range tests {
			names = append(names, identity(test))
		}
		slices.Sort(names)
		return names
	}

	tests, report := collect(t, true)
	require.Equal(t, []string{"checks/check_all_skipped.py", "checks/check_case.py", "checks/check_dropme.py"}, report.Files,
		"a file whose tests are all skipped or deselected is still a file pytest collected from")
	for _, test := range tests {
		require.Equal(t, "checks/check_case.py", test.SuiteSourceFile)
	}
	staticSkips := make([]string, 0, len(report.StaticSkips))
	for _, test := range report.StaticSkips {
		staticSkips = append(staticSkips, test.Name)
	}
	slices.Sort(staticSkips)
	require.Equal(t, []string{"test_all_skipped", "test_parametrized[1]", "test_parametrized[2]", "test_skipped", "test_skipped_if"}, staticSkips,
		"a skipif whose condition is a string runs, and a deselected test is no static skip")

	unmarked, unmarkedReport := collect(t, false)
	require.Equal(t, report.Files, unmarkedReport.Files)
	require.NotNil(t, unmarkedReport.StaticSkips)
	require.Empty(t, unmarkedReport.StaticSkips)
	require.Equal(t, identities(unmarked), identities(append(slices.Clone(tests), report.StaticSkips...)),
		"the static skips are the tests ddtrace's discovery would have written without the markers, in its records")
}
