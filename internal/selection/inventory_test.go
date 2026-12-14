package selection

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/DataDog/ddtest/internal/constants"
	"github.com/DataDog/ddtest/internal/environment"
	"github.com/DataDog/ddtest/internal/git"
	"github.com/DataDog/ddtest/internal/platform"
	"github.com/DataDog/ddtest/internal/settings"
	"github.com/DataDog/ddtest/internal/telemetry"
	"github.com/DataDog/ddtest/internal/testoptimization"
	"github.com/DataDog/ddtest/internal/utils"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

// skippableBackend answers like Datadog with the collector fixture's suite skippable, or, when byLevel is set, with
// its response for the requested test level, and records the requests.
type skippableBackend struct {
	mu        sync.Mutex
	paths     []string
	skippable []map[string]any
	byLevel   map[string]string
	// sourceFile is the skippable suite's file in Datadog's suite durations, tests/test_actual.py when empty.
	sourceFile string
}

func newSkippableBackend(t *testing.T) *skippableBackend {
	t.Helper()
	backend := &skippableBackend{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		backend.mu.Lock()
		backend.paths = append(backend.paths, r.URL.Path)
		backend.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v2/libraries/tests/services/setting":
			_, _ = w.Write([]byte(`{"data":{"attributes":{"itr_enabled":true,"tests_skipping":true}}}`))
		case "/api/v2/ci/tests/skippable":
			var request map[string]any
			require.NoError(t, json.Unmarshal(body, &request))
			backend.mu.Lock()
			backend.skippable = append(backend.skippable, request)
			response := `{"data":[{"type":"suite","attributes":{"suite":"actual-suite","configurations":{"test.bundle":"actual.module"}}}]}`
			if backend.byLevel != nil {
				response = `{"data":[]}`
				if answer, exists := backend.byLevel[requestedTestLevel(request)]; exists {
					response = answer
				}
			}
			backend.mu.Unlock()
			_, _ = w.Write([]byte(response))
		case "/api/v2/ci/ddtest/test_suite_durations":
			backend.mu.Lock()
			sourceFile := cmp.Or(backend.sourceFile, "tests/test_actual.py")
			backend.mu.Unlock()
			_, _ = w.Write([]byte(`{"data":{"attributes":{"test_suites":{"actual.module":{"actual-suite":{"source_file":"` + sourceFile + `"}}}}}}`))
		default:
			_, _ = w.Write([]byte(`{"data":[]}`))
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("DD_CIVISIBILITY_AGENTLESS_ENABLED", "true")
	t.Setenv("DD_CIVISIBILITY_AGENTLESS_URL", server.URL)
	t.Setenv("DD_API_KEY", "fixture")
	t.Setenv("DD_INSTRUMENTATION_TELEMETRY_ENABLED", "false")
	return backend
}

func (b *skippableBackend) requested(prefix string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, path := range b.paths {
		if strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return false
}

func newFixtureSelector(t *testing.T) *Selector {
	t.Helper()
	p, err := platform.DetectPlatform()
	require.NoError(t, err)
	fw, err := p.DetectFramework()
	require.NoError(t, err)
	return New(p, fw, telemetry.NoopClient())
}

// collectFixtureInventory collects the collector fixture in a repository and returns the inventory's path, outside
// the repository.
func collectFixtureInventory(t *testing.T) (string, string) {
	t.Helper()
	sha := planRepositoryFixture(t)
	planTestSettings(t)
	installCommandCollector(t, "0")
	output := filepath.Join(t.TempDir(), "inventory.json.gz")
	require.NoError(t, newFixtureSelector(t).Collect(t.Context(), Options{Output: output}, io.Discard))
	return output, sha
}

// leaveCheckout moves to an empty directory with no repository, test files or Python.
func leaveCheckout(t *testing.T) {
	t.Helper()
	t.Chdir(t.TempDir())
	git.ResetCheckout()
	environment.ResetCITags()
}

func selectFromInventories(t *testing.T, paths ...string) (catalogSelection, error) {
	t.Helper()
	var output bytes.Buffer
	err := SelectInventories(t.Context(), InventoryOptions{Inventories: paths, Output: "selection.json"}, &output, telemetry.NoopClient())
	if err != nil {
		return catalogSelection{}, err
	}
	var selection catalogSelection
	require.NoError(t, json.Unmarshal(output.Bytes(), &selection))
	return selection, nil
}

func readFixtureInventory(t *testing.T, path string) Inventory {
	t.Helper()
	data, err := readInventoryBytes(path)
	require.NoError(t, err)
	var inventory Inventory
	require.NoError(t, json.Unmarshal(data, &inventory))
	return inventory
}

// writeFixtureInventory writes an inventory with its keys and digest recomputed, as collect would have written it.
func writeFixtureInventory(t *testing.T, path string, inventory Inventory) {
	t.Helper()
	require.NoError(t, inventory.seal())
	writeRawInventory(t, path, inventory)
}

// writeRawInventory writes v as plain JSON, without recomputing anything.
func writeRawInventory(t *testing.T, path string, v any) {
	t.Helper()
	data, err := json.Marshal(v)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0644))
}

func TestCollectThenSelectEqualsSelectWithLiveCollection(t *testing.T) {
	backend := newSkippableBackend(t)
	inventory, sha := collectFixtureInventory(t)
	require.False(t, backend.requested("/api/v2/libraries/"), "collect must not ask for decisions")
	require.False(t, backend.requested("/api/v2/ci/"), "collect must not ask for decisions")
	backend.paths = nil

	var live bytes.Buffer
	require.NoError(t, newFixtureSelector(t).Select(t.Context(), Options{Output: "live.json"}, &live))
	liveRequests := backend.skippable

	leaveCheckout(t)
	backend.paths, backend.skippable = nil, nil
	var fromInventory bytes.Buffer
	require.NoError(t, SelectInventories(t.Context(), InventoryOptions{Inventories: []string{inventory}, Output: "selection.json"}, &fromInventory, telemetry.NoopClient()))
	require.JSONEq(t, live.String(), fromInventory.String())
	require.Equal(t, liveRequests, backend.skippable)
	require.False(t, backend.requested("/api/v2/git/"), "select without a checkout must not upload git metadata")

	var selection catalogSelection
	require.NoError(t, json.Unmarshal(fromInventory.Bytes(), &selection))
	require.Equal(t, sha, selection.SHA)
	require.Equal(t, "skip", selection.Jobs[0].Decision)
}

// clearIdentityVariables unsets the identity variables a CI environment may set for the test process itself.
func clearIdentityVariables(t *testing.T) {
	t.Helper()
	for _, key := range inventoryIdentityVariables {
		t.Setenv(key, "")
		require.NoError(t, os.Unsetenv(key))
	}
}

