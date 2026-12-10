package framework

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DataDog/ddtest/internal/constants"
	"github.com/DataDog/ddtest/internal/ext"
	"github.com/stretchr/testify/require"
)

// writeSplitFileTestsPlan writes the plan's tests of split files in a new
// current directory.
func writeSplitFileTestsPlan(t *testing.T, listed map[string][]string) string {
	t.Helper()
	dir := t.TempDir()
	t.Chdir(dir)
	data, err := json.Marshal(listed)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(constants.SplitFileTestsPath), 0o755))
	require.NoError(t, os.WriteFile(constants.SplitFileTestsPath, data, 0o644))
	return dir
}

func TestSelectSplitFileTests(t *testing.T) {
	listed := map[string][]string{
		"tests/test_long.py": {"tests/test_long.py::test_a", "tests/test_long.py::test_b", "tests/test_long.py::TestC::test_m"},
	}
	writeSplitFileTestsPlan(t, listed)
	// Filters name files relative to the directory pytest runs in, as ddtrace's
	// test filter takes them.
	long := "tests/test_long.py"

	for _, tt := range []struct {
		name           string
		lines          []string
		args           []string
		filters        map[string]map[string][]string
		onlySplitFiles bool
	}{
		{
			name:           "last part drops the tests of the other parts",
			lines:          []string{"tests/test_long.py"},
			args:           []string{"tests/test_long.py"},
			filters:        map[string]map[string][]string{long: {"drop": listed["tests/test_long.py"]}},
			onlySplitFiles: true,
		},
		{
			name:           "other parts keep their tests, passed as the file",
			lines:          []string{"tests/test_long.py::test_a", "tests/test_other.py", "tests/test_long.py::TestC::test_m"},
			args:           []string{"tests/test_long.py", "tests/test_other.py"},
			filters:        map[string]map[string][]string{long: {"keep": {"tests/test_long.py::test_a", "tests/test_long.py::TestC::test_m"}}},
			onlySplitFiles: false,
		},
		{
			name:           "last part keeps the tests of parts in the same batch",
			lines:          []string{"tests/test_long.py::test_b", "tests/test_long.py"},
			args:           []string{"tests/test_long.py"},
			filters:        map[string]map[string][]string{long: {"drop": {"tests/test_long.py::test_a", "tests/test_long.py::TestC::test_m"}}},
			onlySplitFiles: true,
		},
		{
			name:           "last part with all other parts drops nothing",
			lines:          []string{"tests/test_long.py::test_a", "tests/test_long.py::test_b", "tests/test_long.py::TestC::test_m", "tests/test_long.py"},
			args:           []string{"tests/test_long.py"},
			filters:        map[string]map[string][]string{long: {"drop": {}}},
			onlySplitFiles: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			selection, err := selectSplitFileTests(tt.lines)
			require.NoError(t, err)
			require.Equal(t, tt.args, selection.args)
			require.Equal(t, tt.filters, selection.filters)
			require.Equal(t, tt.onlySplitFiles, selection.onlySplitFiles)
		})
	}
}

func TestSelectSplitFileTestsLeavesLinesAloneWithoutSplitFiles(t *testing.T) {
	t.Chdir(t.TempDir())
	lines := []string{"tests/test_a.py", "tests/test_b.py::test_x"}

	selection, err := selectSplitFileTests(lines)

	require.NoError(t, err)
	require.Equal(t, lines, selection.args)
	require.Empty(t, selection.filters)
}

func TestSelectSplitFileTestsRejectsAnUnreadablePlan(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.MkdirAll(filepath.Dir(constants.SplitFileTestsPath), 0o755))
	require.NoError(t, os.WriteFile(constants.SplitFileTestsPath, []byte("{"), 0o644))

	_, err := selectSplitFileTests([]string{"tests/test_a.py"})

	require.ErrorContains(t, err, "parse split file tests")
}

