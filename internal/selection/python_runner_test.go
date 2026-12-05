package selection

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/DataDog/ddtest/internal/settings"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

// fakePythonRunner is a repository test runner with the interface of scripts/run-tests: test environments by suite,
// each a dataclass with its Python and runs, and run_tests, which runs each run's command with its env in the
// environment's bin directory, as the runner would after preparing it.
const fakePythonRunner = `#!/usr/bin/env scripts/uv-run-script
# /// script
# requires-python = ">=3.8"
# dependencies = []
# ///
import dataclasses
import os
import subprocess


@dataclasses.dataclass(frozen=True)
class TestRun:
    command: str
    env: tuple = ()

    @property
    def environment(self):
        return dict(self.env)


@dataclasses.dataclass(frozen=True)
class TestEnvironment:
    suite: str
    python: str
    runs: tuple

    @property
    def hash(self):
        return "env-" + self.suite


class TestRunner:
    def __init__(self):
        print("loading the test runner")
        with open("listings.txt", "a") as stream:
            stream.write("listed\n")
        with open("api-keys.txt", "a") as stream:
            stream.write(os.environ.get("DD_API_KEY", "unset") + "\n")
        if "DD_APP_KEY" in os.environ:
            raise SystemExit("the runner got DD_APP_KEY")
        python = os.environ["FAKE_RUNNER_PYTHON"]
        run_env = (
            ("PYTEST_ADDOPTS", "-p no:cacheprovider"),
            ("_CI_DD_TAGS", "test.configuration.env_hash:env-unit"),
            ("_DD_CIVISIBILITY_ITR_PREVENT_TEST_SKIPPING", "0"),
        )
        self.environments = {
            "unit": [TestEnvironment("unit", python, (TestRun("pytest {cmdargs} tests/test_actual.py", run_env),))],
            "guarded": [TestEnvironment("guarded", python, (
                TestRun("pytest tests/test_actual.py", (("_DD_CIVISIBILITY_ITR_PREVENT_TEST_SKIPPING", "1"),)),))],
            "multi": [TestEnvironment("multi", python, (TestRun("pytest tests/a"), TestRun("pytest tests/test_actual.py")))],
            "shell": [TestEnvironment("shell", python, (TestRun("pytest tests/a && pytest tests/b"),))],
            "script": [TestEnvironment("script", python, (TestRun("python tests/smoke.py"),))],
            "old": [TestEnvironment("old", "2.7", (TestRun("pytest tests/test_actual.py"),))],
            "service": [TestEnvironment("service", python, (
                TestRun("pytest tests/test_actual.py", (("DD_SERVICE", "runner-service"),)),))],
        }

    def run_tests(self, environments, test_args=None):
        for environment in environments:
            for run in environment.runs:
                env = dict(os.environ)
                env.update(run.environment)
                env["PATH"] = os.path.abspath("env/bin") + os.pathsep + env["PATH"]
                if subprocess.run(["bash", "-c", run.command], env=env).returncode != 0:
                    return False
        return True
`

// fakeEnvironmentPython is the environment's python on PATH: the host's, recording each call.
const fakeEnvironmentPython = "#!/bin/sh\nprintf '%s\\n' \"$1\" >> python-calls.txt\nexec python3 \"$@\"\n"

// fakeEntryPointPython is the interpreter the environment's pytest names, which isn't the python on PATH.
const fakeEntryPointPython = "#!/bin/sh\nprintf '%s\\n' \"$1\" >> entry-point-calls.txt\nexec python3 \"$@\"\n"

// fakeEnvironmentPytest is the environment's pytest entry point, in the form uv writes for a relocatable
// environment. It records what it collects with and reports one test.
const fakeEnvironmentPytest = `#!/bin/sh
'''exec' "$(dirname -- "$(realpath -- "$0")")"/'python-entry' "$0" "$@"
' '''
import os
import sys

with open("addopts.txt", "w") as stream:
    stream.write(os.environ.get("PYTEST_ADDOPTS", "") + "\n")
with open("command-flag.txt", "w") as stream:
    stream.write(os.environ.get("COMMAND_FLAG", "unset") + "\n")
with open("arguments.txt", "w") as stream:
    stream.write("\n".join(sys.argv[1:]) + "\n")
with open("identities.json") as source, open(os.environ["DD_TEST_OPTIMIZATION_DISCOVERY_FILE"], "w") as report:
    report.write(source.read())
`

