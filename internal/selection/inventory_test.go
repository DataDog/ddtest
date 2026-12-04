package selection

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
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
	"github.com/DataDog/ddtest/internal/utils"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

// skippableBackend answers like Datadog with the collector fixture's suite skippable, and records the requests.
type skippableBackend struct {
	mu        sync.Mutex
	paths     []string
	skippable []map[string]any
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
			backend.mu.Unlock()
			_, _ = w.Write([]byte(`{"data":[{"type":"suite","attributes":{"suite":"actual-suite","configurations":{"test.bundle":"actual.module"}}}]}`))
		case "/api/v2/ci/ddtest/test_suite_durations":
			_, _ = w.Write([]byte(`{"data":{"attributes":{"test_suites":{"actual.module":{"actual-suite":{"source_file":"tests/test_actual.py"}}}}}}`))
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
	output := filepath.Join(t.TempDir(), "inventory.json")
	require.NoError(t, newFixtureSelector(t).Collect(t.Context(), Options{Output: output}))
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
	err := SelectInventories(t.Context(), paths, "selection.json", &output, telemetry.NoopClient())
	if err != nil {
		return catalogSelection{}, err
	}
	var selection catalogSelection
	require.NoError(t, json.Unmarshal(output.Bytes(), &selection))
	return selection, nil
}

func readFixtureInventory(t *testing.T, path string) Inventory {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var inventory Inventory
	require.NoError(t, json.Unmarshal(data, &inventory))
	return inventory
}

func writeFixtureInventory(t *testing.T, path string, inventory any) {
	t.Helper()
	data, err := json.Marshal(inventory)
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
	require.NoError(t, SelectInventories(t.Context(), []string{inventory}, "selection.json", &fromInventory, telemetry.NoopClient()))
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
	newSkippableBackend(t)
	t.Setenv("DD_API_KEY", "secret-key")
	t.Setenv("DD_TRACE_DEBUG", "true")
	path, sha := collectFixtureInventory(t)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NotContains(t, string(data), "secret-key")
	inventory := readFixtureInventory(t, path)
	require.Equal(t, InventorySchemaVersion, inventory.SchemaVersion)
	require.Equal(t, "ddtest", inventory.Producer.Name)
	require.NotEmpty(t, inventory.Producer.CreatedAt)
	require.Equal(t, "project", inventory.Source)
	require.Equal(t, sha, inventory.Git[constants.GitCommitSHA])
	require.Equal(t, "https://example.com/org/repo.git", inventory.Git[constants.GitRepositoryURL])
	require.Equal(t, "initial", inventory.Git[constants.GitCommitMessage])
	require.Len(t, inventory.Git, len(inventoryGitTags))
	require.Contains(t, inventory.Git, constants.GitTag)
	command := inventory.Jobs[0].Commands[0]
	require.True(t, command.Complete)
	require.Empty(t, command.Errors)
	require.Equal(t, map[string]string{"DD_ENV": "ci", "DD_TEST_MANAGEMENT_ENABLED": "true"}, command.Identity)
	require.Equal(t, "ci", command.Env)
	require.Equal(t, "repo", command.Service)
	require.Equal(t, "suite", command.TestLevel)
	require.Equal(t, []string{"./collector/python", "-m", "pytest", "--maxfail=1", "-c", "alternate.ini", "tests/test_actual.py::actual-test"}, command.Argv)
	require.Equal(t, "actual-suite", command.Tests[0].Suite)
	require.Equal(t, "tests/test_actual.py", command.Tests[0].SuiteSourceFile)
	require.Equal(t, []string{}, command.UnskippableFiles)
	require.Equal(t, "CPython", command.Configurations["runtime.name"])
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
	// The collector records the key each process it runs sees: the runtime probe, then discovery.
	collector, err := os.ReadFile("collector/python")
	require.NoError(t, err)
	recorded := strings.Replace(string(collector), "#!/bin/sh\n", "#!/bin/sh\nprintf '%s\\n' \"${DD_API_KEY-unset}\" >> keys.txt\n", 1)
	require.NoError(t, os.WriteFile("collector/python", []byte(recorded), 0755))
	require.NoError(t, newFixtureSelector(t).Collect(t.Context(), Options{Output: "inventory.json"}))
	keys, err := os.ReadFile("keys.txt")
	require.NoError(t, err)
	require.NotContains(t, string(keys), "secret-key")
	require.Contains(t, string(keys), "unset")
	require.True(t, backend.requested(constants.SearchCommitsURLPath))
	require.Equal(t, "secret-key", os.Getenv("DD_API_KEY"))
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
	require.NoError(t, newFixtureSelector(t).Collect(t.Context(), Options{Output: "inventory.json"}))
	inventory := readFixtureInventory(t, "inventory.json")
	require.False(t, inventory.Jobs[0].Commands[0].Complete)
	require.Contains(t, inventory.Jobs[0].Commands[0].Errors[0], "full discovery failed")

	planTestFile(t, "inventory.json", "existing inventory")
	viper.Set("strict_discovery", true)
	settings.Init()
	require.Error(t, newFixtureSelector(t).Collect(t.Context(), Options{Output: "inventory.json"}))
	saved, err := os.ReadFile("inventory.json")
	require.NoError(t, err)
	require.Equal(t, "existing inventory", string(saved))
	entries, err := os.ReadDir(".")
	require.NoError(t, err)
	for _, entry := range entries {
		require.False(t, strings.HasPrefix(entry.Name(), ".inventory.json."), "temporary inventory left behind: %s", entry.Name())
	}
}