func TestCollectWritesTheInventoryFormat(t *testing.T) {
	clearIdentityVariables(t)
	t.Setenv("DD_ENV", "ci")
	t.Setenv("DD_TEST_MANAGEMENT_ENABLED", "true")
	t.Setenv("GITHUB_RUN_ID", "12345")
	t.Setenv("CI_JOB_IMAGE", "")
	newSkippableBackend(t)
	t.Setenv("DD_API_KEY", "secret-key")
	t.Setenv("DD_TRACE_DEBUG", "true")
	sha := planRepositoryFixture(t)
	planTestSettings(t)
	installCommandCollector(t, "0")
	planTestFile(t, "alternate.ini", "[pytest]\n")
	planTestFile(t, "uv.lock", "lock contents")
	output := filepath.Join(t.TempDir(), "inventory.json.gz")
	var printed bytes.Buffer
	require.NoError(t, newFixtureSelector(t).Collect(t.Context(), Options{Output: output, EnvHash: "py312-default"}, &printed))

	data, err := os.ReadFile(output)
	require.NoError(t, err)
	require.Equal(t, []byte{0x1f, 0x8b}, data[:2], "the inventory is gzipped")
	decompressed, err := readInventoryBytes(output)
	require.NoError(t, err)
	require.NotContains(t, string(decompressed), "secret-key")
	inventory := readFixtureInventory(t, output)
	require.Equal(t, InventorySchemaVersion, inventory.SchemaVersion)
	require.Equal(t, "ddtest", inventory.Producer.Name)
	require.NotEmpty(t, inventory.Producer.CreatedAt)

	require.Equal(t, InventoryIdentity{Repo: "example.com/org/repo", Commit: sha, Job: "pytest", EnvHash: "py312-default",
		Argv: []string{"./collector/python", "-m", "pytest", "--maxfail=1", "-c", "alternate.ini", "tests/test_actual.py::actual-test"}, Cwd: ".",
		ConfigFile: InventoryFileDigest{File: "alternate.ini", SHA256: sha256Hex([]byte("[pytest]\n"))}}, inventory.Identity)

	inputs := inventory.Inputs
	require.Equal(t, []string{"uv.lock"}, inputs.LockFiles)
	require.Equal(t, sha256Hex([]byte("lock contents")), inputs.LockSHA256)
	require.Equal(t, sha256Hex([]byte("ddtrace==4.16.1\npytest==9.1.1")), inputs.VenvSHA256)
	require.Equal(t, map[string]string{"ddtrace": "4.16.1", "pytest": "9.1.1"}, inputs.Plugins)
	require.Equal(t, "CPython", inputs.Configurations["runtime.name"])
	require.Equal(t, "sha256:"+sha256Hex([]byte("ci")), inputs.Env["DD_ENV"])
	require.NotContains(t, inputs.Env, "DD_API_KEY")
	require.NotContains(t, inputs.Env, "GITHUB_RUN_ID")
	require.Contains(t, inputs.EnvExcluded, "GITHUB_RUN_ID")
	require.Contains(t, inputs.EnvSetByProducer, "DD_API_KEY")
	require.Contains(t, inputs.EnvSetByProducer, "PYTEST_ADDOPTS")
	require.Contains(t, inputs.EnvSetByProducer, "DD_TEST_OPTIMIZATION_DISCOVERY_FILE")

	require.Equal(t, "pytest", inventory.Datadog.Framework)
	require.Equal(t, "repo", inventory.Datadog.Service)
	require.Equal(t, "ci", inventory.Datadog.Env)
	require.Equal(t, "suite", inventory.Datadog.TestLevel)
	require.Equal(t, map[string]string{"DD_ENV": "ci", "DD_TEST_MANAGEMENT_ENABLED": "true"}, inventory.Datadog.Variables)
	require.Equal(t, sha, inventory.Datadog.Git[constants.GitCommitSHA])
	require.Equal(t, "https://example.com/org/repo.git", inventory.Datadog.Git[constants.GitRepositoryURL])
	require.Equal(t, "initial", inventory.Datadog.Git[constants.GitCommitMessage])
	require.Len(t, inventory.Datadog.Git, len(inventoryGitTags))

	require.True(t, inventory.Complete)
	require.Empty(t, inventory.Errors)
	require.Equal(t, "actual-suite", inventory.Tests[0].Suite)
	require.Equal(t, "tests/test_actual.py", inventory.Tests[0].SuiteSourceFile)
	require.Equal(t, []string{}, inventory.UnskippableFiles)
	require.Equal(t, InventoryCounts{Files: 1, Cases: 1}, inventory.Counts)
	require.Empty(t, inventory.usableReason(), "the keys and digest match the contents")
	require.Len(t, inventory.Keys.Environment, 64)
	require.NotEqual(t, inventory.Keys.Environment, inventory.Keys.Exact)

	var keys InventoryKeys
	require.NoError(t, json.Unmarshal(printed.Bytes(), &keys))
	require.Equal(t, inventory.Keys, keys, "collect prints the keys")
}

func TestInventoryKeys(t *testing.T) {
	newSkippableBackend(t)
	path, _ := collectFixtureInventory(t)
	base := readFixtureInventory(t, path)
	keys := func(change func(*Inventory)) InventoryKeys {
		inventory := readFixtureInventory(t, path)
		change(&inventory)
		require.NoError(t, inventory.seal())
		return inventory.Keys
	}
	otherCommit := keys(func(i *Inventory) { i.Identity.Commit = strings.Repeat("2", 40) })
	require.Equal(t, base.Keys.Environment, otherCommit.Environment, "the environment key is the same on another commit")
	require.NotEqual(t, base.Keys.Exact, otherCommit.Exact)
	for name, change := range map[string]func(*Inventory){
		"job":         func(i *Inventory) { i.Identity.Job = "other" },
		"env hash":    func(i *Inventory) { i.Identity.EnvHash = "py313" },
		"argv":        func(i *Inventory) { i.Identity.Argv = append(i.Identity.Argv, "-x") },
		"config":      func(i *Inventory) { i.Identity.ConfigFile.SHA256 = "changed" },
		"lock":        func(i *Inventory) { i.Inputs.LockSHA256 = "changed" },
		"venv":        func(i *Inventory) { i.Inputs.VenvSHA256 = "changed" },
		"image":       func(i *Inventory) { i.Inputs.Image = "sha256:other" },
		"runtime":     func(i *Inventory) { i.Inputs.Configurations["runtime.version"] = "3.13.0" },
		"plugins":     func(i *Inventory) { i.Inputs.Plugins["pytest-xdist"] = "3.6.1" },
		"environment": func(i *Inventory) { i.Inputs.Env["PYTHONHASHSEED"] = "sha256:0" },
	} {
		require.NotEqual(t, base.Keys.Environment, keys(change).Environment, name)
	}
	unchanged := keys(func(i *Inventory) {
		i.Datadog.Service, i.Producer.CreatedAt, i.Tests = "other", "2000-01-01T00:00:00Z", nil
	})
	require.Equal(t, base.Keys, unchanged, "the keys cover the identity and inputs only")
}

func TestCollectUploadsGitMetadataWithAnAPIKey(t *testing.T) {
	backend := newSkippableBackend(t)
	collectFixtureInventory(t)
	require.True(t, backend.requested(constants.SearchCommitsURLPath))
	require.True(t, backend.requested(constants.SendPackFilesURLPath))
	require.False(t, backend.requested("/api/v2/libraries/tests/services/setting"))
	require.False(t, backend.requested("/api/v2/ci/tests/skippable"))
}

func TestCollectedCommandNeverSeesTheAPIKey(t *testing.T) {
	backend := newSkippableBackend(t)
	t.Setenv("DD_API_KEY", "secret-key")
	planRepositoryFixture(t)
	planTestSettings(t)
	installCommandCollector(t, "0")
	// The collector records the key each process it runs sees: the probes, then discovery.
	collector, err := os.ReadFile("collector/python")
	require.NoError(t, err)
	recorded := strings.Replace(string(collector), "#!/bin/sh\n", "#!/bin/sh\nprintf '%s\\n' \"${DD_API_KEY-unset}\" >> keys.txt\n", 1)
	require.NoError(t, os.WriteFile("collector/python", []byte(recorded), 0755))
	require.NoError(t, newFixtureSelector(t).Collect(t.Context(), Options{Output: "inventory.json.gz"}, io.Discard))
	keys, err := os.ReadFile("keys.txt")
	require.NoError(t, err)
	require.NotContains(t, string(keys), "secret-key")
	require.Contains(t, string(keys), "unset")
	require.True(t, backend.requested(constants.SearchCommitsURLPath))
	require.Equal(t, "secret-key", os.Getenv("DD_API_KEY"))
}

func TestCollectListsPackagesAfterTheCommandRan(t *testing.T) {
	newSkippableBackend(t)
	planRepositoryFixture(t)
	planTestSettings(t)
	installCommandCollector(t, "0")
	collector, err := os.ReadFile("collector/python")
	require.NoError(t, err)
	recorded := strings.Replace(string(collector), "#!/bin/sh\n",
		"#!/bin/sh\ncase \"$2\" in *distributions*) echo packages >> calls.txt;; *) [ \"$1\" = -c ] || echo discovery >> calls.txt;; esac\n", 1)
	require.NoError(t, os.WriteFile("collector/python", []byte(recorded), 0755))
	require.NoError(t, newFixtureSelector(t).Collect(t.Context(), Options{Output: "inventory.json.gz"}, io.Discard))
	calls, err := os.ReadFile("calls.txt")
	require.NoError(t, err)
	require.Equal(t, "discovery\npackages\n", string(calls), "a command that installs dependencies as it starts has run first")
}

func TestCollectReadsTheConfigFilePYTEST_ADDOPTSNames(t *testing.T) {
	newSkippableBackend(t)
	planRepositoryFixture(t)
	planTestSettings(t)
	installCommandCollector(t, "0")
	viper.Set("command", "./collector/python -m pytest tests/test_actual.py")
	settings.Init()
	planTestFile(t, "ci/pytest.ini", "[pytest]\n")
	t.Setenv("PYTEST_ADDOPTS", "-c ci/pytest.ini")
	require.NoError(t, newFixtureSelector(t).Collect(t.Context(), Options{Output: "inventory.json.gz"}, io.Discard))
	require.Equal(t, "ci/pytest.ini", readFixtureInventory(t, "inventory.json.gz").Identity.ConfigFile.File)
}

