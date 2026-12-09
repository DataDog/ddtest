package selection

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DataDog/ddtest/internal/settings"
	"github.com/DataDog/ddtest/internal/telemetry"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

const fixtureArgv = "./collector/python -m pytest tests/test_actual.py"

func fixtureCommand(id, job string, env map[string]string) CallerCommand {
	return CallerCommand{ID: id, Job: job, Argv: strings.Fields(fixtureArgv), Cwd: ".", Env: env}
}

func writeCommandsFile(t *testing.T, path string, contents any) string {
	t.Helper()
	data, err := json.Marshal(contents)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0644))
	return path
}

func TestReadCommands(t *testing.T) {
	t.Chdir(t.TempDir())
	commands, err := ReadCommands(writeCommandsFile(t, "commands.json", map[string]any{"schema_version": 1, "commands": []any{
		map[string]any{"id": "unit-1", "job": "test (3.12)", "env_hash": "py312", "argv": []string{"pytest", "tests"}, "env": map[string]string{"DD_ENV": "ci"}},
	}}))
	require.NoError(t, err)
	require.Equal(t, []CallerCommand{{ID: "unit-1", Job: "test (3.12)", EnvHash: "py312", Argv: []string{"pytest", "tests"}, Cwd: ".", Env: map[string]string{"DD_ENV": "ci"}}}, commands)

	command := func(changes map[string]any) map[string]any {
		value := map[string]any{"id": "unit", "job": "test", "argv": []string{"pytest"}}
		for key, change := range changes {
			value[key] = change
		}
		return value
	}
	for name, file := range map[string]map[string]any{
		"another schema version":     {"schema_version": 2, "commands": []any{command(nil)}},
		"no commands":                {"schema_version": 1, "commands": []any{}},
		"an id that is no file name": {"schema_version": 1, "commands": []any{command(map[string]any{"id": "../unit"})}},
		"the same id twice":          {"schema_version": 1, "commands": []any{command(nil), command(nil)}},
		"ids that differ in case":    {"schema_version": 1, "commands": []any{command(nil), command(map[string]any{"id": "Unit"})}},
		"the API key in lowercase":   {"schema_version": 1, "commands": []any{command(map[string]any{"env": map[string]string{"dd_api_key": "key"}})}},
		"a git value in mixed case":  {"schema_version": 1, "commands": []any{command(map[string]any{"env": map[string]string{"Dd_Git_Branch": "main"}})}},
		"no job":                     {"schema_version": 1, "commands": []any{command(map[string]any{"job": " "})}},
		"no argv":                    {"schema_version": 1, "commands": []any{command(map[string]any{"argv": []string{}})}},
		"a cwd outside":              {"schema_version": 1, "commands": []any{command(map[string]any{"cwd": "../other"})}},
		"a bad variable name":        {"schema_version": 1, "commands": []any{command(map[string]any{"env": map[string]string{"A-B": "1"}})}},
		"the API key":                {"schema_version": 1, "commands": []any{command(map[string]any{"env": map[string]string{"DD_API_KEY": "key"}})}},
		"a git value":                {"schema_version": 1, "commands": []any{command(map[string]any{"env": map[string]string{"DD_GIT_COMMIT_SHA": "abc"}})}},
		"an interpreter with spaces": {"schema_version": 1, "commands": []any{command(map[string]any{"interpreter": " env/bin/python"})}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ReadCommands(writeCommandsFile(t, "commands.json", file))
			require.Error(t, err)
		})
	}
	_, err = ReadCommands("missing.json")
	require.ErrorContains(t, err, "read commands")
}

// recordCommandEnvironment makes the collector fixture record COMMAND_FLAG in every process collection runs: the
// runtime probe, the packages probe and discovery.
func recordCommandEnvironment(t *testing.T) {
	t.Helper()
	collector, err := os.ReadFile("collector/python")
	require.NoError(t, err)
	recorded := strings.Replace(string(collector), "#!/bin/sh\n", "#!/bin/sh\nprintf '%s %s\\n' \"$1\" \"${COMMAND_FLAG-unset}\" >> environment.txt\n"+
		"[ \"$1\" = -c ] || printf '%s\\n' \"$PYTEST_ADDOPTS\" >> addopts.txt\n", 1)
	require.NoError(t, os.WriteFile("collector/python", []byte(recorded), 0755))
}