func TestAppendPytestAddOpts(t *testing.T) {
	t.Setenv(pytestAddOptsEnvVar, "-q")
	require.Equal(t, "--ddtrace --new", appendPytestAddOpts(map[string]string{pytestAddOptsEnvVar: "--ddtrace"}, "--new"))
	require.Equal(t, "-q --new", appendPytestAddOpts(map[string]string{}, "--new"))
	require.Equal(t, "--new", appendPytestAddOpts(map[string]string{pytestAddOptsEnvVar: ext.UnsetEnvironment}, "--new"))
	require.Equal(t, "--new", appendPytestAddOpts(map[string]string{pytestAddOptsEnvVar: ""}, "--new"))
}

func TestShellQuote(t *testing.T) {
	require.Equal(t, `'/tmp/a b/filters.json'`, shellQuote("/tmp/a b/filters.json"))
	require.Equal(t, `'C:\Users\O'"'"'Brien\filters.json'`, shellQuote(`C:\Users\O'Brien\filters.json`))
}

// testFilterPath reads the path that PYTEST_ADDOPTS passes to
// --ddtrace-test-filter, as shellQuote quotes it.
func testFilterPath(addOpts string) string {
	_, value, ok := strings.Cut(addOpts, testFilterOption+"=")
	if !ok {
		return ""
	}
	return strings.ReplaceAll(strings.TrimSuffix(strings.TrimPrefix(value, "'"), "'"), `'"'"'`, "'")
}

// splitFilterExecutor stands in for pytest: it records the run and, when
// apply is set, marks the filter applied as ddtrace does.
type splitFilterExecutor struct {
	mockCommandExecutor
	apply   bool
	args    []string
	dir     string
	filters map[string]map[string][]string
	env     map[string]string
}

func (e *splitFilterExecutor) Run(ctx context.Context, name string, args []string, env map[string]string) error {
	e.args, e.env = args, env
	if path := testFilterPath(env[pytestAddOptsEnvVar]); path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var filter struct {
			Dir   string                         `json:"dir"`
			Files map[string]map[string][]string `json:"files"`
		}
		if err := json.Unmarshal(data, &filter); err != nil {
			return err
		}
		e.dir, e.filters = filter.Dir, filter.Files
		if e.apply {
			if err := os.WriteFile(path+".applied", nil, 0o600); err != nil {
				return err
			}
		}
	}
	return e.err
}

func TestPyTest_RunTests_FiltersSplitFiles(t *testing.T) {
	dir := writeSplitFileTestsPlan(t, map[string][]string{"tests/test_long.py": {"tests/test_long.py::test_a"}})
	executor := &splitFilterExecutor{apply: true}
	pytest := &PyTest{executor: executor, platform: &testPlatform{env: map[string]string{pytestAddOptsEnvVar: "--ddtrace"}}}

	require.NoError(t, pytest.RunTests(t.Context(), []string{"tests/test_long.py", "tests/test_other.py"}, nil))

	require.Equal(t, []string{"-m", "pytest", "tests/test_long.py", "tests/test_other.py"}, executor.args)
	require.Equal(t, map[string]map[string][]string{
		"tests/test_long.py": {"drop": {"tests/test_long.py::test_a"}},
	}, executor.filters, "the filter names files relative to the directory pytest runs in")
	require.Equal(t, dir, executor.dir, "the filter names the directory pytest runs in, so that only that session applies it")
	path := testFilterPath(executor.env[pytestAddOptsEnvVar])
	require.True(t, filepath.IsAbs(path), "ddtrace takes only an absolute filter path, got %q", path)
	require.True(t, strings.HasPrefix(executor.env[pytestAddOptsEnvVar], "--ddtrace "), "the filter is added to the run's PYTEST_ADDOPTS")
	_, err := os.Stat(filepath.Dir(path))
	require.True(t, os.IsNotExist(err), "the filter's directory outlives the run")
}

func TestPyTest_RunTests_LeavesRunsWithoutSplitFilesAlone(t *testing.T) {
	t.Chdir(t.TempDir())
	executor := &splitFilterExecutor{}
	pytest := &PyTest{executor: executor, platform: &testPlatform{env: map[string]string{pytestAddOptsEnvVar: "--ddtrace"}}}

	require.NoError(t, pytest.RunTests(t.Context(), []string{"tests/test_a.py::test_x"}, nil))

	require.Equal(t, []string{"-m", "pytest", "tests/test_a.py::test_x"}, executor.args)
	require.Equal(t, "--ddtrace", executor.env[pytestAddOptsEnvVar])
}

