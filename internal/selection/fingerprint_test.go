package selection

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/DataDog/ddtest/internal/settings"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

func fingerprintKeys(t *testing.T, options Options) InventoryKeys {
	t.Helper()
	var output bytes.Buffer
	require.NoError(t, newFixtureSelector(t).Fingerprint(t.Context(), options, &output))
	var keys InventoryKeys
	require.NoError(t, json.Unmarshal(output.Bytes(), &keys))
	return keys
}

func TestFingerprintPrintsTheKeysCollectPrints(t *testing.T) {
	backend := newSkippableBackend(t)
	planRepositoryFixture(t)
	planTestSettings(t)
	installCommandCollector(t, "0")
	planTestFile(t, "uv.lock", "version = 1\n")
	options := Options{Job: "unit", EnvHash: "py312", Image: "sha256:image"}

	fingerprinted := fingerprintKeys(t, options)
	require.Empty(t, backend.paths, "fingerprint sends nothing to Datadog")
	_, err := os.Stat("inventory.json.gz")
	require.True(t, os.IsNotExist(err))

	var collected bytes.Buffer
	options.Output = "inventory.json.gz"
	require.NoError(t, newFixtureSelector(t).Collect(t.Context(), options, &collected))
	var keys InventoryKeys
	require.NoError(t, json.Unmarshal(collected.Bytes(), &keys))
	require.NotEmpty(t, keys.Environment)
	require.Equal(t, keys, fingerprinted)
	require.True(t, readFixtureInventory(t, "inventory.json.gz").Complete)
}

func TestFingerprintCommandsPrintsTheKeysCollectCommandsPrints(t *testing.T) {
	backend := newSkippableBackend(t)
	clearIdentityVariables(t)
	planRepositoryFixture(t)
	planTestSettings(t)
	installCommandCollector(t, "0")
	commands := []CallerCommand{
		fixtureCommand("unit", "test (3.12)", map[string]string{"COMMAND_FLAG": "set-by-job", "DD_ENV": "staging"}),
		fixtureCommand("integration", "integration", nil),
	}
	commands[0].EnvHash = "py312"

	var output bytes.Buffer
	require.NoError(t, newFixtureSelector(t).FingerprintCommands(t.Context(), Options{}, commands, &output))
	require.Empty(t, backend.paths, "fingerprint sends nothing to Datadog")
	_, err := os.Stat("inventories")
	require.True(t, os.IsNotExist(err), "fingerprint writes no inventory")
	var fingerprinted []map[string]any
	require.NoError(t, json.Unmarshal(output.Bytes(), &fingerprinted))

	output.Reset()
	require.NoError(t, newFixtureSelector(t).CollectCommands(t.Context(), Options{}, commands, "inventories", &output))
	var collected []map[string]any
	require.NoError(t, json.Unmarshal(output.Bytes(), &collected))
	require.Len(t, fingerprinted, 2)
	for i := range collected {
		delete(collected[i], "file")
	}
	require.Equal(t, collected, fingerprinted, "the same entries as collect, without the file")
	require.NotEqual(t, fingerprinted[0]["keys"], fingerprinted[1]["keys"], "each command's env applies")
	_, exists := os.LookupEnv("COMMAND_FLAG")
	require.False(t, exists, "the process environment is restored")
}

func TestFingerprintNeverRunsTheCommand(t *testing.T) {
	newSkippableBackend(t)
	planRepositoryFixture(t)
	planTestSettings(t)
	installCommandCollector(t, "0")
	collector, err := os.ReadFile("collector/python")
	require.NoError(t, err)
	recorded := strings.Replace(string(collector), "#!/bin/sh\n",
		"#!/bin/sh\ncase \"$2\" in *distributions*) echo packages >> calls.txt;; *) if [ \"$1\" = -c ]; then echo runtime >> calls.txt; else echo discovery >> calls.txt; fi;; esac\n", 1)
	require.NoError(t, os.WriteFile("collector/python", []byte(recorded), 0755))

	fingerprintKeys(t, Options{})
	require.Equal(t, []string{"packages", "runtime"}, readLines(t, "calls.txt"), "only the probes run")
	_, err = os.Stat("arguments.txt")
	require.True(t, os.IsNotExist(err), "the command never ran")

	require.NoError(t, os.Remove("calls.txt"))
	require.NoError(t, newFixtureSelector(t).FingerprintCommands(t.Context(), Options{}, []CallerCommand{fixtureCommand("unit", "unit", nil)}, io.Discard))
	require.Equal(t, []string{"packages", "runtime"}, readLines(t, "calls.txt"), "only the probes run for a commands file")
}

func TestFingerprintEnvironmentKeyFollowsTheLockFileNotTheTests(t *testing.T) {
	newSkippableBackend(t)
	planRepositoryFixture(t)
	planTestSettings(t)
	installCommandCollector(t, "0")
	planTestFile(t, "uv.lock", "version = 1\n")
	base := fingerprintKeys(t, Options{})

	planTestFile(t, "tests/test_new.py", "def test_new(): pass\n")
	require.Equal(t, base, fingerprintKeys(t, Options{}), "a new test file doesn't change the keys")

	planTestFile(t, "uv.lock", "version = 2\n")
	changed := fingerprintKeys(t, Options{})
	require.NotEqual(t, base.Environment, changed.Environment, "a changed lock file changes the environment key")
	require.NotEqual(t, base.Exact, changed.Exact)
}

