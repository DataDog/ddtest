package discovery

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/DataDog/ddtest/internal/testoptimization"
	"github.com/stretchr/testify/require"
)

type commandDiscoveryExecutor struct {
	collect func(context.Context, string, []string, map[string]string) ([]byte, error)
}

func (e commandDiscoveryExecutor) CombinedOutput(ctx context.Context, name string, args []string, env map[string]string) ([]byte, error) {
	return e.collect(ctx, name, args, env)
}

func (e commandDiscoveryExecutor) Run(context.Context, string, []string, map[string]string) error {
	panic("discovery must capture the command output")
}

func TestDiscoverCommandIsolatesReportsAndPreservesArguments(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.MkdirAll(filepath.Dir(TestsFilePath), 0755))
	require.NoError(t, os.WriteFile(TestsFilePath, []byte("saved discovery"), 0644))
	plan := filepath.Join(".testoptimization", "runner", "parallel-runners.txt")
	require.NoError(t, os.MkdirAll(filepath.Dir(plan), 0755))
	require.NoError(t, os.WriteFile(plan, []byte("saved plan"), 0644))
	args := []string{"-m", "pytest", "--config-file=alternate.ini", "-qo", "python_files=check_*.py", "checks/test_case.py::test_case"}
	provided := map[string]string{"PYTEST_ADDOPTS": "--maxfail=1", "DD_API_KEY": "unused"}
	seen := map[string]bool{}
	executor := commandDiscoveryExecutor{collect: func(_ context.Context, name string, actual []string, env map[string]string) ([]byte, error) {
		require.Equal(t, "worker-python", name)
		require.Equal(t, args, actual)
		require.Equal(t, "--maxfail=1", env["PYTEST_ADDOPTS"])
		require.Equal(t, "dummy_key", env["DD_API_KEY"])
		report := env["DD_TEST_OPTIMIZATION_DISCOVERY_FILE"]
		require.True(t, filepath.IsLocal(report))
		require.NotEqual(t, TestsFilePath, report)
		require.False(t, seen[report])
		seen[report] = true
		require.NoError(t, os.WriteFile(report, []byte(`{"module":"checks","suite":"test_case.py","name":"test_case","parameters":"{}","suiteSourceFile":"checks/test_case.py"}`), 0644))
		return nil, nil
	}}
	for range 2 {
		report, err := DiscoverCommand(t.Context(), executor, "worker-python", args, provided)
		tests := report.Tests
		require.NoError(t, err)
		require.Len(t, tests, 1)
		require.Equal(t, "checks.test_case.py", tests[0].DatadogSuiteId())
		require.Equal(t, "checks/test_case.py", tests[0].SuiteSourceFile)
	}
	require.Equal(t, map[string]string{"PYTEST_ADDOPTS": "--maxfail=1", "DD_API_KEY": "unused"}, provided)
	for _, file := range []struct{ path, contents string }{{TestsFilePath, "saved discovery"}, {plan, "saved plan"}} {
		data, err := os.ReadFile(file.path)
		require.NoError(t, err)
		require.Equal(t, file.contents, string(data))
	}
	for report := range seen {
		require.NoDirExists(t, filepath.Dir(report))
	}
}

func TestDiscoverCommandRejectsFailedMissingAndInvalidReports(t *testing.T) {
	failure := errors.New("collection failed")
	for _, scenario := range []struct {
		name, report string
		commandError error
		cancel       bool
	}{
		{name: "command failed after a partial report", report: `{}`, commandError: failure},
		{name: "report missing"},
		{name: "invalid report", report: `{invalid`},
		{name: "cancellation after report", report: `{}`, cancel: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			require.NoError(t, os.MkdirAll(filepath.Dir(TestsFilePath), 0755))
			require.NoError(t, os.WriteFile(TestsFilePath, []byte(`{"name":"stale"}`), 0644))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var report string
			executor := commandDiscoveryExecutor{collect: func(_ context.Context, _ string, _ []string, env map[string]string) ([]byte, error) {
				report = env["DD_TEST_OPTIMIZATION_DISCOVERY_FILE"]
				if scenario.report != "" {
					require.NoError(t, os.WriteFile(report, []byte(scenario.report), 0644))
				}
				if scenario.cancel {
					cancel()
				}
				return nil, scenario.commandError
			}}
			discovered, err := DiscoverCommand(ctx, executor, "python", []string{"-m", "pytest"}, nil)
			tests := discovered.Tests
			require.Error(t, err)
			require.Nil(t, tests)
			if scenario.commandError != nil {
				require.ErrorIs(t, err, scenario.commandError)
			}
			if scenario.cancel {
				require.ErrorIs(t, err, context.Canceled)
			}
			require.NoDirExists(t, filepath.Dir(report))
		})
	}
}