func TestCollectWithoutAnAPIKeySendsNothing(t *testing.T) {
	backend := newSkippableBackend(t)
	t.Setenv("DD_API_KEY", "")
	collectFixtureInventory(t)
	require.Empty(t, backend.paths)
}

func TestCollectFailureLeavesTheExistingInventory(t *testing.T) {
	newSkippableBackend(t)
	planRepositoryFixture(t)
	planTestSettings(t)
	installCommandCollector(t, "2")
	require.NoError(t, newFixtureSelector(t).Collect(t.Context(), Options{Output: "inventory.json.gz"}, io.Discard))
	inventory := readFixtureInventory(t, "inventory.json.gz")
	require.False(t, inventory.Complete)
	require.Contains(t, inventory.Errors[0], "full discovery failed")

	planTestFile(t, "inventory.json.gz", "existing inventory")
	viper.Set("strict_discovery", true)
	settings.Init()
	require.Error(t, newFixtureSelector(t).Collect(t.Context(), Options{Output: "inventory.json.gz"}, io.Discard))
	saved, err := os.ReadFile("inventory.json.gz")
	require.NoError(t, err)
	require.Equal(t, "existing inventory", string(saved))
	entries, err := os.ReadDir(".")
	require.NoError(t, err)
	for _, entry := range entries {
		require.False(t, strings.HasPrefix(entry.Name(), ".inventory.json.gz."), "temporary inventory left behind: %s", entry.Name())
	}
}

func TestCollectRejectsAMissingLockFile(t *testing.T) {
	newSkippableBackend(t)
	planRepositoryFixture(t)
	planTestSettings(t)
	installCommandCollector(t, "0")
	err := newFixtureSelector(t).Collect(t.Context(), Options{Output: "inventory.json.gz", LockFiles: []string{"missing.lock"}}, io.Discard)
	require.ErrorContains(t, err, "missing.lock")
}

func TestSelectKeepsUnusableInventoryCommandsAtRun(t *testing.T) {
	newSkippableBackend(t)
	path, _ := collectFixtureInventory(t)
	base := readFixtureInventory(t, path)
	leaveCheckout(t)
	unusable := func(change func(*Inventory)) Inventory {
		inventory := readFixtureInventory(t, path)
		inventory.Identity.Job = "unusable"
		change(&inventory)
		return inventory
	}
	for name, inventory := range map[string]Inventory{
		"incomplete":         unusable(func(i *Inventory) { i.Complete = false }),
		"errors":             unusable(func(i *Inventory) { i.Errors = []string{"collection failed"} }),
		"an empty error":     unusable(func(i *Inventory) { i.Errors = []string{""} }),
		"no identity":        unusable(func(i *Inventory) { i.Datadog.Variables = nil }),
		"no unskippable":     unusable(func(i *Inventory) { i.UnskippableFiles = nil }),
		"marked unskippable": unusable(func(i *Inventory) { i.UnskippableFiles = []string{"tests/test_actual.py"} }),
	} {
		t.Run(name, func(t *testing.T) {
			writeFixtureInventory(t, "unusable.json", inventory)
			selection, err := selectFromInventories(t, path, "unusable.json")
			require.NoError(t, err)
			require.Equal(t, "skip", selection.Commands[0].Decision, "the usable command is still decided")
			require.Equal(t, "run", selection.Commands[1].Decision)
			require.Equal(t, "run", selection.Jobs[1].Decision)
		})
	}

	sealed := unusable(func(*Inventory) {})
	require.NoError(t, sealed.seal())
	for name, change := range map[string]func(*Inventory){
		"keys differ from the inputs":  func(i *Inventory) { i.Inputs.VenvSHA256 = "changed" },
		"tests differ from the digest": func(i *Inventory) { i.Tests[0].Name = "changed" },
		"counts differ from the tests": func(i *Inventory) { i.Counts.Cases = 7 },
	} {
		t.Run(name, func(t *testing.T) {
			inventory := sealed
			inventory.Tests = slices.Clone(sealed.Tests)
			change(&inventory)
			writeRawInventory(t, "unusable.json", inventory)
			selection, err := selectFromInventories(t, path, "unusable.json")
			require.NoError(t, err)
			require.Equal(t, "run", selection.Commands[1].Decision)
			require.Contains(t, selection.Commands[1].Reason, "do not match")
		})
	}

	t.Run("missing keys don't make two jobs one command", func(t *testing.T) {
		other := base
		other.Identity.Job = "other"
		for name, inventory := range map[string]Inventory{"first.json": base, "second.json": other} {
			inventory.Keys = InventoryKeys{}
			writeRawInventory(t, name, inventory)
		}
		selection, err := selectFromInventories(t, "first.json", "second.json")
		require.NoError(t, err)
		require.Equal(t, "run", selection.Commands[0].Decision)
		require.Equal(t, "run", selection.Commands[1].Decision)
	})

	t.Run("unknown top-level field", func(t *testing.T) {
		raw := rawInventory(t, base)
		raw["future"] = "value"
		writeRawInventory(t, "inventory.json", raw)
		selection, err := selectFromInventories(t, "inventory.json")
		require.NoError(t, err)
		require.Equal(t, "skip", selection.Commands[0].Decision)
	})

	t.Run("unknown input", func(t *testing.T) {
		// A newer ddtest with another input computes its keys over it too.
		raw := rawInventory(t, base)
		inputs := raw["inputs"].(map[string]any)
		inputs["future"] = "value"
		identity := maps.Clone(raw["identity"].(map[string]any))
		delete(identity, "commit")
		environmentKey, err := canonicalSHA256(map[string]any{"identity": identity, "inputs": inputs})
		require.NoError(t, err)
		exactKey, err := canonicalSHA256(map[string]any{"environment": environmentKey, "commit": base.Identity.Commit})
		require.NoError(t, err)
		raw["keys"] = map[string]any{"environment": environmentKey, "exact": exactKey}
		writeRawInventory(t, "inventory.json", raw)
		selection, err := selectFromInventories(t, "inventory.json")
		require.NoError(t, err)
		require.Equal(t, "run", selection.Commands[0].Decision, "a field the keys cover but this ddtest doesn't know is a mismatch")
	})

	t.Run("unknown schema version", func(t *testing.T) {
		inventory := base
		inventory.SchemaVersion = InventorySchemaVersion + 1
		writeRawInventory(t, "inventory.json", inventory)
		selection, err := selectFromInventories(t, "inventory.json")
		require.NoError(t, err)
		require.Len(t, selection.Jobs, 1)
		require.Equal(t, "run", selection.Jobs[0].Decision, "a job with an inventory this ddtest can't read runs")
		require.Empty(t, selection.Commands)
	})

	t.Run("unknown schema version in a job with another command", func(t *testing.T) {
		writeRawInventory(t, "usable.json", base)
		unknown := rawInventory(t, base)
		unknown["schema_version"] = InventorySchemaVersion + 1
		unknown["identity"].(map[string]any)["argv"] = []any{"python", "-m", "pytest", "tests/other"}
		writeRawInventory(t, "unknown.json", unknown)
		selection, err := selectFromInventories(t, "usable.json", "unknown.json")
		require.NoError(t, err)
		require.Equal(t, "skip", selection.Commands[0].Decision, "the readable command is still decided")
		require.Len(t, selection.Jobs, 1)
		require.Equal(t, "run", selection.Jobs[0].Decision, "the job runs: one of its commands can't be read")
		require.Contains(t, selection.Jobs[0].Reason, "unknown schema version")
	})

	t.Run("unknown schema version without a job", func(t *testing.T) {
		writeRawInventory(t, "usable.json", base)
		writeRawInventory(t, "unknown.json", map[string]any{"schema_version": InventorySchemaVersion + 1, "commands": []any{}})
		selection, err := selectFromInventories(t, "usable.json", "unknown.json")
		require.NoError(t, err)
		require.Empty(t, selection.Jobs, "any job may have a command select can't see, so no job gets a decision")
	})
}

func rawInventory(t *testing.T, inventory Inventory) map[string]any {
	t.Helper()
	data, err := json.Marshal(inventory)
	require.NoError(t, err)
	raw := map[string]any{}
	require.NoError(t, json.Unmarshal(data, &raw))
	return raw
}