func TestCollectCommandsAppliesEachCommandsEnvironment(t *testing.T) {
	newSkippableBackend(t)
	clearIdentityVariables(t)
	planRepositoryFixture(t)
	planTestSettings(t)
	installCommandCollector(t, "0")
	recordCommandEnvironment(t)
	// ddtest's own PYTEST_ADDOPTS is read when the framework is detected, before any command's env applies.
	t.Setenv("PYTEST_ADDOPTS", "-m unit")
	commands := []CallerCommand{
		fixtureCommand("unit", "test (3.12)", map[string]string{"COMMAND_FLAG": "set-by-job", "DD_ENV": "staging", "PYTEST_ADDOPTS": "-m integration"}),
		fixtureCommand("integration", "integration", nil),
	}
	commands[0].EnvHash = "py312"
	var output bytes.Buffer
	require.NoError(t, newFixtureSelector(t).CollectCommands(t.Context(), Options{}, commands, "inventories", &output))

	var collected []CollectedCommand
	require.NoError(t, json.Unmarshal(output.Bytes(), &collected))
	require.Len(t, collected, 2)
	require.Equal(t, "unit", collected[0].ID)
	require.Equal(t, filepath.Join("inventories", "unit.json.gz"), collected[0].File)

	unit := readFixtureInventory(t, collected[0].File)
	require.Equal(t, unit.Keys, collected[0].Keys)
	require.Equal(t, "unit", unit.CommandID)
	require.Equal(t, InventoryIdentity{Repo: unit.Identity.Repo, Commit: unit.Identity.Commit, Job: "test (3.12)", EnvHash: "py312",
		Argv: strings.Fields(fixtureArgv), Cwd: ".", PytestConfig: unit.Identity.PytestConfig}, unit.Identity)
	require.True(t, unit.Complete, unit.Errors)
	require.Equal(t, "staging", unit.Datadog.Env)
	require.Equal(t, map[string]string{"DD_ENV": "staging"}, unit.Datadog.Variables)
	require.Equal(t, "sha256:"+sha256Hex([]byte("set-by-job")), unit.Inputs.Env["COMMAND_FLAG"])

	integration := readFixtureInventory(t, collected[1].File)
	require.Equal(t, "none", integration.Datadog.Env, "a command without env gets ddtest's own")
	require.NotContains(t, integration.Inputs.Env, "COMMAND_FLAG")
	require.NotEqual(t, unit.Keys.Environment, integration.Keys.Environment)

	seen, err := os.ReadFile("environment.txt")
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(seen)), "\n")
	require.Contains(t, lines, "-c set-by-job", "the probes run with the command's env")
	require.Contains(t, lines, "-m set-by-job", "discovery runs with the command's env")
	require.Contains(t, lines, "-m unset")
	addopts, err := os.ReadFile("addopts.txt")
	require.NoError(t, err)
	discovered := strings.Split(strings.TrimSpace(string(addopts)), "\n")
	require.Len(t, discovered, 2)
	require.True(t, strings.HasPrefix(discovered[0], "-m integration "), "discovery runs with the command's PYTEST_ADDOPTS: %q", discovered[0])
	require.True(t, strings.HasPrefix(discovered[1], "-m unit "), "a command without its own keeps ddtest's: %q", discovered[1])
	require.Contains(t, discovered[0], "--ddtrace")
	require.Contains(t, discovered[0], "--collect-only")
	_, exists := os.LookupEnv("COMMAND_FLAG")
	require.False(t, exists, "the process environment is restored")
	_, exists = os.LookupEnv("DD_ENV")
	require.False(t, exists)
}

func TestCollectCommandsChecksTheCommandsRuntimeTags(t *testing.T) {
	newSkippableBackend(t)
	planRepositoryFixture(t)
	planTestSettings(t)
	installCommandCollector(t, "0")
	// No --runtime-tags: an explicit setting would outrank the command's env, as the flag does.
	viper.Reset()
	settings.Init()
	declared := strings.Replace(planRuntimeTags, "3.12.9", "3.13.0", 1)
	commands := []CallerCommand{fixtureCommand("unit", "unit", map[string]string{"DD_TEST_OPTIMIZATION_RUNNER_RUNTIME_TAGS": declared})}
	var output bytes.Buffer
	require.NoError(t, newFixtureSelector(t).CollectCommands(t.Context(), Options{}, commands, "inventories", &output))
	inventory := readFixtureInventory(t, filepath.Join("inventories", "unit.json.gz"))
	require.False(t, inventory.Complete)
	require.Contains(t, strings.Join(inventory.Errors, "; "), "3.13.0", "the declared runtime is checked against the interpreter that collects")
	require.Empty(t, settings.GetRuntimeTags(), "settings are read again after the command")
}