func TestDiscoverCommandCancellationBeforeStartup(t *testing.T) {
	t.Chdir(t.TempDir())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	executor := commandDiscoveryExecutor{collect: func(context.Context, string, []string, map[string]string) ([]byte, error) {
		t.Fatal("cancelled discovery started a process")
		return nil, nil
	}}
	_, err := DiscoverCommand(ctx, executor, "python", nil, nil)
	require.ErrorIs(t, err, context.Canceled)
	require.NoDirExists(t, ".testoptimization")
}

// collectedTest and brokenFileSummary are what ddtrace's pytest discovery writes when checks/check_broken.py fails
// to import and checks/check_case.py holds a test and a static skip.
const (
	collectedTest     = `{"module":"checks","suite":"check_case.py","name":"test_case","parameters":"","suiteSourceFile":"checks/check_case.py","unskippable":false}`
	brokenFileSummary = `{"errors": [{"file": "checks/check_broken.py", "message": "ModuleNotFoundError: No module named 'missing'"}], "collectedFiles": ["checks/check_case.py"], "staticSkips": [{"module": "checks", "suite": "check_case.py", "name": "test_skipped", "parameters": "", "suiteSourceFile": "checks/check_case.py", "unskippable": false}]}`
)

func TestDiscoverCommandReadsTheCollectionSummary(t *testing.T) {
	failure := errors.New("exit status 2")
	brokenFile := &CollectionSummary{
		Errors:         []CollectionError{{File: "checks/check_broken.py", Message: "ModuleNotFoundError: No module named 'missing'"}},
		CollectedFiles: []string{"checks/check_case.py"},
		StaticSkips:    []testoptimization.Test{{Module: "checks", Suite: "check_case.py", Name: "test_skipped", SuiteSourceFile: "checks/check_case.py"}},
	}
	for _, scenario := range []struct {
		name, tests, summary string
		commandError         error
		// wantError is whether discovery fails, and want the summary it returns otherwise.
		wantError bool
		want      *CollectionSummary
	}{
		{name: "files failed to collect", tests: collectedTest, summary: brokenFileSummary, commandError: failure, want: brokenFile},
		{name: "files failed to collect, and the command continued", tests: collectedTest, summary: brokenFileSummary, want: brokenFile},
		{name: "every file collected", tests: collectedTest, summary: `{"errors": [], "collectedFiles": ["checks/check_case.py"], "staticSkips": []}`,
			want: &CollectionSummary{Errors: []CollectionError{}, CollectedFiles: []string{"checks/check_case.py"}, StaticSkips: []testoptimization.Test{}}},
		{name: "an SDK that writes no summary", tests: collectedTest},
		{name: "a corrupt summary after a discovery that succeeded", tests: collectedTest, summary: `{"errors": [`},
		{name: "failure the summary doesn't explain", tests: collectedTest, summary: `{"errors": [], "collectedFiles": [], "staticSkips": []}`, commandError: failure, wantError: true},
		{name: "failure without a summary", tests: collectedTest, commandError: failure, wantError: true},
		{name: "failure with a corrupt summary", tests: collectedTest, summary: `{"errors": [`, commandError: failure, wantError: true},
		{name: "failure with an invalid tests file", tests: `{invalid`, summary: brokenFileSummary, commandError: failure, wantError: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			var report string
			executor := commandDiscoveryExecutor{collect: func(_ context.Context, _ string, _ []string, env map[string]string) ([]byte, error) {
				report = env["DD_TEST_OPTIMIZATION_DISCOVERY_FILE"]
				require.NoError(t, os.WriteFile(report, []byte(scenario.tests+"\n"), 0644))
				if scenario.summary != "" {
					require.NoError(t, os.WriteFile(report+".collection.json", []byte(scenario.summary), 0644))
				}
				return nil, scenario.commandError
			}}
			discovered, err := DiscoverCommand(t.Context(), executor, "python", []string{"-m", "pytest"}, nil)
			require.NoDirExists(t, filepath.Dir(report), "the summary goes with the report's directory")
			if scenario.wantError {
				require.ErrorIs(t, err, failure)
				require.Nil(t, discovered.Tests)
				require.Nil(t, discovered.Collection)
				return
			}
			require.NoError(t, err)
			require.Equal(t, []testoptimization.Test{{Module: "checks", Suite: "check_case.py", Name: "test_case", SuiteSourceFile: "checks/check_case.py"}}, discovered.Tests)
			require.Equal(t, []string{}, discovered.UnskippableFiles)
			require.Equal(t, scenario.want, discovered.Collection)
		})
	}
}
