package selection

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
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

// maxInventoryBytes bounds the decompressed size of an inventory file select reads.
var maxInventoryBytes int64 = 256 << 20

// inventoryIdentityVariables are the collection environment's variables that change what Datadog answers or which
// suites may skip. Their raw values reach the inventory's datadog block, so select can ask Datadog as the workers
// would; every other variable is recorded as a hash only.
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

// Inventory is what one collection of one test command in one environment found. Identity and Inputs name the
// command and its environment; the keys hash them, so an inventory can be found again for the same environment on
// another commit. Datadog holds the raw values select's Datadog requests need, and Tests the collected tests.
type Inventory struct {
	SchemaVersion    int                     `json:"schema_version"`
	Identity         InventoryIdentity       `json:"identity"`
	Inputs           InventoryInputs         `json:"inputs"`
	Producer         InventoryProducer       `json:"producer"`
	Datadog          InventoryDatadog        `json:"datadog"`
	Keys             InventoryKeys           `json:"keys"`
	Complete         bool                    `json:"complete"`
	Errors           []string                `json:"errors"`
	Tests            []testoptimization.Test `json:"tests"`
	UnskippableFiles []string                `json:"unskippable_files"`
	Counts           InventoryCounts         `json:"counts"`
	CasesSHA256      string                  `json:"cases_sha256"`
	// CommandID is the caller's name for the command, from a commands file. The keys don't cover it: two commands
	// that differ only in their names are the same command.
	CommandID string `json:"command_id,omitempty"`
	// CollectionErrors are the files that failed to collect, each with the framework's message, from the SDK's
	// collection summary. Tests then holds the tests of the other files, and Errors makes the inventory incomplete,
	// so select still runs the command; a planner may read the tests. The keys and the digest don't cover it.
	CollectionErrors []InventoryCollectionError `json:"collection_errors,omitempty"`
	// CollectedFiles are the files the framework collected at least one test from, relative to the repository root
	// and sorted, including files whose tests are all skipped or deselected, which Tests leaves out. Left out when
	// the SDK wrote no collection summary, and empty when it collected nothing.
	CollectedFiles []string `json:"collected_files,omitzero"`
	// StaticSkips are the tests the SDK's discovery leaves out of Tests because they are skipped whatever runs, in
	// Tests' records. Left out when the SDK wrote no collection summary, and empty when there are none. Select
	// doesn't read them or CollectedFiles; like CollectionErrors, the keys and the digest don't cover them.
	StaticSkips []testoptimization.Test `json:"static_skips,omitzero"`
}

// InventoryCollectionError is a file that failed to collect, relative to the repository root, and the framework's
// message for it.
type InventoryCollectionError struct {
	File    string `json:"file"`
	Message string `json:"message"`
}

// InventoryIdentity is the command as CI runs it: the repository, the commit, the CI job and its environment hash,
// the unchanged command line and the framework configuration file it reads.
type InventoryIdentity struct {
	Repo    string   `json:"repo"`
	Commit  string   `json:"commit"`
	Job     string   `json:"job"`
	EnvHash string   `json:"env_hash"`
	Argv    []string `json:"argv"`
	Cwd     string   `json:"cwd"`
	// ConfigFile is the framework configuration file the command reads. Its JSON name stays pytest_config, since the
	// keys hash it.
	ConfigFile InventoryFileDigest `json:"pytest_config"`
	// Interpreter is the interpreter the command runs, when the caller names it, or empty.
	Interpreter string `json:"interpreter,omitempty"`
}

// InventoryFileDigest names a file and the sha256 of its bytes. Both are empty when there is no file.
type InventoryFileDigest struct {
	File   string `json:"file"`
	SHA256 string `json:"sha256"`
}