// selectWithChangedFiles selects from paths with the listed changed files, or without a list when changed is nil.
func selectWithChangedFiles(t *testing.T, changed []string, paths ...string) catalogSelection {
	t.Helper()
	options := InventoryOptions{Inventories: paths, Output: "selection.json"}
	if changed != nil {
		options.ChangedFiles = "changed.txt"
		planTestFile(t, "changed.txt", strings.Join(changed, "\n")+"\n")
	}
	var output bytes.Buffer
	require.NoError(t, SelectInventories(t.Context(), options, &output, telemetry.NoopClient()))
	var selection catalogSelection
	require.NoError(t, json.Unmarshal(output.Bytes(), &selection))
	return selection
}

func TestSelectCountsFilesLikeAnInventorysDoctestFiles(t *testing.T) {
	backend := newSkippableBackend(t)
	path, _ := collectFixtureInventory(t)
	leaveCheckout(t)
	t.Setenv("DD_GIT_COMMIT_SHA", strings.Repeat("3", 40))
	// The same test, found in a file pytest's default names don't find: a doctest of a module --doctest-modules
	// collects, a doctest of a text file --doctest-glob names, and a test of a file a custom python_files pattern
	// names.
	inventoryIn := func(t *testing.T, name, file, test string) string {
		t.Helper()
		inventory := readFixtureInventory(t, path)
		require.Len(t, inventory.Tests, 1)
		inventory.Tests[0].SuiteSourceFile, inventory.Tests[0].Name = file, test
		writeFixtureInventory(t, name, inventory)
		return name
	}
	doctests := inventoryIn(t, "doctests.json", "src/shapes/area.py", "shapes.area.area")
	guide := inventoryIn(t, "guide.json", "docs/guide.rst", "guide.rst")
	custom := inventoryIn(t, "custom.json", "tests/check_area.py", "test_area")

	sourceFiles := map[string]string{doctests: "src/shapes/area.py", guide: "docs/guide.rst", custom: "tests/check_area.py", path: "tests/test_actual.py"}
	for _, scenario := range []struct {
		name, inventory string
		changed         []string
		stale           bool
	}{
		{name: "the module with the doctests", inventory: doctests, changed: []string{"src/shapes/area.py"}, stale: true},
		{name: "another module, which can gain doctests", inventory: doctests, changed: []string{"README.md", "src/shapes/volume.py"}, stale: true},
		{name: "a new module", inventory: doctests, changed: []string{"src/solids/cube.py"}, stale: true},
		{name: "no Python file", inventory: doctests, changed: []string{"README.md", "src/shapes/table.csv"}},
		{name: "a new text file", inventory: guide, changed: []string{"docs/install.rst"}, stale: true},
		{name: "a module, next to doctests in text files", inventory: guide, changed: []string{"src/shapes/area.py"}},
		// Without doctests, the inventory's other test files don't widen the changes that count.
		{name: "a file like a custom pattern's test files", inventory: custom, changed: []string{"tests/check_volume.py"}},
		// The tests of the collected fixture are in a file of pytest's default names.
		{name: "a module, next to default test files", inventory: path, changed: []string{"src/shapes/area.py"}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			// Datadog's suite durations name the file the skippable suite is in.
			backend.mu.Lock()
			backend.sourceFile = sourceFiles[scenario.inventory]
			backend.mu.Unlock()
			selection := selectWithChangedFiles(t, scenario.changed, scenario.inventory)
			if !scenario.stale {
				require.Equal(t, "skip", selection.Jobs[0].Decision, selection.Commands[0].Reason)
				require.Empty(t, selection.Commands[0].Inventory)
				return
			}
			require.Equal(t, "run", selection.Jobs[0].Decision)
			require.Contains(t, selection.Commands[0].Reason, "changed since, which can change the collected tests")
			require.Equal(t, "stale", selection.Commands[0].Inventory)
		})
	}
}

func TestSelectReusesAnEarlierCommitsInventory(t *testing.T) {
	backend := newSkippableBackend(t)
	path, earlier := collectFixtureInventory(t)
	leaveCheckout(t)
	selected := strings.Repeat("3", 40)
	t.Setenv("DD_GIT_COMMIT_SHA", selected)
	t.Setenv("DD_GIT_BRANCH", "feature")

	backend.skippable = nil
	selection := selectWithChangedFiles(t, nil, path)
	require.Equal(t, selected, selection.SHA)
	require.Equal(t, "skip", selection.Jobs[0].Decision, "without the changes, Datadog's answer for the selected commit decides")
	require.Len(t, backend.skippable, 1)
	attributes := backend.skippable[0]["data"].(map[string]any)["attributes"].(map[string]any)
	require.Equal(t, selected, attributes["sha"], "Datadog is asked about the selected commit, not the inventory's")
	require.NotEqual(t, earlier, attributes["sha"])

	for name, changed := range map[string][]string{
		"no changes":                     {},
		"a source file":                  {"src/shapes/area.py"},
		"a helper outside test patterns": {"tests/helpers.py", "README.md"},
	} {
		t.Run(name, func(t *testing.T) {
			selection := selectWithChangedFiles(t, changed, path)
			require.Equal(t, "skip", selection.Jobs[0].Decision)
			require.Empty(t, selection.Commands[0].Inventory, "a skipped command's inventory isn't stale")
			require.Empty(t, selection.Jobs[0].Inventory)
		})
	}
	for name, changed := range map[string][]string{
		"a new test file":     {"src/a.py", "tests/test_new.py"},
		"a conftest":          {"tests/conftest.py"},
		"a package marker":    {"tests/__init__.py"},
		"the config file":     {"alternate.ini"},
		"a pytest config":     {"pyproject.toml"},
		"an edited test file": {"./tests/test_actual.py"},
	} {
		t.Run(name, func(t *testing.T) {
			selection := selectWithChangedFiles(t, changed, path)
			require.Equal(t, "run", selection.Jobs[0].Decision)
			require.Contains(t, selection.Commands[0].Reason, "changed since, which can change the collected tests")
			require.Equal(t, "stale", selection.Commands[0].Inventory)
			require.Equal(t, "stale", selection.Jobs[0].Inventory)
			require.Equal(t, "a command requires execution", selection.Jobs[0].Reason)
		})
	}

	t.Run("the selection file marks a stale inventory", func(t *testing.T) {
		selectWithChangedFiles(t, []string{"tests/test_new.py"}, path)
		data, err := os.ReadFile("selection.json")
		require.NoError(t, err)
		var raw struct {
			Commands []map[string]any `json:"commands"`
			Jobs     []map[string]any `json:"jobs"`
		}
		require.NoError(t, json.Unmarshal(data, &raw))
		require.Equal(t, "stale", raw.Commands[0]["inventory"])
		require.Equal(t, "stale", raw.Jobs[0]["inventory"])
		selectWithChangedFiles(t, []string{"src/a.py"}, path)
		data, err = os.ReadFile("selection.json")
		require.NoError(t, err)
		require.NotContains(t, string(data), `"inventory"`, "the field is left out when the inventory isn't stale")
	})

	t.Run("another reason to run isn't a stale inventory", func(t *testing.T) {
		incomplete := readFixtureInventory(t, path)
		incomplete.Complete, incomplete.Errors = false, []string{"full discovery failed"}
		writeFixtureInventory(t, "incomplete.json", incomplete)
		selection := selectWithChangedFiles(t, []string{"tests/test_new.py"}, "incomplete.json")
		require.Equal(t, "run", selection.Commands[0].Decision)
		require.Empty(t, selection.Commands[0].Inventory)
		require.Empty(t, selection.Jobs[0].Inventory)
	})

	t.Run("changes don't stop an inventory of the selected commit", func(t *testing.T) {
		t.Setenv("DD_GIT_COMMIT_SHA", earlier)
		selection := selectWithChangedFiles(t, []string{"tests/test_new.py"}, path)
		require.Equal(t, "skip", selection.Jobs[0].Decision)
	})

	t.Run("a missing changed files list is an error", func(t *testing.T) {
		var output bytes.Buffer
		err := SelectInventories(t.Context(), InventoryOptions{Inventories: []string{path}, Output: "selection.json", ChangedFiles: "missing.txt"}, &output, telemetry.NoopClient())
		require.ErrorContains(t, err, "changed files")
	})
}