func TestCollectCommandsWritesNothingWhenOneFails(t *testing.T) {
	newSkippableBackend(t)
	planRepositoryFixture(t)
	planTestSettings(t)
	installCommandCollector(t, "2")
	viper.Set("strict_discovery", true)
	settings.Init()
	err := newFixtureSelector(t).CollectCommands(t.Context(), Options{}, []CallerCommand{fixtureCommand("unit", "unit", nil)}, "inventories", &bytes.Buffer{})
	require.ErrorContains(t, err, `command "unit"`)
	_, statErr := os.Stat("inventories")
	require.True(t, os.IsNotExist(statErr), "no inventory is written")
}

func TestSelectCommands(t *testing.T) {
	backend := newSkippableBackend(t)
	clearIdentityVariables(t)
	planRepositoryFixture(t)
	planTestSettings(t)
	installCommandCollector(t, "0")
	require.NoError(t, os.Mkdir("sub", 0755))
	outside := fixtureCommand("outside", "mixed", nil)
	outside.Cwd = "sub"
	commands := []CallerCommand{
		fixtureCommand("unit-a", "unit", map[string]string{"DD_ENV": "staging"}),
		fixtureCommand("unit-b", "unit", nil),
		fixtureCommand("mixed-a", "mixed", nil),
		outside,
	}
	var output bytes.Buffer
	require.NoError(t, newFixtureSelector(t).SelectCommands(t.Context(), Options{Output: "selection.json"}, commands, &output))
	var selection catalogSelection
	require.NoError(t, json.Unmarshal(output.Bytes(), &selection))
	require.Len(t, selection.Jobs, 2)
	require.Equal(t, "unit", selection.Jobs[0].Name)
	require.Equal(t, []string{"unit-a", "unit-b"}, selection.Jobs[0].Commands, "the caller's ids name the commands")
	require.Equal(t, "skip", selection.Jobs[0].Decision)
	require.Equal(t, "mixed", selection.Jobs[1].Name)
	require.Equal(t, "run", selection.Jobs[1].Decision, "a job skips only when all its commands can")
	require.Contains(t, selection.Commands[3].Reason, "repository root")

	environments := []string{}
	for _, request := range backend.skippable {
		environments = append(environments, request["data"].(map[string]any)["attributes"].(map[string]any)["env"].(string))
	}
	require.ElementsMatch(t, []string{"staging", "none", "none"}, environments, "each command is asked about with its own identity")
}

func TestSelectCommandsAllowsIdenticalCommandsWithDifferentIDs(t *testing.T) {
	newSkippableBackend(t)
	planRepositoryFixture(t)
	planTestSettings(t)
	installCommandCollector(t, "0")
	commands := []CallerCommand{fixtureCommand("first", "unit", nil), fixtureCommand("second", "unit", nil)}
	var output bytes.Buffer
	require.NoError(t, newFixtureSelector(t).SelectCommands(t.Context(), Options{Output: "selection.json"}, commands, &output))
	var selection catalogSelection
	require.NoError(t, json.Unmarshal(output.Bytes(), &selection))
	require.Equal(t, []string{"first", "second"}, selection.Jobs[0].Commands)

	var collected bytes.Buffer
	require.NoError(t, newFixtureSelector(t).CollectCommands(t.Context(), Options{}, commands, "inventories", &collected))
	first, err := filepath.Abs(filepath.Join("inventories", "first.json.gz"))
	require.NoError(t, err)
	second, err := filepath.Abs(filepath.Join("inventories", "second.json.gz"))
	require.NoError(t, err)
	leaveCheckout(t)
	_, err = selectFromInventories(t, first, second)
	require.NoError(t, err, "select --inventory takes both")
	_, err = selectFromInventories(t, first, first)
	require.ErrorContains(t, err, "the same command", "the same inventory twice is still an error")
}

func TestSelectFromCollectedCommandsKeepsTheirIDs(t *testing.T) {
	newSkippableBackend(t)
	planRepositoryFixture(t)
	planTestSettings(t)
	installCommandCollector(t, "0")
	commands := []CallerCommand{fixtureCommand("unit-a", "unit", nil), fixtureCommand("unit-b", "unit", map[string]string{"COMMAND_FLAG": "b"})}
	var collected bytes.Buffer
	require.NoError(t, newFixtureSelector(t).CollectCommands(t.Context(), Options{}, commands, "inventories", &collected))
	paths := []string{filepath.Join("inventories", "unit-a.json.gz"), filepath.Join("inventories", "unit-b.json.gz")}
	for i, path := range paths {
		absolute, err := filepath.Abs(path)
		require.NoError(t, err)
		paths[i] = absolute
	}
	leaveCheckout(t)
	var output bytes.Buffer
	require.NoError(t, SelectInventories(t.Context(), InventoryOptions{Inventories: paths, Output: "selection.json"}, &output, telemetry.NoopClient()))
	var selection catalogSelection
	require.NoError(t, json.Unmarshal(output.Bytes(), &selection))
	require.Equal(t, []string{"unit-a", "unit-b"}, selection.Jobs[0].Commands)
}

