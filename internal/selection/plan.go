package selection

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/DataDog/ddtest/internal/constants"
	"github.com/DataDog/ddtest/internal/environment"
	"github.com/DataDog/ddtest/internal/errcode"
	"github.com/DataDog/ddtest/internal/planner"
	"github.com/DataDog/ddtest/internal/settings"
	"github.com/DataDog/ddtest/internal/testoptimization"
	"github.com/DataDog/ddtest/internal/utils"
)

// PlanOptions configures planning a job from the inventories of its commands.
type PlanOptions struct {
	// Inventories are the inventory files that collect wrote for the job's commands.
	Inventories []string
	// Framework is the framework the plan runs, which the inventories must have collected.
	Framework string
	// TestSkippingLevel is an explicit skipping level, which must be the inventories', or empty to use theirs.
	TestSkippingLevel settings.TestSkippingLevel
	// ChangedFiles is a file that lists the paths changed between the inventories' commits and the checkout's, as
	// select takes it, or empty when the changes are unknown.
	ChangedFiles string
}

// PlanningTests reads the inventories of one job's commands, in the job's checkout, as the tests ddtest plan splits
// instead of discovering them. An inventory of an earlier commit is valid: its tests may take other times now,
// which only makes the split uneven. An inventory that can't be planned from is an error, never a reason to
// discover the tests: select would keep its command at run, and the caller plans without it.
func PlanningTests(options PlanOptions) (planner.CollectedTests, error) {
	if prefix := utils.CwdSubdirPrefix(); prefix != "" {
		return planner.CollectedTests{}, fmt.Errorf("plan --inventory runs at the repository root, where collect ran, not in %s", prefix)
	}
	if len(options.Inventories) == 0 {
		return planner.CollectedTests{}, fmt.Errorf("planning from inventories requires an inventory")
	}
	inventories := make([]Inventory, 0, len(options.Inventories))
	for _, path := range options.Inventories {
		inventory, err := readInventory(path)
		if err != nil {
			return planner.CollectedTests{}, err
		}
		if reason := inventory.usableReason(); reason != "" {
			return planner.CollectedTests{}, fmt.Errorf("inventory %s can't be planned from: %s", path, reason)
		}
		if inventory.Datadog.Framework != options.Framework {
			return planner.CollectedTests{}, fmt.Errorf("inventory %s collected %s, but the plan runs %s", path, inventory.Datadog.Framework, options.Framework)
		}
		inventories = append(inventories, inventory)
	}
	if err := checkInventoryCommands(inventories); err != nil {
		return planner.CollectedTests{}, err
	}
	first := inventories[0]
	for _, inventory := range inventories {
		if inventory.Identity.Job != first.Identity.Job {
			return planner.CollectedTests{}, fmt.Errorf("plan splits one job, but the inventories name jobs %q and %q", first.Identity.Job, inventory.Identity.Job)
		}
	}
	checkout := environment.GetCITags()
	if repository := repositoryName(checkout[constants.GitRepositoryURL]); repository != first.Identity.Repo {
		return planner.CollectedTests{}, fmt.Errorf("inventories are for repository %q, but this checkout is %q", first.Identity.Repo, repository)
	}
	level, err := inventoriesTestSkippingLevel(inventories, options.TestSkippingLevel)
	if err != nil {
		return planner.CollectedTests{}, err
	}
	changed, err := readChangedFiles(options.ChangedFiles)
	if err != nil {
		return planner.CollectedTests{}, err
	}
	edited, deleted, err := staleInventoryChanges(inventories, changed, checkout[constants.GitCommitSHA])
	if err != nil {
		return planner.CollectedTests{}, errcode.WithCode(errcode.PlanInventoryStale, err)
	}
	collected := planner.CollectedTests{Tests: []testoptimization.Test{}, TestSkippingLevel: level}
	seen, unskippable, commits := map[testoptimization.Test]bool{}, map[string]bool{}, map[string]bool{}
	for file := range edited {
		unskippable[file] = true
	}
	for _, inventory := range inventories {
		// The job's commands may collect the same test; ddtest run runs each file once.
		for _, test := range inventory.Tests {
			if !seen[test] && !deleted[test.SuiteSourceFile] {
				seen[test] = true
				collected.Tests = append(collected.Tests, test)
			}
		}
		for _, file := range inventory.UnskippableFiles {
			unskippable[file] = true
		}
		commits[strings.ToLower(inventory.Identity.Commit)] = true
	}
	// An empty list says collection checked and found no marker; nil would say it didn't check.
	collected.UnskippableFiles = append([]string{}, slices.Sorted(maps.Keys(unskippable))...)
	for _, file := range candidateTestFiles(collected.Tests) {
		if _, err := os.Stat(file); err != nil {
			return planner.CollectedTests{}, fmt.Errorf("inventory lists %s, which this checkout doesn't have; collect the job again: %w", file, err)
		}
	}
	slog.Info("Planning from inventories instead of discovering tests", "job", first.Identity.Job,
		"inventoryCommits", slices.Sorted(maps.Keys(commits)), "commit", checkout[constants.GitCommitSHA],
		"tests", len(collected.Tests), "testSkippingLevel", level)
	if len(commits) > 1 || !commits[strings.ToLower(checkout[constants.GitCommitSHA])] {
		slog.Info("An inventory is for another commit; its tests are planned with this commit's durations, so the split can be uneven")
	}
	if len(edited) > 0 || len(deleted) > 0 {
		slog.Info("Planning an inventory older than its changed test files: edited files run in full, deleted ones are left out",
			"edited", slices.Sorted(maps.Keys(edited)), "deleted", slices.Sorted(maps.Keys(deleted)))
	}
	return collected, nil
}

