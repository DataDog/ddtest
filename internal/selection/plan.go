package selection

import (
	"fmt"
	"log/slog"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/DataDog/ddtest/internal/constants"
	"github.com/DataDog/ddtest/internal/environment"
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
	collected := planner.CollectedTests{Tests: []testoptimization.Test{}, TestSkippingLevel: level}
	seen, unskippable, commits := map[testoptimization.Test]bool{}, map[string]bool{}, map[string]bool{}
	for _, inventory := range inventories {
		// The job's commands may collect the same test; ddtest run runs each file once.
		for _, test := range inventory.Tests {
			if !seen[test] {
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
	return collected, nil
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