// installTestRunner makes scripts/run-tests a repository test runner: it prepares an environment, whose python
// exists only once it ran, and runs pytest inside it, as dd-trace-py's runner does.
func installTestRunner(t *testing.T) {
	t.Helper()
	installCommandCollector(t, "0")
	planTestFile(t, "scripts/run-tests", "#!/bin/sh\nmkdir -p env/bin && cp collector/python env/bin/python\nexec env/bin/python -m pytest tests/test_actual.py\n")
	require.NoError(t, os.Chmod("scripts/run-tests", 0755))
}

func runnerCommand(id, job string) CallerCommand {
	return CallerCommand{ID: id, Job: job, Argv: []string{"scripts/run-tests", "--venv", "abc123"}, Cwd: ".", Interpreter: "env/bin/python"}
}

func TestCollectCommandsRunsATestRunnerAndProbesItsInterpreter(t *testing.T) {
	newSkippableBackend(t)
	planRepositoryFixture(t)
	planTestSettings(t)
	installTestRunner(t)
	var output bytes.Buffer
	require.NoError(t, newFixtureSelector(t).CollectCommands(t.Context(), Options{}, []CallerCommand{runnerCommand("unit", "unit")}, "inventories", &output))

	inventory := readFixtureInventory(t, filepath.Join("inventories", "unit.json.gz"))
	require.True(t, inventory.Complete, inventory.Errors)
	require.Equal(t, []string{"scripts/run-tests", "--venv", "abc123"}, inventory.Identity.Argv, "the command runs unchanged")
	require.Equal(t, "env/bin/python", inventory.Identity.Interpreter)
	require.Equal(t, "pytest.ini", inventory.Identity.PytestConfig.File, "pytest reads the repository's configuration")
	require.Len(t, inventory.Tests, 1)
	require.Equal(t, "3.12.9", inventory.Inputs.Configurations["runtime.version"], "the named interpreter's runtime")
	require.Equal(t, "4.16.1", inventory.Inputs.Plugins["ddtrace"], "the named interpreter's packages, listed once the runner created it")
	require.Contains(t, readLines(t, "arguments.txt"), "tests/test_actual.py", "pytest ran inside the runner")
}

func TestCollectCommandsRequiresAnInterpreterForACommandThatRunsNoFramework(t *testing.T) {
	newSkippableBackend(t)
	planRepositoryFixture(t)
	planTestSettings(t)
	installTestRunner(t)
	command := runnerCommand("unit", "unit")
	command.Interpreter = ""
	var output bytes.Buffer
	require.NoError(t, newFixtureSelector(t).CollectCommands(t.Context(), Options{}, []CallerCommand{command}, "inventories", &output))
	inventory := readFixtureInventory(t, filepath.Join("inventories", "unit.json.gz"))
	require.False(t, inventory.Complete)
	require.Contains(t, strings.Join(inventory.Errors, "; "), "command planning requires a pytest invocation")
	_, err := os.Stat("env/bin/python")
	require.True(t, os.IsNotExist(err), "a command collection can't use doesn't run")
}

func TestATestRunnersInventoryDecidesOnlyForItsCommit(t *testing.T) {
	newSkippableBackend(t)
	planRepositoryFixture(t)
	planTestSettings(t)
	installTestRunner(t)
	var output bytes.Buffer
	require.NoError(t, newFixtureSelector(t).CollectCommands(t.Context(), Options{}, []CallerCommand{runnerCommand("unit", "unit")}, "inventories", &output))
	path, err := filepath.Abs(filepath.Join("inventories", "unit.json.gz"))
	require.NoError(t, err)
	earlier := readFixtureInventory(t, path).Identity.Commit
	leaveCheckout(t)

	t.Setenv("DD_GIT_COMMIT_SHA", earlier)
	require.Equal(t, "skip", selectWithChangedFiles(t, nil, path).Jobs[0].Decision, "the inventory decides for its own commit")
	t.Setenv("DD_GIT_COMMIT_SHA", strings.Repeat("3", 40))
	selection := selectWithChangedFiles(t, []string{}, path)
	require.Equal(t, "run", selection.Jobs[0].Decision, "even when nothing is listed as changed")
	require.Contains(t, selection.Commands[0].Reason, "a command that names its interpreter can read files that change what it collects")
	require.Empty(t, selection.Commands[0].Inventory, "a test runner's inventory is never reused, so it isn't stale")
}

func readLines(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return strings.Split(strings.TrimRight(string(data), "\n"), "\n")
}