// staleInventoryChanges reads the paths changed since the commits of the inventories that are for another commit
// than the checkout's, as select reads them to mark an inventory stale, and tells which of the inventories' test
// files the changes edited and which they deleted. An edited file can hold tests the inventory doesn't list, so it
// runs in full, and a deleted file's tests are gone. It fails when a change can make the inventory's tests wrong
// some other way: a change to what the command collects, such as a conftest.py, or a file the inventory has no
// tests in that can hold some now. Only a new collection can list those.
func staleInventoryChanges(inventories []Inventory, changed []string, commit string) (edited, deleted map[string]bool, err error) {
	edited, deleted = map[string]bool{}, map[string]bool{}
	if changed == nil {
		return edited, deleted, nil
	}
	for _, inventory := range inventories {
		if strings.EqualFold(inventory.Identity.Commit, commit) {
			continue
		}
		stale := func(reason string) error {
			return fmt.Errorf("inventory is for commit %s, and %s; collect the job again", inventory.Identity.Commit, reason)
		}
		if inventory.Identity.Interpreter != "" {
			return nil, nil, stale("a command that names its interpreter can read files that change what it collects")
		}
		changes := newCollectionChanges(inventory, true)
		files := candidateTestFiles(inventory.Tests)
		for _, path := range changed {
			if changes.collection(path) {
				return nil, nil, stale(path + " changed since, which can change the collected tests")
			}
			// Only a file that is gone is deleted. One this checkout can't stat, such as behind a directory it can't
			// read, stays in the plan for the existence check to report, or, when the inventory has no tests in it,
			// counts as holding tests.
			_, statErr := os.Stat(path)
			gone := errors.Is(statErr, fs.ErrNotExist)
			switch {
			case slices.Contains(files, path) && statErr == nil:
				edited[path] = true
			case slices.Contains(files, path) && gone:
				deleted[path] = true
			case slices.Contains(files, path):
			case !gone && changes.mayHoldTests(path) && (statErr != nil || heldTests(changes, path)):
				return nil, nil, stale(path + " changed since, and it can hold tests the inventory doesn't list")
			}
		}
	}
	return edited, deleted, nil
}

// heldTests reports whether path, which the inventory has no tests in, can hold tests now: a test file by the
// framework's default names, or a file with doctests, which pytest finds only where a >>> prompt is. A file that
// can't be read counts.
func heldTests(changes collectionChanges, path string) bool {
	if changes.isDefaultTestFile(path) {
		return true
	}
	content, err := os.ReadFile(path)
	return err != nil || strings.Contains(string(content), ">>>")
}

// inventoriesTestSkippingLevel is the level the job's workers skip at, which every inventory must record alike. An
// inventory that records none was collected when selection supported suite level only.
func inventoriesTestSkippingLevel(inventories []Inventory, explicit settings.TestSkippingLevel) (settings.TestSkippingLevel, error) {
	levels := map[settings.TestSkippingLevel]bool{}
	for _, inventory := range inventories {
		level := settings.TestSkippingLevel(inventory.Datadog.TestLevel)
		if level == "" {
			level = settings.TestSkippingLevelSuite
		}
		if level != settings.TestSkippingLevelSuite && level != settings.TestSkippingLevelTest {
			return "", fmt.Errorf("job %q: unsupported test level %q", inventory.Identity.Job, inventory.Datadog.TestLevel)
		}
		levels[level] = true
	}
	if len(levels) > 1 {
		return "", fmt.Errorf("the job's inventories record different test levels: %v", slices.Sorted(maps.Keys(levels)))
	}
	level := slices.Collect(maps.Keys(levels))[0]
	if explicit != "" && explicit != level {
		return "", fmt.Errorf("--test-skipping-mode %s differs from the test level %s the inventories record for the job's workers", explicit, level)
	}
	return level, nil
}