func TestReadChangedFiles(t *testing.T) {
	t.Chdir(t.TempDir())
	changed, err := readChangedFiles("")
	require.NoError(t, err)
	require.Nil(t, changed, "no list means the changes are unknown")
	planTestFile(t, "lines.txt", "src/a.py\r\n\"tests/test_\\303\\251.py\"\n./tests/conftest.py\n\n")
	changed, err = readChangedFiles("lines.txt")
	require.NoError(t, err)
	require.Equal(t, []string{"src/a.py", "tests/test_é.py", "tests/conftest.py"}, changed, "git's quoted paths are decoded")
	planTestFile(t, "nul.txt", "src/a b.py\x00tests/test_new\ncase.py\x00\"quoted\".py\x00")
	changed, err = readChangedFiles("nul.txt")
	require.NoError(t, err)
	require.Equal(t, []string{"src/a b.py", "tests/test_new\ncase.py", `"quoted".py`}, changed, "-z output keeps newlines and isn't quoted")
	planTestFile(t, "empty.txt", "")
	changed, err = readChangedFiles("empty.txt")
	require.NoError(t, err)
	require.Equal(t, []string{}, changed, "an empty list means nothing changed")
	planTestFile(t, "broken.txt", "\"unterminated\n")
	_, err = readChangedFiles("broken.txt")
	require.Error(t, err)
}

func TestSelectSeesAChangeToAnAttachedConfigFile(t *testing.T) {
	newSkippableBackend(t)
	planRepositoryFixture(t)
	planTestSettings(t)
	installCommandCollector(t, "0")
	viper.Set("command", "./collector/python -m pytest tests/test_actual.py -ccustom.ini")
	settings.Init()
	planTestFile(t, "custom.ini", "[pytest]\npython_files = test_*\n")
	require.NoError(t, newFixtureSelector(t).Collect(t.Context(), Options{Output: "inventory.json.gz"}, io.Discard))
	require.Equal(t, "custom.ini", readFixtureInventory(t, "inventory.json.gz").Identity.ConfigFile.File)
	inventory, err := filepath.Abs("inventory.json.gz")
	require.NoError(t, err)

	leaveCheckout(t)
	t.Setenv("DD_GIT_COMMIT_SHA", strings.Repeat("3", 40))
	require.Equal(t, "skip", selectWithChangedFiles(t, nil, inventory).Jobs[0].Decision)
	selection := selectWithChangedFiles(t, []string{"custom.ini"}, inventory)
	require.Equal(t, "run", selection.Jobs[0].Decision, "a change to the config file the command names keeps it runnable")
	require.Contains(t, selection.Commands[0].Reason, "custom.ini")
}

func TestSelectKeepsInventoriesANewerDdtestToldApart(t *testing.T) {
	newSkippableBackend(t)
	path, _ := collectFixtureInventory(t)
	base := readFixtureInventory(t, path)
	leaveCheckout(t)
	// A newer ddtest records an input this one drops, and its keys cover it.
	for name, value := range map[string]string{"a.json": "a", "b.json": "b"} {
		raw := rawInventory(t, base)
		inputs := raw["inputs"].(map[string]any)
		inputs["future"] = value
		identity := maps.Clone(raw["identity"].(map[string]any))
		delete(identity, "commit")
		environmentKey, err := canonicalSHA256(map[string]any{"identity": identity, "inputs": inputs})
		require.NoError(t, err)
		exactKey, err := canonicalSHA256(map[string]any{"environment": environmentKey, "commit": base.Identity.Commit})
		require.NoError(t, err)
		raw["keys"] = map[string]any{"environment": environmentKey, "exact": exactKey}
		writeRawInventory(t, name, raw)
	}
	selection, err := selectFromInventories(t, "a.json", "b.json")
	require.NoError(t, err, "two commands a newer ddtest told apart are not the same command")
	require.Len(t, selection.Jobs, 1)
	require.Len(t, selection.Commands, 2)
	require.NotEqual(t, selection.Commands[0].ID, selection.Commands[1].ID)
	require.Equal(t, "run", selection.Jobs[0].Decision)

	_, err = selectFromInventories(t, "a.json", "a.json")
	require.ErrorContains(t, err, "the same command")
}

func TestRequestGitDescribesTheSelectedCommit(t *testing.T) {
	inventory := Inventory{Identity: InventoryIdentity{Commit: "aaa"}, Datadog: InventoryDatadog{Git: map[string]string{
		constants.GitRepositoryURL: "https://example.com/org/repo.git", constants.GitCommitSHA: "aaa", constants.GitBranch: "main",
		constants.GitTag: "v1", constants.GitCommitMessage: "earlier", constants.GitHeadCommit: "hhh", constants.GitHeadMessage: "head",
	}}}
	require.Equal(t, inventory.Datadog.Git, requestGit([]Inventory{inventory}, "aaa"))
	git := requestGit([]Inventory{inventory}, "bbb")
	require.Equal(t, map[string]string{constants.GitRepositoryURL: "https://example.com/org/repo.git", constants.GitCommitSHA: "bbb",
		constants.GitBranch: "main", constants.GitTag: "", constants.GitCommitMessage: "", constants.GitHeadCommit: "", constants.GitHeadMessage: ""}, git)
	require.Equal(t, "aaa", inventory.Datadog.Git[constants.GitCommitSHA], "the inventory is unchanged")
	t.Setenv("DD_GIT_BRANCH", "refs/heads/feature")
	t.Setenv("DD_GIT_TAG", "refs/tags/v2")
	t.Setenv("DD_GIT_COMMIT_MESSAGE", "selected")
	git = requestGit([]Inventory{inventory}, "bbb")
	require.Equal(t, "feature", git[constants.GitBranch], "the branch is normalized as live selection does")
	require.Equal(t, "v2", git[constants.GitTag])
	require.Equal(t, "selected", git[constants.GitCommitMessage])
}

func TestSelectRejectsInconsistentInventories(t *testing.T) {
	newSkippableBackend(t)
	path, sha := collectFixtureInventory(t)
	leaveCheckout(t)
	write := func(t *testing.T, name string, change func(*Inventory)) string {
		inventory := readFixtureInventory(t, path)
		change(&inventory)
		writeFixtureInventory(t, name, inventory)
		return name
	}
	for name, inventories := range map[string]func(t *testing.T) []string{
		"malformed": func(t *testing.T) []string {
			planTestFile(t, "inventory.json", `{"schema_version": 1, "identity": {`)
			return []string{"inventory.json"}
		},
		"over the size cap": func(t *testing.T) []string {
			original := maxInventoryBytes
			maxInventoryBytes = 16
			t.Cleanup(func() { maxInventoryBytes = original })
			return []string{path}
		},
		"no git": func(t *testing.T) []string {
			return []string{write(t, "inventory.json", func(i *Inventory) { i.Datadog.Git = nil })}
		},
		"no repository": func(t *testing.T) []string {
			return []string{write(t, "inventory.json", func(i *Inventory) { i.Identity.Repo = "" })}
		},
		"git commit differs from the identity": func(t *testing.T) []string {
			return []string{write(t, "inventory.json", func(i *Inventory) { i.Datadog.Git[constants.GitCommitSHA] = strings.Repeat("2", 40) })}
		},
		"git repository differs from the identity": func(t *testing.T) []string {
			return []string{write(t, "inventory.json", func(i *Inventory) { i.Datadog.Git[constants.GitRepositoryURL] = "https://example.com/org/other.git" })}
		},
		"another repository": func(t *testing.T) []string {
			t.Setenv("DD_GIT_REPOSITORY_URL", "https://example.com/org/other.git")
			return []string{path}
		},
		"inventories of different repositories": func(t *testing.T) []string {
			return []string{path, write(t, "other.json", func(i *Inventory) { i.Identity.Repo, i.Identity.Job = "example.com/org/other", "other" })}
		},
		"inventories of different commits without DD_GIT_COMMIT_SHA": func(t *testing.T) []string {
			return []string{path, write(t, "other.json", func(i *Inventory) {
				i.Identity.Commit, i.Identity.Job = strings.Repeat("2", 40), "other"
				i.Datadog.Git[constants.GitCommitSHA] = i.Identity.Commit
			})}
		},
		"parent path": func(t *testing.T) []string {
			return []string{write(t, "inventory.json", func(i *Inventory) { i.Tests[0].SuiteSourceFile = "../outside.py" })}
		},
		"absolute path": func(t *testing.T) []string {
			return []string{write(t, "inventory.json", func(i *Inventory) { i.UnskippableFiles = []string{"/etc/passwd"} })}
		},
		"the same command twice": func(t *testing.T) []string {
			return []string{path, path}
		},
	} {
		t.Run(name, func(t *testing.T) {
			paths := inventories(t)
			planTestFile(t, "selection.json", "existing selection")
			_, err := selectFromInventories(t, paths...)
			require.Error(t, err)
			saved, readErr := os.ReadFile("selection.json")
			require.NoError(t, readErr)
			require.Equal(t, "existing selection", string(saved))
		})
	}
	t.Run("matching DD_GIT values", func(t *testing.T) {
		t.Setenv("DD_GIT_COMMIT_SHA", strings.ToUpper(sha))
		t.Setenv("DD_GIT_REPOSITORY_URL", "https://user:token@example.com/org/repo.git")
		selection, err := selectFromInventories(t, path)
		require.NoError(t, err)
		require.Equal(t, "skip", selection.Commands[0].Decision)
	})
	t.Run("credentials stay out of the mismatch error", func(t *testing.T) {
		t.Setenv("DD_GIT_REPOSITORY_URL", "https://user:token@example.com/org/other.git")
		_, err := selectFromInventories(t, path)
		require.ErrorContains(t, err, "example.com/org/other.git")
		require.NotContains(t, err.Error(), "token")
	})
}