func TestPyTest_RunTests_FailsWhenTheSplitFilterDidNotLoad(t *testing.T) {
	writeSplitFileTestsPlan(t, map[string][]string{"tests/test_long.py": {"tests/test_long.py::test_a"}})
	pytest := &PyTest{executor: &splitFilterExecutor{apply: false}, platform: &testPlatform{}}

	err := pytest.RunTests(t.Context(), []string{"tests/test_long.py"}, nil)

	require.ErrorContains(t, err, "without ddtrace's --ddtrace-test-filter")
}

func TestPyTest_SupportsTestFilter(t *testing.T) {
	for name, tt := range map[string]struct {
		override []string
		output   string
		err      error
		want     bool
		wantErr  bool
		wantCall []string
	}{
		"option listed": {
			output:   "ddtrace:\n  --ddtrace-test-filter=PATH\n",
			want:     true,
			wantCall: []string{"python", "-m", "pytest", "--help", "--noconftest", "--no-ddtrace"},
		},
		"option missing": {
			output:   "ddtrace:\n  --ddtrace  Enable Datadog Test Optimization\n",
			wantCall: []string{"python", "-m", "pytest", "--help", "--noconftest", "--no-ddtrace"},
		},
		"command override": {
			override: []string{"poetry", "run", "pytest"},
			output:   "--ddtrace-test-filter=PATH",
			want:     true,
			wantCall: []string{"poetry", "run", "pytest", "--help", "--noconftest", "--no-ddtrace"},
		},
		"command override with an end of options": {
			override: []string{"python", "-m", "pytest", "--", "tests/test_long.py"},
			output:   "--ddtrace-test-filter=PATH",
			want:     true,
			wantCall: []string{"python", "-m", "pytest", "--help", "--noconftest", "--no-ddtrace", "--", "tests/test_long.py"},
		},
		"wrapper forwarding its arguments to pytest": {
			override: []string{"tox", "-e", "py", "--"},
			output:   "--ddtrace-test-filter=PATH",
			want:     true,
			wantCall: []string{"tox", "-e", "py", "--", "--help", "--noconftest", "--no-ddtrace"},
		},
		"pytest failed": {
			err:      errors.New("exit status 4"),
			wantErr:  true,
			wantCall: []string{"python", "-m", "pytest", "--help", "--noconftest", "--no-ddtrace"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			var call []string
			executor := &mockCommandExecutor{output: []byte(tt.output), err: tt.err, onExecution: func(name string, args []string) {
				call = append([]string{name}, args...)
			}}
			pytest := &PyTest{executor: executor, platform: &testPlatform{}, commandOverride: tt.override}

			got, err := pytest.SupportsTestFilter(t.Context())

			require.Equal(t, tt.wantErr, err != nil, "error = %v", err)
			require.Equal(t, tt.want, got)
			require.Equal(t, tt.wantCall, call)
		})
	}
}

func TestPyTest_RunTests_EmptyBatchOfSplitFiles(t *testing.T) {
	writeSplitFileTestsPlan(t, map[string][]string{"tests/test_long.py": {"tests/test_long.py::test_a"}})
	cmd := exec.Command(os.Args[0], "-test.run=^TestPyTest_ExitHelper$")
	cmd.Env = append(os.Environ(), "DDTEST_PYTEST_EXIT_HELPER=5")
	noTests := cmd.Run()
	require.Error(t, noTests)

	for _, tt := range []struct {
		lines   []string
		wantErr bool
	}{
		{lines: []string{"tests/test_long.py::test_a"}, wantErr: false},
		{lines: []string{"tests/test_long.py::test_a", "tests/test_other.py"}, wantErr: true},
	} {
		pytest := &PyTest{
			executor: &splitFilterExecutor{apply: true, mockCommandExecutor: mockCommandExecutor{err: noTests}},
			platform: &testPlatform{},
		}
		err := pytest.RunTests(t.Context(), tt.lines, nil)
		if tt.wantErr {
			require.ErrorIs(t, err, noTests, "lines %v", tt.lines)
		} else {
			require.NoError(t, err, "lines %v", tt.lines)
		}
	}
}
