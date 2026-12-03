package selection

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/DataDog/ddtest/internal/constants"
	"github.com/DataDog/ddtest/internal/git"
	"github.com/DataDog/ddtest/internal/testoptimization"
)

// InventorySchemaVersion is the inventory format this ddtest writes and reads. A reader treats another version as
// no inventory. A new optional field may join the format without a new version only if ignoring it makes the reader
// run more tests.
const InventorySchemaVersion = 1

// maxInventoryBytes bounds the size of an inventory file select reads.
var maxInventoryBytes int64 = 256 << 20

// inventoryIdentityVariables are the collection environment's variables that change what Datadog answers or which
// suites may skip. Only these reach an inventory, so no other variable, and no secret, is written.
var inventoryIdentityVariables = []string{
	"DD_SERVICE", "DD_ENV", "_CI_DD_ENV", "DD_TAGS", "_CI_DD_TAGS",
	"DD_TEST_OPTIMIZATION_RUNNER_RUNTIME_TAGS", "DD_TEST_OPTIMIZATION_RUNTIME_TAGS",
	"DD_CIVISIBILITY_ITR_ENABLED", "_DD_CIVISIBILITY_ITR_PREVENT_TEST_SKIPPING", "_DD_CIVISIBILITY_ITR_SUITE_MODE",
	"DD_TEST_MANAGEMENT_ENABLED",
}

// inventoryGitTags are the git values the selection's Datadog requests send. The tag stands in for the branch on a
// detached checkout.
var inventoryGitTags = []string{
	constants.GitRepositoryURL, constants.GitCommitSHA, constants.GitBranch, constants.GitTag, constants.GitCommitMessage,
	constants.GitHeadCommit, constants.GitHeadMessage,
}

// Inventory is what one collection found: the checkout's git values and the test commands of each job, with the
// tests each command runs. select decides from inventories without the checkout.
type Inventory struct {
	SchemaVersion int               `json:"schema_version"`
	Producer      InventoryProducer `json:"producer"`
	Source        string            `json:"source"`
	Git           map[string]string `json:"git"`
	Jobs          []InventoryJob    `json:"jobs"`
}

// InventoryProducer names the ddtest that wrote an inventory, and when.
type InventoryProducer struct {
	Name      string `json:"name"`
	Version   string `json:"version"`
	CreatedAt string `json:"created_at"`
}

// InventoryJob is a unit the caller runs or skips as a whole.
type InventoryJob struct {
	Name       string             `json:"name"`
	Unresolved []string           `json:"unresolved"`
	Commands   []InventoryCommand `json:"commands"`
}

// InventoryCommand is one test command as its workers run it. Service, Env and TestLevel are the identity the
// workers report; Identity holds the allowlisted variables of the collection environment.
type InventoryCommand struct {
	ID               string                  `json:"id"`
	Argv             []string                `json:"argv"`
	Cwd              string                  `json:"cwd"`
	Framework        string                  `json:"framework"`
	Service          string                  `json:"service"`
	Env              string                  `json:"env"`
	TestLevel        string                  `json:"test_level"`
	Identity         map[string]string       `json:"identity"`
	Configurations   map[string]string       `json:"configurations"`
	Complete         bool                    `json:"complete"`
	Errors           []string                `json:"errors"`
	UnskippableFiles []string                `json:"unskippable_files"`
	Tests            []testoptimization.Test `json:"tests"`
}

// usableReason reports why select can't decide a command from its inventory entry; it then stays at run.
func (c InventoryCommand) usableReason() string {
	switch {
	case len(c.Errors) > 0:
		return strings.Join(c.Errors, "; ")
	case !c.Complete:
		return "incomplete inventory"
	case c.Identity == nil:
		return "inventory has no identity"
	case c.UnskippableFiles == nil:
		return "inventory has no unskippable files"
	}
	return ""
}