// hostPythonVersion is the major and minor version of the python3 the fake runner's environment runs.
func hostPythonVersion(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell")
	}
	for _, tool := range []string{"python3", "bash"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("requires %s", tool)
		}
	}
	output, err := exec.Command("python3", "-c", "import platform; print('.'.join(platform.python_version_tuple()[:2]))").Output()
	require.NoError(t, err)
	return strings.TrimSpace(string(output))
}

// installFakePythonRunner makes the repository run its tests through the fake runner, with no runtime tags set.
func installFakePythonRunner(t *testing.T) string {
	t.Helper()
	version := hostPythonVersion(t)
	installCommandCollector(t, "0")
	viper.Reset()
	settings.Init()
	planTestFile(t, "scripts/run-tests", fakePythonRunner)
	planTestFile(t, "scripts/uv-run-script", "#!/bin/sh\nexec python3 \"$@\"\n")
	planTestFile(t, "env/bin/python", fakeEnvironmentPython)
	planTestFile(t, "env/bin/pytest", fakeEnvironmentPytest)
	planTestFile(t, "env/bin/python-entry", fakeEntryPointPython)
	for _, file := range []string{"scripts/run-tests", "scripts/uv-run-script", "env/bin/python", "env/bin/pytest", "env/bin/python-entry"} {
		require.NoError(t, os.Chmod(file, 0755))
	}
	t.Setenv("FAKE_RUNNER_PYTHON", version)
	return version
}

func runnerCommand(id, job, suite string) CallerCommand {
	return CallerCommand{ID: id, Job: job, Argv: []string{"scripts/run-tests", "--venv", "env-" + suite}, Cwd: ".",
		Runner: &RunnerReference{Suite: suite, Environment: "env-" + suite}}
}

func TestCollectCommandsInARunnerEnvironment(t *testing.T) {
	newSkippableBackend(t)
	clearIdentityVariables(t)
	planRepositoryFixture(t)
	planTestSettings(t)
	version := installFakePythonRunner(t)
	t.Setenv("DD_API_KEY", "real-key")
	t.Setenv("DD_APP_KEY", "real-app-key")
	command := runnerCommand("unit", "unit (env-unit)", "unit")
	command.Env = map[string]string{"COMMAND_FLAG": "set-by-job"}
	command.Runner.Args = []string{"-k", "actual test"}
	var output bytes.Buffer
	require.NoError(t, newFixtureSelector(t).CollectCommands(t.Context(), Options{}, []CallerCommand{command}, "inventories", &output))

	inventory := readFixtureInventory(t, filepath.Join("inventories", "unit.json.gz"))
	require.True(t, inventory.Complete, inventory.Errors)
	require.Equal(t, command.Runner, inventory.Identity.Runner, "the identity names the runner environment")
	require.Equal(t, command.Argv, inventory.Identity.Argv, "the identity keeps the job's command")
	require.Len(t, inventory.Tests, 1)
	require.Equal(t, "tests/test_actual.py", inventory.Tests[0].SuiteSourceFile)
	require.Equal(t, "pytest.ini", inventory.Identity.PytestConfig.File)

	require.Equal(t, version, majorMinor(inventory.Inputs.Configurations["runtime.version"]), "the environment's interpreter runtime")
	require.Equal(t, "env-unit", inventory.Inputs.Configurations["test.configuration.env_hash"], "the runner's custom tags")
	require.Equal(t, map[string]string{"_CI_DD_TAGS": "test.configuration.env_hash:env-unit", "_DD_CIVISIBILITY_ITR_PREVENT_TEST_SKIPPING": "0"},
		inventory.Datadog.Variables, "the identity is the one the runner gives the command")
	require.NotEmpty(t, inventory.Inputs.VenvSHA256)

	entryPointCalls := readLines(t, "entry-point-calls.txt")
	require.Contains(t, entryPointCalls, "-c", "the interpreter the entry point names is probed")
	require.True(t, strings.HasSuffix(entryPointCalls[0], "pytest"), "the probes run after the command, which may install dependencies as it starts: %v", entryPointCalls)
	require.Equal(t, []string{"-c", "-c"}, entryPointCalls[1:])
	_, err := os.Stat("python-calls.txt")
	require.True(t, os.IsNotExist(err), "the python on PATH is not the one pytest runs")
	require.Equal(t, []string{"dummy_key"}, readLines(t, "api-keys.txt")[:1], "the runner never gets the Datadog key")
	addopts := readLines(t, "addopts.txt")[0]
	for _, option := range []string{"-p no:cacheprovider", "--ddtrace", "--collect-only"} {
		require.Contains(t, addopts, option, "the worker adds the discovery options to the runner's PYTEST_ADDOPTS")
	}
	require.Equal(t, []string{"-k", "actual test", "tests/test_actual.py"}, readLines(t, "arguments.txt"), "the job's arguments reach the command")
	require.Equal(t, []string{"set-by-job"}, readLines(t, "command-flag.txt"), "collection keeps the command's whole environment")
	discoveryKey := readLines(t, "listings.txt")
	require.Len(t, discoveryKey, 2, "one listing and one collection load the runner")
	entries, err := os.ReadDir(".testoptimization")
	require.NoError(t, err)
	for _, entry := range entries {
		require.False(t, strings.HasPrefix(entry.Name(), "runner-"), "the runner scripts are removed")
	}
}