func TestSelectAsksAboutTheInventoryIdentity(t *testing.T) {
	backend := newSkippableBackend(t)
	t.Setenv("DD_ENV", "ci")
	path, _ := collectFixtureInventory(t)
	leaveCheckout(t)
	expected, err := selectFromInventories(t, path)
	require.NoError(t, err)
	expectedRequests := backend.skippable

	for name, variables := range map[string]map[string]string{
		"orchestrator service": {"DD_SERVICE": "orchestrator"},
		"orchestrator env":     {"DD_ENV": "production"},
		"orchestrator tags":    {"DD_TAGS": "test.configuration.variant:other"},
		"skipping turned on":   {"DD_CIVISIBILITY_ITR_ENABLED": "true"},
	} {
		t.Run(name, func(t *testing.T) {
			for key, value := range variables {
				t.Setenv(key, value)
			}
			backend.skippable = nil
			selection, err := selectFromInventories(t, path)
			require.NoError(t, err)
			require.Equal(t, expected, selection)
			require.Equal(t, expectedRequests, backend.skippable)
			for key, value := range variables {
				require.Equal(t, value, os.Getenv(key), "the select process environment is restored")
			}
		})
	}

	for name, variables := range map[string]map[string]string{
		"skipping turned off": {"DD_CIVISIBILITY_ITR_ENABLED": "false"},
		"skipping prevented":  {"_DD_CIVISIBILITY_ITR_PREVENT_TEST_SKIPPING": "true"},
	} {
		t.Run(name, func(t *testing.T) {
			for key, value := range variables {
				t.Setenv(key, value)
			}
			selection, err := selectFromInventories(t, path)
			require.NoError(t, err)
			require.Equal(t, "run", selection.Commands[0].Decision)
			require.Contains(t, selection.Commands[0].Reason, "worker skipping disabled")
		})
	}

	t.Run("skipping turned off at collection", func(t *testing.T) {
		inventory := readFixtureInventory(t, path)
		inventory.Datadog.Variables["DD_CIVISIBILITY_ITR_ENABLED"] = "false"
		writeFixtureInventory(t, "inventory.json", inventory)
		t.Setenv("DD_CIVISIBILITY_ITR_ENABLED", "true")
		selection, err := selectFromInventories(t, "inventory.json")
		require.NoError(t, err)
		require.Equal(t, "run", selection.Commands[0].Decision)
	})
}

func TestSelectAppliesTheInventoryTestManagementSetting(t *testing.T) {
	t.Setenv("DD_TEST_MANAGEMENT_ENABLED", "")
	require.NoError(t, os.Unsetenv("DD_TEST_MANAGEMENT_ENABLED"))
	identity := map[string]string{"DD_TEST_MANAGEMENT_ENABLED": "false"}
	require.NoError(t, withRequestIdentity(identity, true, func() error {
		require.Equal(t, "false", os.Getenv("DD_TEST_MANAGEMENT_ENABLED"))
		return nil
	}))
	_, exists := os.LookupEnv("DD_TEST_MANAGEMENT_ENABLED")
	require.False(t, exists, "the select process environment is restored")

	t.Setenv("DD_TEST_MANAGEMENT_ENABLED", "true")
	require.NoError(t, withRequestIdentity(map[string]string{}, true, func() error {
		_, exists := os.LookupEnv("DD_TEST_MANAGEMENT_ENABLED")
		require.False(t, exists, "an inventory without the setting uses the default")
		return nil
	}))
	require.Equal(t, "true", os.Getenv("DD_TEST_MANAGEMENT_ENABLED"))
}

func TestSelectPathsDoNotDependOnTheSelectWorkingDirectory(t *testing.T) {
	newSkippableBackend(t)
	path, _ := collectFixtureInventory(t)
	inventory := readFixtureInventory(t, path)
	inventory.UnskippableFiles = []string{"tests/test_actual.py"}

	// Select inside another checkout, from a subdirectory named like the inventory's test directory.
	planRepositoryFixture(t)
	require.NoError(t, os.Mkdir("tests", 0755))
	t.Chdir("tests")
	t.Cleanup(utils.ResetCwdSubdirPrefixForTesting)
	utils.ResetCwdSubdirPrefixForTesting()
	writeFixtureInventory(t, "inventory.json", inventory)
	selection, err := selectFromInventories(t, "inventory.json")
	require.NoError(t, err)
	require.Equal(t, "run", selection.Commands[0].Decision)
	require.Equal(t, []string{"tests/test_actual.py"}, selection.Commands[0].RunnableFiles)
}

func TestSelectCombinesInventoriesOfJobs(t *testing.T) {
	newSkippableBackend(t)
	planRepositoryFixture(t)
	planTestSettings(t)
	installCommandCollector(t, "0")
	directory := t.TempDir()
	paths := []string{}
	for _, options := range []Options{{Job: "unit"}, {Job: "integration", EnvHash: "py312"}, {Job: "integration", EnvHash: "py313"}} {
		options.Output = filepath.Join(directory, options.Job+options.EnvHash+".json.gz")
		require.NoError(t, newFixtureSelector(t).Collect(t.Context(), options, io.Discard))
		paths = append(paths, options.Output)
	}
	leaveCheckout(t)
	selection, err := selectFromInventories(t, paths...)
	require.NoError(t, err)
	require.Len(t, selection.Jobs, 2)
	require.Equal(t, "unit", selection.Jobs[0].Name)
	require.Equal(t, []string{"unit"}, selection.Jobs[0].Commands)
	require.Equal(t, "integration", selection.Jobs[1].Name)
	require.Len(t, selection.Jobs[1].Commands, 2, "two inventories of one job are its two commands")
	require.True(t, strings.HasPrefix(selection.Jobs[1].Commands[0], "integration:"))
	require.NotEqual(t, selection.Jobs[1].Commands[0], selection.Jobs[1].Commands[1])
	require.Equal(t, "skip", selection.Jobs[1].Decision)
}

// collectionSummaryWithAFailedFile is what ddtrace's discovery writes next to the tests file when one file fails
// to collect.
const collectionSummaryWithAFailedFile = `{"errors": [{"file": "tests/test_broken.py", "message": "ModuleNotFoundError: No module named 'missing'"}], "collectedFiles": ["tests/test_actual.py"], "staticSkips": []}`

func TestCollectKeepsTheTestsOfTheFilesThatCollected(t *testing.T) {
	// ddtrace exits 2 after writing the tests that collected, and 0 with --continue-on-collection-errors.
	for _, status := range []string{"2", "0"} {
		t.Run("exit "+status, func(t *testing.T) {
			newSkippableBackend(t)
			planRepositoryFixture(t)
			planTestSettings(t)
			options := Options{Job: "unit", EnvHash: "py312", Image: "sha256:image"}
			installCommandCollector(t, "0")
			clean := options
			clean.Output = "clean.json.gz"
			require.NoError(t, newFixtureSelector(t).Collect(t.Context(), clean, io.Discard))

			installCommandCollector(t, status)
			planTestFile(t, "collection-summary.json", collectionSummaryWithAFailedFile)
			failed := options
			failed.Output = "failed.json.gz"
			require.NoError(t, newFixtureSelector(t).Collect(t.Context(), failed, io.Discard))

			cleanInventory, failedInventory := readFixtureInventory(t, "clean.json.gz"), readFixtureInventory(t, "failed.json.gz")
			require.True(t, cleanInventory.Complete)
			require.Nil(t, cleanInventory.CollectionErrors)
			require.False(t, failedInventory.Complete)
			require.NotEmpty(t, failedInventory.Tests)
			require.Equal(t, cleanInventory.Tests, failedInventory.Tests, "the files that collected keep their tests")
			require.Equal(t, cleanInventory.UnskippableFiles, failedInventory.UnskippableFiles)
			require.Equal(t, []InventoryCollectionError{{File: "tests/test_broken.py", Message: "ModuleNotFoundError: No module named 'missing'"}}, failedInventory.CollectionErrors)
			require.Equal(t, []string{"1 file failed to collect: tests/test_broken.py"}, failedInventory.Errors)

			// The environment key is the environment's, whatever the collection found.
			require.Equal(t, cleanInventory.Keys, failedInventory.Keys)
			require.Equal(t, cleanInventory.Inputs, failedInventory.Inputs)
			require.Equal(t, fingerprintKeys(t, options), failedInventory.Keys)
		})
	}
}