func TestFingerprintProbesNeverSeeTheAPIKey(t *testing.T) {
	newSkippableBackend(t)
	t.Setenv("DD_API_KEY", "secret-key")
	planRepositoryFixture(t)
	planTestSettings(t)
	installCommandCollector(t, "0")
	collector, err := os.ReadFile("collector/python")
	require.NoError(t, err)
	recorded := strings.Replace(string(collector), "#!/bin/sh\n", "#!/bin/sh\nprintf '%s\\n' \"${DD_API_KEY-unset}\" >> keys.txt\n", 1)
	require.NoError(t, os.WriteFile("collector/python", []byte(recorded), 0755))

	fingerprintKeys(t, Options{})
	require.NoError(t, newFixtureSelector(t).FingerprintCommands(t.Context(), Options{}, []CallerCommand{fixtureCommand("unit", "unit", nil)}, io.Discard))
	require.Equal(t, []string{"unset", "unset", "unset", "unset"}, readLines(t, "keys.txt"), "both probes of both modes")
	require.Equal(t, "secret-key", os.Getenv("DD_API_KEY"), "the key is put back")
}

func TestFingerprintFailsWhenAProbeFails(t *testing.T) {
	newSkippableBackend(t)
	planRepositoryFixture(t)
	planTestSettings(t)
	installCommandCollector(t, "0")
	collector, err := os.ReadFile("collector/python")
	require.NoError(t, err)
	failing := strings.Replace(string(collector), "#!/bin/sh\n", "#!/bin/sh\ncase \"$2\" in *distributions*) echo broken environment >&2; exit 1;; esac\n", 1)
	require.NoError(t, os.WriteFile("collector/python", []byte(failing), 0755))

	var output bytes.Buffer
	err = newFixtureSelector(t).Fingerprint(t.Context(), Options{}, &output)
	require.ErrorContains(t, err, "installed packages unavailable")
	require.Empty(t, output.Bytes(), "no keys for an environment the probes couldn't read")
	err = newFixtureSelector(t).FingerprintCommands(t.Context(), Options{}, []CallerCommand{fixtureCommand("unit", "unit", nil)}, &output)
	require.ErrorContains(t, err, `command "unit": installed packages unavailable`)
	require.Empty(t, output.Bytes())

	viper.Set("runtime_tags", `{"runtime.name":"CPython"}`)
	settings.Init()
	require.NoError(t, os.WriteFile("collector/python", collector, 0755))
	require.ErrorContains(t, newFixtureSelector(t).Fingerprint(t.Context(), Options{}, io.Discard), "runtime configuration unavailable")
}

// installUV puts a uv in front of the collector fixture: uv run runs the collector's Python, and uv sync --check
// passes once the file synced exists.
func installUV(t *testing.T) {
	t.Helper()
	collector, err := os.ReadFile("collector/python")
	require.NoError(t, err)
	recorded := strings.Replace(string(collector), "#!/bin/sh\n", "#!/bin/sh\n[ \"$1\" = -c ] && echo probe >> runtime.txt\n", 1)
	require.NoError(t, os.WriteFile("collector/python", []byte(recorded), 0755))
	planTestFile(t, "pyproject.toml", "[project]\nname = \"fixture\"\n")
	planTestFile(t, "collector/uv", "#!/bin/sh\nif [ \"$1\" = sync ]; then printf '%s\\n' \"$*\" >> uv-checks.txt; [ -f synced ] && exit 0; "+
		"echo 'Would install 1 package' >&2; echo 'error: The environment is outdated; run `uv sync` to update the environment' >&2; exit 1; fi\n"+
		"while [ \"$1\" != python ]; do shift; done\nshift\nexec ./collector/python \"$@\"\n")
	require.NoError(t, os.Chmod("collector/uv", 0755))
	viper.Set("command", "./collector/uv run --frozen python -m pytest tests/test_actual.py")
	settings.Init()
}

func TestFingerprintFailsUntilTheUVEnvironmentIsInSync(t *testing.T) {
	newSkippableBackend(t)
	planRepositoryFixture(t)
	planTestSettings(t)
	installCommandCollector(t, "0")
	installUV(t)

	var output bytes.Buffer
	err := newFixtureSelector(t).Fingerprint(t.Context(), Options{}, &output)
	require.ErrorContains(t, err, "run uv sync first")
	require.ErrorContains(t, err, "The environment is outdated")
	require.Empty(t, output.Bytes())
	require.Equal(t, []string{"sync --check --inexact --frozen"}, readLines(t, "uv-checks.txt"))
	_, err = os.Stat("runtime.txt")
	require.True(t, os.IsNotExist(err), "no probe runs in an environment that isn't installed")

	planTestFile(t, "synced", "")
	fingerprinted := fingerprintKeys(t, Options{})
	var collected bytes.Buffer
	require.NoError(t, newFixtureSelector(t).Collect(t.Context(), Options{Output: "inventory.json.gz"}, &collected))
	var keys InventoryKeys
	require.NoError(t, json.Unmarshal(collected.Bytes(), &keys))
	require.Equal(t, keys, fingerprinted, "a uv environment in sync gives collect's keys")
	require.Len(t, readLines(t, "uv-checks.txt"), 2, "collect runs the command itself and checks nothing")
}