func TestSelectCommandsInRunnerEnvironments(t *testing.T) {
	newSkippableBackend(t)
	clearIdentityVariables(t)
	planRepositoryFixture(t)
	planTestSettings(t)
	installFakePythonRunner(t)
	multi := runnerCommand("multi", "multi", "multi")
	index := 1
	multi.Runner.Invocation = &index
	commands := []CallerCommand{runnerCommand("unit", "unit", "unit"), multi, runnerCommand("guarded", "guarded", "guarded")}
	var output bytes.Buffer
	require.NoError(t, newFixtureSelector(t).SelectCommands(t.Context(), Options{Output: "selection.json"}, commands, &output))
	var selection catalogSelection
	require.NoError(t, json.Unmarshal(output.Bytes(), &selection))
	require.Equal(t, "skip", selection.Jobs[0].Decision, selection.Commands[0].Reason)
	require.Equal(t, "skip", selection.Jobs[1].Decision, selection.Commands[1].Reason)
	require.Equal(t, "run", selection.Jobs[2].Decision, "the runner's skipping control keeps the command running")
	require.Len(t, readLines(t, "listings.txt"), 4, "the commands share one listing")
}

func TestRunnerCommandsThatCannotBeCollected(t *testing.T) {
	for name, test := range map[string]struct {
		command CallerCommand
		reason  string
	}{
		"several commands": {runnerCommand("multi", "multi", "multi"), "runs 2 commands; name one with runner.invocation"},
		"a shell program":  {runnerCommand("shell", "shell", "shell"), "is a shell program"},
		"no framework":     {runnerCommand("script", "script", "script"), "requires a pytest invocation"},
		"an unknown suite": {runnerCommand("missing", "missing", "missing"), `no suite "missing"`},
		"another Python":   {runnerCommand("old", "old", "old"), "declares runtime 2.7, but its command collects with CPython"},
		"an unknown index": {func() CallerCommand {
			c := runnerCommand("unit", "unit", "unit")
			i := 3
			c.Runner.Invocation = &i
			return c
		}(), "no invocation 3"},
		"another directory": {func() CallerCommand { c := runnerCommand("unit", "unit", "unit"); c.Cwd = "sub"; return c }(), "repository root"},
	} {
		t.Run(name, func(t *testing.T) {
			newSkippableBackend(t)
			planRepositoryFixture(t)
			planTestSettings(t)
			installFakePythonRunner(t)
			require.NoError(t, os.MkdirAll("sub", 0755))
			var output bytes.Buffer
			require.NoError(t, newFixtureSelector(t).CollectCommands(t.Context(), Options{}, []CallerCommand{test.command}, "inventories", &output))
			inventory := readFixtureInventory(t, filepath.Join("inventories", test.command.ID+".json.gz"))
			require.False(t, inventory.Complete)
			require.Contains(t, strings.Join(inventory.Errors, "; "), test.reason)
		})
	}
}

func TestRunnerChecksTheMeasuredRuntimeBeforeRuntimeTags(t *testing.T) {
	newSkippableBackend(t)
	planRepositoryFixture(t)
	planTestSettings(t)
	installFakePythonRunner(t)
	// Runtime tags that name the declared Python don't hide that the environment collects with another one.
	viper.Set("runtime_tags", strings.Replace(planRuntimeTags, "3.12.9", "2.7.18", 1))
	settings.Init()
	var output bytes.Buffer
	require.NoError(t, newFixtureSelector(t).CollectCommands(t.Context(), Options{}, []CallerCommand{runnerCommand("old", "old", "old")}, "inventories", &output))
	inventory := readFixtureInventory(t, filepath.Join("inventories", "old.json.gz"))
	require.Contains(t, strings.Join(inventory.Errors, "; "), "declares runtime 2.7, but its command collects with CPython 3.")
}

