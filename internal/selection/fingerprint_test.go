package selection

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"strings"
	"testing"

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