func TestSelectKeepsUnusableInventoryCommandsAtRun(t *testing.T) {
	newSkippableBackend(t)
	path, _ := collectFixtureInventory(t)
	base := readFixtureInventory(t, path)
	leaveCheckout(t)
	for name, change := range map[string]func(*InventoryCommand){
		"incomplete":         func(c *InventoryCommand) { c.Complete = false },
		"errors":             func(c *InventoryCommand) { c.Errors = []string{"collection failed"} },
		"no identity":        func(c *InventoryCommand) { c.Identity = nil },
		"no unskippable":     func(c *InventoryCommand) { c.UnskippableFiles = nil },
		"marked unskippable": func(c *InventoryCommand) { c.UnskippableFiles = []string{"tests/test_actual.py"} },
	} {
		t.Run(name, func(t *testing.T) {
			inventory := readFixtureInventory(t, path)
			unusable := inventory.Jobs[0]
			unusable.Commands = slices.Clone(unusable.Commands)
			unusable.Name, unusable.Commands[0].ID = "unusable", "unusable"
			change(&unusable.Commands[0])
			inventory.Jobs = append(inventory.Jobs, unusable)
			writeFixtureInventory(t, "inventory.json", inventory)
			selection, err := selectFromInventories(t, "inventory.json")
			require.NoError(t, err)
			require.Equal(t, "skip", selection.Commands[0].Decision, "the usable command is still decided")
			require.Equal(t, "run", selection.Commands[1].Decision)
			require.Equal(t, "run", selection.Jobs[1].Decision)
		})
	}

	t.Run("unknown fields", func(t *testing.T) {
		var raw map[string]any
		data, err := json.Marshal(base)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(data, &raw))
		raw["future"] = "value"
		raw["jobs"].([]any)[0].(map[string]any)["commands"].([]any)[0].(map[string]any)["future"] = true
		writeFixtureInventory(t, "inventory.json", raw)
		selection, err := selectFromInventories(t, "inventory.json")
		require.NoError(t, err)
		require.Equal(t, "skip", selection.Commands[0].Decision)
	})

	t.Run("unknown schema version", func(t *testing.T) {
		inventory := base
		inventory.SchemaVersion = InventorySchemaVersion + 1
		writeFixtureInventory(t, "inventory.json", inventory)
		selection, err := selectFromInventories(t, "inventory.json")
		require.NoError(t, err)
		require.Empty(t, selection.Jobs, "an unknown inventory gives its jobs no decision, so they run")
	})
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
			planTestFile(t, "inventory.json", `{"schema_version": 1, "jobs": [`)
			return []string{"inventory.json"}
		},
		"over the size cap": func(t *testing.T) []string {
			original := maxInventoryBytes
			maxInventoryBytes = 16
			t.Cleanup(func() { maxInventoryBytes = original })
			return []string{path}
		},
		"no git": func(t *testing.T) []string {
			return []string{write(t, "inventory.json", func(i *Inventory) { i.Git = nil })}
		},
		"another commit": func(t *testing.T) []string {
			t.Setenv("DD_GIT_COMMIT_SHA", strings.Repeat("1", 40))
			return []string{path}
		},
		"another repository": func(t *testing.T) []string {
			t.Setenv("DD_GIT_REPOSITORY_URL", "https://example.com/org/other.git")
			return []string{path}
		},
		"inventories of different commits": func(t *testing.T) []string {
			other := write(t, "other.json", func(i *Inventory) {
				i.Git[constants.GitCommitSHA] = strings.Repeat("2", 40)
				i.Jobs[0].Name, i.Jobs[0].Commands[0].ID = "other", "other"
			})
			return []string{path, other}
		},
		"parent path": func(t *testing.T) []string {
			return []string{write(t, "inventory.json", func(i *Inventory) { i.Jobs[0].Commands[0].Tests[0].SuiteSourceFile = "../outside.py" })}
		},
		"absolute path": func(t *testing.T) []string {
			return []string{write(t, "inventory.json", func(i *Inventory) { i.Jobs[0].Commands[0].UnskippableFiles = []string{"/etc/passwd"} })}
		},
		"duplicate command ids": func(t *testing.T) []string {
			return []string{write(t, "inventory.json", func(i *Inventory) {
				job := i.Jobs[0]
				job.Name = "other"
				job.Commands = slices.Clone(job.Commands)
				i.Jobs = append(i.Jobs, job)
			})}
		},
		"a job in two files": func(t *testing.T) []string {
			other := write(t, "other.json", func(i *Inventory) { i.Jobs[0].Commands[0].ID = "other" })
			return []string{path, other}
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
		_, err := selectFromInventories(t, path)
		require.NoError(t, err)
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
		inventory.Jobs[0].Commands[0].Identity["DD_CIVISIBILITY_ITR_ENABLED"] = "false"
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
	inventory.Jobs[0].Commands[0].UnskippableFiles = []string{"tests/test_actual.py"}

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

func TestSelectCombinesInventoriesOfNamedJobs(t *testing.T) {
	newSkippableBackend(t)
	planRepositoryFixture(t)
	planTestSettings(t)
	installCommandCollector(t, "0")
	directory := t.TempDir()
	paths := []string{}
	for _, job := range []string{"unit", "integration"} {
		output := filepath.Join(directory, job+".json")
		require.NoError(t, newFixtureSelector(t).Collect(t.Context(), Options{Output: output, Job: job}))
		paths = append(paths, output)
	}
	leaveCheckout(t)
	selection, err := selectFromInventories(t, paths...)
	require.NoError(t, err)
	require.Len(t, selection.Jobs, 2)
	require.Equal(t, "unit", selection.Jobs[0].Name)
	require.Equal(t, []string{"unit"}, selection.Jobs[0].Commands)
	require.Equal(t, "integration", selection.Commands[1].ID)
}