// InventoryInputs is the environment the collection ran in. Env holds every variable as its name and the sha256 of
// its value, except the per-run CI variables in EnvExcluded and the secrets and producer-set variables in
// EnvSetByProducer.
type InventoryInputs struct {
	LockFiles        []string          `json:"lock_files"`
	LockSHA256       string            `json:"lock_sha256"`
	VenvSHA256       string            `json:"venv_sha256"`
	Image            string            `json:"image"`
	Configurations   map[string]string `json:"configurations"`
	Plugins          map[string]string `json:"plugins"`
	Env              map[string]string `json:"env"`
	EnvExcluded      []string          `json:"env_excluded"`
	EnvSetByProducer []string          `json:"env_set_by_producer"`
}

// InventoryProducer names the ddtest that wrote an inventory, and when.
type InventoryProducer struct {
	Name      string `json:"name"`
	Version   string `json:"version"`
	CreatedAt string `json:"created_at"`
}

// InventoryDatadog holds what select sends Datadog for the command: the identity its workers report, the raw
// values of the allowlisted variables, and the checkout's git values. The keys cover the same values through the
// hashes in Inputs.Env, so it is outside them.
type InventoryDatadog struct {
	Framework string            `json:"framework"`
	Service   string            `json:"service"`
	Env       string            `json:"env"`
	TestLevel string            `json:"test_level"`
	Variables map[string]string `json:"variables"`
	Git       map[string]string `json:"git"`
}

// InventoryKeys are the inventory's keys. Environment is the sha256 of the canonical JSON of the identity without
// the commit and of the inputs; it matches for the same command and environment on any commit. Exact adds the
// commit.
type InventoryKeys struct {
	Environment string `json:"environment"`
	Exact       string `json:"exact"`
}

// InventoryCounts counts the collected test files and tests.
type InventoryCounts struct {
	Files int `json:"files"`
	Cases int `json:"cases"`
}

// seal computes the inventory's counts, digest and keys from its contents.
func (inventory *Inventory) seal() error {
	keys, err := inventory.computeKeys()
	if err != nil {
		return err
	}
	digest, err := inventory.computeCasesSHA256()
	if err != nil {
		return err
	}
	inventory.Keys, inventory.Counts, inventory.CasesSHA256 = keys, inventory.computeCounts(), digest
	return nil
}

func (inventory Inventory) computeKeys() (InventoryKeys, error) {
	identity, err := toObject(inventory.Identity)
	if err != nil {
		return InventoryKeys{}, err
	}
	delete(identity, "commit")
	environment, err := canonicalSHA256(map[string]any{"identity": identity, "inputs": inventory.Inputs})
	if err != nil {
		return InventoryKeys{}, err
	}
	exact, err := canonicalSHA256(map[string]any{"environment": environment, "commit": inventory.Identity.Commit})
	if err != nil {
		return InventoryKeys{}, err
	}
	return InventoryKeys{Environment: environment, Exact: exact}, nil
}

func (inventory Inventory) computeCasesSHA256() (string, error) {
	return canonicalSHA256(map[string]any{"tests": inventory.Tests, "unskippable_files": inventory.UnskippableFiles})
}

func (inventory Inventory) computeCounts() InventoryCounts {
	return InventoryCounts{Files: len(candidateTestFiles(inventory.Tests)), Cases: len(inventory.Tests)}
}

func toObject(v any) (map[string]any, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	object := map[string]any{}
	return object, decoder.Decode(&object)
}

// usableReason reports why select can't decide from the inventory; its command then stays at run. Keys or a
// digest that differ from the contents mean the file was changed, or has fields this ddtest doesn't know.
func (inventory Inventory) usableReason() string {
	switch {
	case len(inventory.Errors) > 0:
		// A listed error keeps the command runnable even when its text is empty.
		if reason := strings.Join(inventory.Errors, "; "); strings.TrimSpace(reason) != "" {
			return reason
		}
		return "inventory records collection errors"
	case !inventory.Complete:
		return "incomplete inventory"
	case inventory.Datadog.Variables == nil:
		return "inventory has no identity"
	case inventory.UnskippableFiles == nil:
		return "inventory has no unskippable files"
	}
	if keys, err := inventory.computeKeys(); err != nil || keys != inventory.Keys {
		return "inventory keys do not match its identity and inputs"
	}
	if digest, err := inventory.computeCasesSHA256(); err != nil || digest != inventory.CasesSHA256 || inventory.computeCounts() != inventory.Counts {
		return "inventory tests do not match their digest"
	}
	return ""
}