func TestRunnerRuntimeTagsMustNameTheMeasuredRuntime(t *testing.T) {
	newSkippableBackend(t)
	planRepositoryFixture(t)
	planTestSettings(t)
	version := installFakePythonRunner(t)
	viper.Set("runtime_tags", strings.Replace(planRuntimeTags, "3.12.9", "2.7.18", 1))
	settings.Init()
	var output bytes.Buffer
	require.NoError(t, newFixtureSelector(t).CollectCommands(t.Context(), Options{}, []CallerCommand{runnerCommand("unit", "unit", "unit")}, "inventories", &output))
	inventory := readFixtureInventory(t, filepath.Join("inventories", "unit.json.gz"))
	require.Contains(t, strings.Join(inventory.Errors, "; "), "--runtime-tags declare Python 2.7.18, but the command collects with Python "+version)
}

func TestRunnerListingRequiresTheRunnerInterface(t *testing.T) {
	newSkippableBackend(t)
	planRepositoryFixture(t)
	planTestSettings(t)
	installFakePythonRunner(t)
	// A runner that only mentions a listing option is not one ddtest can list.
	planTestFile(t, "scripts/run-tests", "import argparse\nparser = argparse.ArgumentParser()\nparser.add_argument('--list')\nparser.add_argument('--all-suites')\n")
	_, err := newPythonRunner().resolve(t.Context(), RunnerReference{Suite: "unit", Environment: "env-unit"})
	require.ErrorContains(t, err, "unsupported runner interface: scripts/run-tests defines no TestRunner class")

	require.NoError(t, os.Remove("scripts/uv-run-script"))
	_, err = newPythonRunner().resolve(t.Context(), RunnerReference{Suite: "unit", Environment: "env-unit"})
	require.ErrorContains(t, err, "scripts/uv-run-script, which is missing")
}

func TestRunnerListingIsBounded(t *testing.T) {
	newSkippableBackend(t)
	planRepositoryFixture(t)
	planTestSettings(t)
	installFakePythonRunner(t)
	limit, delay := pythonRunnerListingLimit, pythonRunnerListingWaitDelay
	t.Cleanup(func() { pythonRunnerListingLimit, pythonRunnerListingWaitDelay = limit, delay })

	pythonRunnerListingLimit = 64
	planTestFile(t, "scripts/uv-run-script", "#!/bin/sh\nhead -c 100000 /dev/zero | tr '\\0' x\n")
	_, err := newPythonRunner().resolve(t.Context(), RunnerReference{Suite: "unit", Environment: "env-unit"})
	require.ErrorContains(t, err, "runner listing exceeds 64 bytes")

	pythonRunnerListingWaitDelay = 100 * time.Millisecond
	planTestFile(t, "scripts/uv-run-script", "#!/bin/sh\nsleep 30 &\necho $! > child.pid\necho '{\"suites\":[]}'\n")
	started := time.Now()
	_, err = newPythonRunner().resolve(t.Context(), RunnerReference{Suite: "unit", Environment: "env-unit"})
	require.Error(t, err, "a descendant holding the output open fails the listing")
	require.Less(t, time.Since(started), 10*time.Second, "the listing does not wait for the descendant")
	pid := readLines(t, "child.pid")[0]
	// Where nothing reaps orphans, as in some containers, the killed descendant stays a zombie.
	require.Eventually(t, func() bool {
		status, err := exec.Command("ps", "-o", "stat=", "-p", pid).Output()
		return err != nil || strings.HasPrefix(strings.TrimSpace(string(status)), "Z")
	}, 5*time.Second, 50*time.Millisecond, "the descendant doesn't outlive the listing")
}

func TestCappedOutputHasNoReadFrom(t *testing.T) {
	output := &cappedOutput{limit: 4}
	_, isReaderFrom := any(output).(io.ReaderFrom)
	require.False(t, isReaderFrom, "io.Copy must write through the cap")
	n, err := io.Copy(output, strings.NewReader("123456789"))
	require.NoError(t, err)
	require.EqualValues(t, 9, n)
	require.Equal(t, "1234", output.String())
	require.True(t, output.truncated)
}

func TestInlineScriptMetadata(t *testing.T) {
	require.Equal(t, "# /// script\n# dependencies = [\n#     \"packaging\",\n# ]\n# ///\n",
		inlineScriptMetadata([]byte("#!/usr/bin/env scripts/uv-run-script\n# -*- mode: python -*-\n# /// script\n# dependencies = [\n#     \"packaging\",\n# ]\n# ///\n\"\"\"Doc.\"\"\"\n")))
	require.Empty(t, inlineScriptMetadata([]byte("import os\n")))
	require.Empty(t, inlineScriptMetadata([]byte("# /// script\nimport os\n")), "an unterminated block is no metadata")
}