func TestCollectStrictDiscoveryFailsOnFilesThatFailedToCollect(t *testing.T) {
	newSkippableBackend(t)
	planRepositoryFixture(t)
	planTestSettings(t)
	installCommandCollector(t, "2")
	planTestFile(t, "collection-summary.json", collectionSummaryWithAFailedFile)
	viper.Set("strict_discovery", true)
	settings.Init()
	err := newFixtureSelector(t).Collect(t.Context(), Options{Output: "inventory.json.gz"}, io.Discard)
	require.ErrorContains(t, err, "1 file failed to collect: tests/test_broken.py")
	require.NoFileExists(t, "inventory.json.gz")
}

func TestCollectionErrorsSummaryNamesTheFirstFiles(t *testing.T) {
	failed := make([]InventoryCollectionError, 0, 7)
	for index := range 7 {
		failed = append(failed, InventoryCollectionError{File: fmt.Sprintf("tests/test_%d.py", index)})
	}
	require.Equal(t, "1 file failed to collect: tests/test_0.py", collectionErrorsSummary(failed[:1]))
	require.Equal(t, "7 files failed to collect: tests/test_0.py, tests/test_1.py, tests/test_2.py, tests/test_3.py, tests/test_4.py and 2 more", collectionErrorsSummary(failed))
}

func TestSelectRunsACommandWhoseFilesFailedToCollect(t *testing.T) {
	for _, status := range []string{"2", "0"} {
		t.Run("exit "+status, func(t *testing.T) {
			newSkippableBackend(t)
			planRepositoryFixture(t)
			planTestSettings(t)
			installCommandCollector(t, "0")
			require.NoError(t, newFixtureSelector(t).Collect(t.Context(), Options{Output: "clean.json.gz"}, io.Discard))
			clean, err := selectFromInventories(t, "clean.json.gz")
			require.NoError(t, err)
			require.Equal(t, "skip", clean.Jobs[0].Decision, "Datadog skips every test the inventory holds")

			installCommandCollector(t, status)
			planTestFile(t, "collection-summary.json", collectionSummaryWithAFailedFile)
			require.NoError(t, newFixtureSelector(t).Collect(t.Context(), Options{Output: "failed.json.gz"}, io.Discard))
			require.NotEmpty(t, readFixtureInventory(t, "failed.json.gz").Tests)
			selection, err := selectFromInventories(t, "failed.json.gz")
			require.NoError(t, err)
			require.Equal(t, "run", selection.Commands[0].Decision)
			require.Contains(t, selection.Commands[0].Reason, "1 file failed to collect: tests/test_broken.py")
			require.Equal(t, "run", selection.Jobs[0].Decision)
		})
	}
}

func TestCollectKeepsNoTestsWhenPytestFailedButNotOnAFile(t *testing.T) {
	for _, scenario := range []struct{ name, summary string }{
		{name: "summary without errors", summary: `{"errors": [], "collectedFiles": ["tests/test_actual.py"], "staticSkips": []}`},
		{name: "corrupt summary", summary: `{"errors": [`},
		{name: "no summary"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			newSkippableBackend(t)
			planRepositoryFixture(t)
			planTestSettings(t)
			installCommandCollector(t, "3")
			if scenario.summary != "" {
				planTestFile(t, "collection-summary.json", scenario.summary)
			}
			require.NoError(t, newFixtureSelector(t).Collect(t.Context(), Options{Output: "inventory.json.gz"}, io.Discard))
			inventory := readFixtureInventory(t, "inventory.json.gz")
			require.False(t, inventory.Complete)
			require.Empty(t, inventory.Tests)
			require.Nil(t, inventory.CollectionErrors)
			require.Nil(t, inventory.CollectedFiles)
			require.Nil(t, inventory.StaticSkips)
			require.Contains(t, inventory.Errors[0], "full discovery failed")
		})
	}
}

// collectionSummaryWithAStaticSkip is what ddtrace's discovery writes when a second file holds only a static skip,
// which it leaves out of the tests.
const collectionSummaryWithAStaticSkip = `{"errors": [], "collectedFiles": ["tests/test_actual.py", "tests/test_skipped.py"], "staticSkips": [{"name": "test_skipped", "suite": "skipped-suite", "module": "actual.module", "parameters": "", "suiteSourceFile": "tests/test_skipped.py", "unskippable": false}]}`

// collectionSummaryWithAFailedFileAndAStaticSkip adds a file that failed to collect to the summary above.
const collectionSummaryWithAFailedFileAndAStaticSkip = `{"errors": [{"file": "tests/test_broken.py", "message": "ModuleNotFoundError: No module named 'missing'"}], "collectedFiles": ["tests/test_actual.py", "tests/test_skipped.py"], "staticSkips": [{"name": "test_skipped", "suite": "skipped-suite", "module": "actual.module", "parameters": "", "suiteSourceFile": "tests/test_skipped.py", "unskippable": false}]}`

func TestCollectRecordsTheCollectedFilesAndStaticSkips(t *testing.T) {
	newSkippableBackend(t)
	planRepositoryFixture(t)
	planTestSettings(t)
	options := Options{Job: "unit", EnvHash: "py312", Image: "sha256:image"}
	collect := func(t *testing.T, output, summary string) Inventory {
		t.Helper()
		installCommandCollector(t, "0")
		if summary != "" {
			planTestFile(t, "collection-summary.json", summary)
		} else {
			require.NoError(t, os.RemoveAll("collection-summary.json"))
		}
		collected := options
		collected.Output = output
		require.NoError(t, newFixtureSelector(t).Collect(t.Context(), collected, io.Discard))
		return readFixtureInventory(t, output)
	}

	// Without a summary, as with a ddtrace that writes none, the fields are left out.
	without := collect(t, "without.json.gz", "")
	require.True(t, without.Complete)
	require.Nil(t, without.CollectedFiles)
	require.Nil(t, without.StaticSkips)
	require.NotContains(t, rawInventoryFields(t, "without.json.gz"), "collected_files")
	require.NotContains(t, rawInventoryFields(t, "without.json.gz"), "static_skips")
	require.NotContains(t, rawInventoryFields(t, "without.json.gz"), "collection_errors")

	with := collect(t, "with.json.gz", collectionSummaryWithAStaticSkip)
	require.True(t, with.Complete)
	require.Equal(t, []string{"tests/test_actual.py", "tests/test_skipped.py"}, with.CollectedFiles)
	require.Equal(t, []testoptimization.Test{{Name: "test_skipped", Suite: "skipped-suite", Module: "actual.module", SuiteSourceFile: "tests/test_skipped.py"}}, with.StaticSkips)
	require.Equal(t, without.Tests, with.Tests, "the static skip stays out of the tests")
	require.Nil(t, with.CollectionErrors)

	// The fields stay out of the keys and the digest.
	require.Equal(t, without.Keys, with.Keys)
	require.Equal(t, fingerprintKeys(t, options), with.Keys)
	require.Equal(t, without.CasesSHA256, with.CasesSHA256)
	require.Equal(t, without.Counts, with.Counts)
	require.Equal(t, without.Inputs, with.Inputs)

	// An empty list says the SDK saw none, and a list it didn't write is left out.
	none := collect(t, "none.json.gz", `{"errors": [], "collectedFiles": ["tests/test_actual.py"], "staticSkips": []}`)
	require.NotNil(t, none.StaticSkips)
	require.Empty(t, none.StaticSkips)
	require.JSONEq(t, `[]`, string(rawInventoryFields(t, "none.json.gz")["static_skips"]))
	unknown := collect(t, "unknown.json.gz", `{"errors": [], "collectedFiles": ["tests/test_actual.py"], "staticSkips": null}`)
	require.Equal(t, []string{"tests/test_actual.py"}, unknown.CollectedFiles)
	require.Nil(t, unknown.StaticSkips)
	require.NotContains(t, rawInventoryFields(t, "unknown.json.gz"), "static_skips")
	require.Equal(t, with.Keys, unknown.Keys)
}