// writeInventory writes inventory to output as gzipped JSON through a temporary file, so readers see all of it or
// nothing, and a failure leaves an existing file unchanged.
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
	compressed := gzip.NewWriter(file)
	if _, err := compressed.Write(append(data, '\n')); err != nil {
		_ = file.Close()
		return err
	}
	if err := compressed.Close(); err != nil {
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

// readInventory reads one inventory file, gzipped or not. Repository code produced it, so a file that doesn't
// decode, is too large or names a path outside the repository is an error.
func readInventory(path string) (Inventory, error) {
	data, err := readInventoryBytes(path)
	if err != nil {
		return Inventory{}, err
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

// readInventoryBytes reads the decompressed contents of an inventory file, up to maxInventoryBytes.
func readInventoryBytes(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	buffered := bufio.NewReader(file)
	var reader io.Reader = buffered
	if magic, err := buffered.Peek(2); err == nil && magic[0] == 0x1f && magic[1] == 0x8b {
		decompressed, err := gzip.NewReader(buffered)
		if err != nil {
			return nil, fmt.Errorf("decompress inventory %s: %w", path, err)
		}
		defer func() { _ = decompressed.Close() }()
		reader = decompressed
	}
	data, err := io.ReadAll(io.LimitReader(reader, maxInventoryBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read inventory %s: %w", path, err)
	}
	if int64(len(data)) > maxInventoryBytes {
		return nil, fmt.Errorf("inventory %s is larger than %d bytes", path, maxInventoryBytes)
	}
	return data, nil
}

func (inventory Inventory) validate() error {
	if inventory.Identity.Repo == "" || inventory.Identity.Commit == "" {
		return fmt.Errorf("no repository and commit")
	}
	if inventory.Datadog.Git[constants.GitRepositoryURL] == "" || inventory.Datadog.Git[constants.GitCommitSHA] == "" {
		return fmt.Errorf("no git repository URL and commit SHA")
	}
	if !strings.EqualFold(inventory.Datadog.Git[constants.GitCommitSHA], inventory.Identity.Commit) {
		return fmt.Errorf("git commit SHA %q differs from the identity's commit %q", inventory.Datadog.Git[constants.GitCommitSHA], inventory.Identity.Commit)
	}
	if repository := repositoryName(inventory.Datadog.Git[constants.GitRepositoryURL]); repository != inventory.Identity.Repo {
		return fmt.Errorf("git repository %q differs from the identity's repository %q", repository, inventory.Identity.Repo)
	}
	for _, test := range inventory.Tests {
		if !localPath(test.SuiteSourceFile) {
			return fmt.Errorf("job %q names a test file outside the repository: %q", inventory.Identity.Job, test.SuiteSourceFile)
		}
	}
	for _, file := range inventory.UnskippableFiles {
		if !localPath(file) {
			return fmt.Errorf("job %q names an unskippable file outside the repository: %q", inventory.Identity.Job, file)
		}
	}
	return nil
}

// localPath reports whether path stays inside the repository. Collection writes slash-separated relative paths.
func localPath(path string) bool {
	return path == "" || (filepath.IsLocal(path) && !strings.Contains(path, `\`) && !slices.Contains(strings.Split(path, "/"), ".."))
}

// readInventories reads the inventories select decides from. An inventory of an unknown version can't be decided
// from, but its job may have other commands that can, so its job is returned in unknownJobs and runs. When its job
// can't be read either, any job may have a command select can't see, so no inventory is returned and no job gets a
// decision.
func readInventories(paths []string) (inventories []Inventory, unknownJobs []string, err error) {
	inventories = []Inventory{}
	for _, path := range paths {
		inventory, err := readInventory(path)
		if errors.Is(err, errUnknownInventoryVersion) {
			job := unknownInventoryJob(path)
			if job == "" {
				slog.Warn("Inventory of an unknown schema version names no job; no job gets a decision", "error", err)
				return []Inventory{}, nil, nil
			}
			slog.Warn("Inventory of an unknown schema version; its job runs", "job", job, "error", err)
			unknownJobs = append(unknownJobs, job)
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		inventories = append(inventories, inventory)
	}
	return inventories, unknownJobs, nil
}

// unknownInventoryJob reads identity.job from an inventory of an unknown version, or returns "".
func unknownInventoryJob(path string) string {
	data, err := readInventoryBytes(path)
	if err != nil {
		return ""
	}
	var named struct {
		Identity struct {
			Job string `json:"job"`
		} `json:"identity"`
	}
	if json.Unmarshal(data, &named) != nil {
		return ""
	}
	return named.Identity.Job
}

// checkInventoryCommands checks that the inventories name one repository and never the same command twice.
func checkInventoryCommands(inventories []Inventory) error {
	exact := map[string]bool{}
	for _, inventory := range inventories {
		if inventory.Identity.Repo != inventories[0].Identity.Repo {
			return fmt.Errorf("inventories name different repositories: %q and %q", inventories[0].Identity.Repo, inventory.Identity.Repo)
		}
		// The stored keys may be missing or stale, and a newer ddtest's keys cover fields this one drops, so an
		// inventory is the same command as another only when both its contents and its stored keys say so, and the
		// caller didn't name the two differently.
		keys, err := inventory.computeKeys()
		if err != nil {
			return fmt.Errorf("job %q: compute the inventory's keys: %w", inventory.Identity.Job, err)
		}
		identity := keys.Exact + "/" + inventory.Keys.Exact + "/" + inventory.CommandID
		if exact[identity] {
			return fmt.Errorf("job %q: the same command is in more than one inventory", inventory.Identity.Job)
		}
		exact[identity] = true
	}
	return nil
}

// selectionCommit checks that the inventories name one repository and never the same command twice, and returns
// the commit select decides for: DD_GIT_COMMIT_SHA when set, otherwise the one commit the inventories name. An
// earlier commit's inventory is valid; whether it can skip is up to the changed files. The process's
// DD_GIT_REPOSITORY_URL must match the inventories' repository when set.
func selectionCommit(inventories []Inventory) (string, error) {
	if len(inventories) == 0 {
		return strings.TrimSpace(os.Getenv("DD_GIT_COMMIT_SHA")), nil
	}
	if err := checkInventoryCommands(inventories); err != nil {
		return "", err
	}
	first := inventories[0]
	commits := map[string]bool{}
	for _, inventory := range inventories {
		commits[strings.ToLower(inventory.Identity.Commit)] = true
	}
	expected := git.FilterSensitiveInfo(strings.TrimSpace(os.Getenv("DD_GIT_REPOSITORY_URL")))
	if repositoryURL := first.Datadog.Git[constants.GitRepositoryURL]; expected != "" && !strings.EqualFold(expected, repositoryURL) {
		return "", fmt.Errorf("inventory %s %q differs from DD_GIT_REPOSITORY_URL %q", constants.GitRepositoryURL, repositoryURL, expected)
	}
	if commit := strings.ToLower(strings.TrimSpace(os.Getenv("DD_GIT_COMMIT_SHA"))); commit != "" {
		return commit, nil
	}
	if len(commits) > 1 {
		return "", fmt.Errorf("inventories name different commits: %v; set DD_GIT_COMMIT_SHA to the commit to select for", slices.Sorted(maps.Keys(commits)))
	}
	return strings.ToLower(first.Identity.Commit), nil
}