func TestCommandWords(t *testing.T) {
	for command, want := range map[string][]string{
		"pytest -v --ignore-glob='*civisibility*' tests/integration/": {"pytest", "-v", "--ignore-glob=*civisibility*", "tests/integration/"},
		"pytest -m 'not (slow or integration)' tests":                 {"pytest", "-m", "not (slow or integration)", "tests"},
		`pytest -k "a and not b" tests\ dir`:                          {"pytest", "-k", "a and not b", "tests dir"},
	} {
		words, ok := commandWords(command)
		require.True(t, ok, command)
		require.Equal(t, want, words)
	}
	for _, command := range []string{"pytest a && pytest b", "pytest a; pytest b", "pytest $TESTS", `pytest "$TESTS"`, "pytest tests/*.py",
		"pytest > out", "pytest `ls`", "", "pytest 'unterminated"} {
		_, ok := commandWords(command)
		require.False(t, ok, command)
	}
}

func TestReadCommandsChecksTheRunner(t *testing.T) {
	t.Chdir(t.TempDir())
	commands, err := ReadCommands(writeCommandsFile(t, "commands.json", map[string]any{"schema_version": 1, "commands": []any{
		map[string]any{"id": "unit", "job": "unit", "argv": []string{"scripts/run-tests", "--venv", "abc"},
			"runner": map[string]any{"suite": "tracer", "environment": "abc", "invocation": 1, "args": []string{"-k", "x"}}},
	}}))
	require.NoError(t, err)
	index := 1
	require.Equal(t, &RunnerReference{Suite: "tracer", Environment: "abc", Invocation: &index, Args: []string{"-k", "x"}}, commands[0].Runner)
	for name, runner := range map[string]map[string]any{
		"no suite":              {"environment": "abc"},
		"no environment":        {"suite": "tracer"},
		"a negative invocation": {"suite": "tracer", "environment": "abc", "invocation": -1},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ReadCommands(writeCommandsFile(t, "commands.json", map[string]any{"schema_version": 1, "commands": []any{
				map[string]any{"id": "unit", "job": "unit", "argv": []string{"scripts/run-tests"}, "runner": runner},
			}}))
			require.ErrorContains(t, err, "runner")
		})
	}
}

func readLines(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return strings.Split(strings.TrimRight(string(data), "\n"), "\n")
}

func TestRunnerCommandsUseTheServiceTheRunnerSets(t *testing.T) {
	newSkippableBackend(t)
	clearIdentityVariables(t)
	planRepositoryFixture(t)
	planTestSettings(t)
	installFakePythonRunner(t)
	var output bytes.Buffer
	require.NoError(t, newFixtureSelector(t).SelectCommands(t.Context(), Options{Output: "selection.json"}, []CallerCommand{runnerCommand("service", "service", "service")}, &output))
	var selection catalogSelection
	require.NoError(t, json.Unmarshal(output.Bytes(), &selection))
	require.Equal(t, "runner-service", selection.Commands[0].Service)
	require.Equal(t, "skip", selection.Jobs[0].Decision, selection.Commands[0].Reason)
}

func TestRunnerInventoriesDecideOnlyForTheirCommit(t *testing.T) {
	newSkippableBackend(t)
	planRepositoryFixture(t)
	planTestSettings(t)
	installFakePythonRunner(t)
	var output bytes.Buffer
	require.NoError(t, newFixtureSelector(t).CollectCommands(t.Context(), Options{}, []CallerCommand{runnerCommand("unit", "unit", "unit")}, "inventories", &output))
	path, err := filepath.Abs(filepath.Join("inventories", "unit.json.gz"))
	require.NoError(t, err)
	earlier := readFixtureInventory(t, path).Identity.Commit
	leaveCheckout(t)

	t.Setenv("DD_GIT_COMMIT_SHA", earlier)
	require.Equal(t, "skip", selectWithChangedFiles(t, nil, path).Jobs[0].Decision, "the inventory decides for its own commit")
	t.Setenv("DD_GIT_COMMIT_SHA", strings.Repeat("3", 40))
	selection := selectWithChangedFiles(t, []string{}, path)
	require.Equal(t, "run", selection.Jobs[0].Decision, "even with no changes listed")
	require.Contains(t, selection.Commands[0].Reason, "a repository runner's definitions can change what its command collects")
}