// writeInventory writes inventory to output through a temporary file, so readers see all of it or nothing, and a
// failure leaves an existing file unchanged.
func writeInventory(output string, inventory Inventory) error {
	data, err := json.MarshalIndent(inventory, "", "  ")
	if err != nil {
		return err
	}
	directory := filepath.Dir(output)
	if err := os.MkdirAll(directory, 0755); err != nil {
		return err
	}
	file, err := os.CreateTemp(directory, "."+filepath.Base(output)+".*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(file.Name()) }()
	if _, err := file.Write(append(data, '\n')); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Chmod(0644); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(file.Name(), output)
}

// errUnknownInventoryVersion marks an inventory this ddtest can't read, which counts as no inventory.
var errUnknownInventoryVersion = errors.New("unknown inventory schema version")

// readInventory reads one inventory file. Repository code produced it, so a file that doesn't decode, is too large
// or names a path outside the repository is an error.
func readInventory(path string) (Inventory, error) {
	file, err := os.Open(path)
	if err != nil {
		return Inventory{}, err
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, maxInventoryBytes+1))
	if err != nil {
		return Inventory{}, err
	}
	if int64(len(data)) > maxInventoryBytes {
		return Inventory{}, fmt.Errorf("inventory %s is larger than %d bytes", path, maxInventoryBytes)
	}
	var version struct {
		SchemaVersion json.RawMessage `json:"schema_version"`
	}
	if err := json.Unmarshal(data, &version); err != nil {
		return Inventory{}, fmt.Errorf("decode inventory %s: %w", path, err)
	}
	if string(version.SchemaVersion) != fmt.Sprint(InventorySchemaVersion) {
		return Inventory{}, fmt.Errorf("%w in %s: %s", errUnknownInventoryVersion, path, version.SchemaVersion)
	}
	var inventory Inventory
	if err := json.Unmarshal(data, &inventory); err != nil {
		return Inventory{}, fmt.Errorf("decode inventory %s: %w", path, err)
	}
	if err := inventory.validate(); err != nil {
		return Inventory{}, fmt.Errorf("inventory %s: %w", path, err)
	}
	return inventory, nil
}

func (inventory Inventory) validate() error {
	if inventory.Git[constants.GitRepositoryURL] == "" || inventory.Git[constants.GitCommitSHA] == "" {
		return fmt.Errorf("no git repository URL and commit SHA")
	}
	for _, job := range inventory.Jobs {
		for _, command := range job.Commands {
			for _, test := range command.Tests {
				if !localPath(test.SuiteSourceFile) {
					return fmt.Errorf("command %q names a test file outside the repository: %q", command.ID, test.SuiteSourceFile)
				}
			}
			for _, file := range command.UnskippableFiles {
				if !localPath(file) {
					return fmt.Errorf("command %q names an unskippable file outside the repository: %q", command.ID, file)
				}
			}
		}
	}
	return nil
}

// localPath reports whether path stays inside the repository. Collection writes slash-separated relative paths.
func localPath(path string) bool {
	return path == "" || (filepath.IsLocal(path) && !strings.Contains(path, `\`) && !slices.Contains(strings.Split(path, "/"), ".."))
}

// readInventories reads the inventories select decides from. An inventory of an unknown version is no inventory:
// its jobs get no decision.
func readInventories(paths []string) ([]Inventory, error) {
	inventories := []Inventory{}
	for _, path := range paths {
		inventory, err := readInventory(path)
		if errors.Is(err, errUnknownInventoryVersion) {
			slog.Warn("Ignoring inventory; its jobs get no decision", "error", err)
			continue
		}
		if err != nil {
			return nil, err
		}
		inventories = append(inventories, inventory)
	}
	return inventories, nil
}

// checkInventories requires each job in one inventory only, unique command IDs, and the same repository and commit
// in every inventory, which the process's DD_GIT_* values must match when set.
func checkInventories(inventories []Inventory) error {
	jobs, commands := map[string]bool{}, map[string]bool{}
	for _, inventory := range inventories {
		for _, key := range []string{constants.GitRepositoryURL, constants.GitCommitSHA} {
			if value := inventory.Git[key]; value != inventories[0].Git[key] {
				return fmt.Errorf("inventories name different %s values: %q and %q", key, inventories[0].Git[key], value)
			}
		}
		for _, job := range inventory.Jobs {
			if jobs[job.Name] {
				return fmt.Errorf("job %q is in more than one inventory", job.Name)
			}
			jobs[job.Name] = true
			for _, command := range job.Commands {
				if commands[command.ID] {
					return fmt.Errorf("duplicate command identity %q", command.ID)
				}
				commands[command.ID] = true
			}
		}
	}
	if len(inventories) == 0 {
		return nil
	}
	for key, variable := range map[string]string{constants.GitRepositoryURL: "DD_GIT_REPOSITORY_URL", constants.GitCommitSHA: "DD_GIT_COMMIT_SHA"} {
		expected := git.FilterSensitiveInfo(strings.TrimSpace(os.Getenv(variable)))
		if expected != "" && !strings.EqualFold(expected, inventories[0].Git[key]) {
			return fmt.Errorf("inventory %s %q differs from %s %q", key, inventories[0].Git[key], variable, expected)
		}
	}
	return nil
}