// rawInventoryFields are the top-level fields of the inventory at path, as written.
func rawInventoryFields(t *testing.T, path string) map[string]json.RawMessage {
	t.Helper()
	data, err := readInventoryBytes(path)
	require.NoError(t, err)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &fields))
	return fields
}

func TestSelectDecidesAsBeforeWithTheCollectedFilesAndStaticSkips(t *testing.T) {
	newSkippableBackend(t)
	planRepositoryFixture(t)
	planTestSettings(t)
	installCommandCollector(t, "0")
	require.NoError(t, newFixtureSelector(t).Collect(t.Context(), Options{Output: "without.json.gz"}, io.Discard))
	planTestFile(t, "collection-summary.json", collectionSummaryWithAStaticSkip)
	require.NoError(t, newFixtureSelector(t).Collect(t.Context(), Options{Output: "with.json.gz"}, io.Discard))
	require.NotEmpty(t, readFixtureInventory(t, "with.json.gz").StaticSkips)
	without, err := selectFromInventories(t, "without.json.gz")
	require.NoError(t, err)
	with, err := selectFromInventories(t, "with.json.gz")
	require.NoError(t, err)
	require.Equal(t, "skip", without.Jobs[0].Decision, "Datadog skips every test the inventory holds")
	require.Equal(t, without.Jobs[0].Decision, with.Jobs[0].Decision)
	require.Equal(t, without.Commands[0].Decision, with.Commands[0].Decision)
	require.Equal(t, without.Commands[0].Reason, with.Commands[0].Reason)

	// An incomplete inventory still runs, whatever else it lists.
	installCommandCollector(t, "2")
	planTestFile(t, "collection-summary.json", collectionSummaryWithAFailedFileAndAStaticSkip)
	require.NoError(t, newFixtureSelector(t).Collect(t.Context(), Options{Output: "failed.json.gz"}, io.Discard))
	failed := readFixtureInventory(t, "failed.json.gz")
	require.False(t, failed.Complete)
	require.Equal(t, []string{"tests/test_actual.py", "tests/test_skipped.py"}, failed.CollectedFiles)
	require.NotEmpty(t, failed.StaticSkips)
	require.Equal(t, readFixtureInventory(t, "with.json.gz").Keys, failed.Keys)
	selection, err := selectFromInventories(t, "failed.json.gz")
	require.NoError(t, err)
	require.Equal(t, "run", selection.Commands[0].Decision)
	require.Contains(t, selection.Commands[0].Reason, "1 file failed to collect: tests/test_broken.py")
	require.Equal(t, "run", selection.Jobs[0].Decision)
}

func TestSelectSaysWhenDatadogDidntAnswer(t *testing.T) {
	newSkippableBackend(t)
	path, _ := collectFixtureInventory(t)
	leaveCheckout(t)
	answered := selectWithChangedFiles(t, nil, path)
	require.Equal(t, "skip", answered.Jobs[0].Decision)

	for name, failing := range map[string]string{
		"the settings":        "/api/v2/libraries/tests/services/setting",
		"the skippable tests": "/api/v2/ci/tests/skippable",
	} {
		t.Run(name, func(t *testing.T) {
			// Datadog refuses one request, as it does a rejected key.
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case failing:
					w.WriteHeader(http.StatusForbidden)
					_, _ = w.Write([]byte(`{"errors":["Forbidden"]}`))
				case "/api/v2/libraries/tests/services/setting":
					_, _ = w.Write([]byte(`{"data":{"attributes":{"itr_enabled":true,"tests_skipping":true}}}`))
				default:
					_, _ = w.Write([]byte(`{"data":[]}`))
				}
			}))
			t.Cleanup(server.Close)
			t.Setenv("DD_CIVISIBILITY_AGENTLESS_URL", server.URL)
			selection := selectWithChangedFiles(t, nil, path)
			require.Equal(t, "run", selection.Commands[0].Decision)
			require.Equal(t, "run", selection.Jobs[0].Decision)
			require.True(t, strings.HasPrefix(selection.Commands[0].Reason, "suite planning unavailable: no answer from Datadog: "), selection.Commands[0].Reason)
			require.Contains(t, selection.Commands[0].Reason, strings.TrimPrefix(name, "the "))
		})
	}

	t.Run("an answer that keeps every file runnable", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/api/v2/libraries/tests/services/setting" {
				_, _ = w.Write([]byte(`{"data":{"attributes":{"itr_enabled":true,"tests_skipping":true}}}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":[]}`))
		}))
		t.Cleanup(server.Close)
		t.Setenv("DD_CIVISIBILITY_AGENTLESS_URL", server.URL)
		selection := selectWithChangedFiles(t, nil, path)
		require.Equal(t, "run", selection.Commands[0].Decision)
		require.Equal(t, "runnable suites", selection.Commands[0].Reason)
	})
}

func TestSelectUploadsTheSelectedCommitFromARepositoryAtIt(t *testing.T) {
	backend := newSkippableBackend(t)
	path, sha := collectFixtureInventory(t)
	// The working directory is the fixture's repository, at the inventory's commit.
	uploaded := func(t *testing.T, changed []string) bool {
		t.Helper()
		backend.mu.Lock()
		backend.paths = nil
		backend.mu.Unlock()
		selection := selectWithChangedFiles(t, changed, path)
		require.NotEmpty(t, selection.Jobs)
		return backend.requested(constants.SearchCommitsURLPath)
	}

	t.Run("HEAD is the selected commit", func(t *testing.T) {
		require.True(t, uploaded(t, nil), "select uploads the commit's git metadata before it asks Datadog")
		backend.mu.Lock()
		defer backend.mu.Unlock()
		searched := slices.Index(backend.paths, constants.SearchCommitsURLPath)
		for _, asked := range []string{constants.SettingsURLPath, constants.SkippableTestsURLPath} {
			require.Less(t, searched, slices.Index(backend.paths, asked), "the upload ends before %s", asked)
		}
	})
	t.Run("git never sees the key", func(t *testing.T) {
		realGit, err := exec.LookPath("git")
		require.NoError(t, err)
		bin, log := t.TempDir(), filepath.Join(t.TempDir(), "git-with-key.log")
		script := "#!/bin/sh\n[ -n \"$DD_API_KEY\" ] && echo \"$*\" >> " + log + "\nexec " + realGit + " \"$@\"\n"
		require.NoError(t, os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755))
		t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
		require.True(t, uploaded(t, nil))
		ran, _ := os.ReadFile(log)
		require.Empty(t, string(ran), "git ran with DD_API_KEY")
		require.Equal(t, "fixture", os.Getenv("DD_API_KEY"), "select puts the key back")
	})
	t.Run("the selected commit named in another case", func(t *testing.T) {
		t.Setenv("DD_GIT_COMMIT_SHA", strings.ToUpper(sha))
		require.True(t, uploaded(t, nil))
	})
	t.Run("HEAD is another commit", func(t *testing.T) {
		t.Setenv("DD_GIT_COMMIT_SHA", strings.Repeat("3", 40))
		require.False(t, uploaded(t, []string{}), "this repository can't upload the selected commit")
	})
	t.Run("without a key", func(t *testing.T) {
		t.Setenv("DD_API_KEY", "")
		require.False(t, uploaded(t, nil))
	})
	t.Run("once for every command", func(t *testing.T) {
		other := filepath.Join(t.TempDir(), "integration.json.gz")
		require.NoError(t, newFixtureSelector(t).Collect(t.Context(), Options{Job: "integration", Output: other}, io.Discard))
		backend.mu.Lock()
		backend.paths = nil
		backend.mu.Unlock()
		selection := selectWithChangedFiles(t, nil, path, other)
		require.Len(t, selection.Commands, 2)
		backend.mu.Lock()
		defer backend.mu.Unlock()
		searches := 0
		for _, requested := range backend.paths {
			if strings.HasPrefix(requested, constants.SearchCommitsURLPath) {
				searches++
			}
		}
		require.Equal(t, 1, searches, "the first command uploads the commit both ask about")
	})
	t.Run("outside a repository", func(t *testing.T) {
		leaveCheckout(t)
		require.False(t, uploaded(t, nil))
	})
}
