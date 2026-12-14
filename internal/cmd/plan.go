package cmd

import (
	"fmt"
	"strings"

	"github.com/DataDog/ddtest/internal/settings"
	"github.com/spf13/cobra"
)

// discoveryRootFlags are the root flags that choose or run test discovery, which plan --inventory replaces.
var discoveryRootFlags = []string{"command", "vitest-config", "tests-location", "tests-exclude-pattern", "test-discovery-cache", "force-full-test-discovery", "strict-discovery"}

func addPlanFlags(cmd *cobra.Command) {
	cmd.Flags().StringArray("inventory", nil, "Plan from an inventory that ddtest collect wrote for the job's command, instead of discovering the tests (repeat for each of the job's commands)")
	cmd.Flags().String("changed-files", "", "With --inventory: a file listing the paths changed between the inventories' commits and the checkout's commit, as select --changed-files takes it; an earlier commit's inventory then plans its edited test files in full and leaves out its deleted ones, and fails with plan_inventory_stale on a change only a new collection can plan")
}

func planInventories(cmd *cobra.Command) []string {
	inventories, _ := cmd.Flags().GetStringArray("inventory")
	return inventories
}

// validatePlanArguments takes test patterns, or with --inventory rejects them and the discovery flags: the
// inventory lists the tests its command collected.
func validatePlanArguments(cmd *cobra.Command, args []string) error {
	if len(planInventories(cmd)) == 0 {
		if cmd.Flags().Changed("changed-files") {
			return fmt.Errorf("plan --changed-files requires --inventory")
		}
		return usePositionalTestPatterns(cmd, args)
	}
	conflicting := append([]string{}, args...)
	for _, name := range discoveryRootFlags {
		if flag := cmd.Flags().Lookup(name); flag != nil && flag.Changed {
			conflicting = append(conflicting, "--"+name)
		}
	}
	if len(conflicting) == 0 && settings.GetTestsLocation() != "" {
		conflicting = append(conflicting, "the tests location setting")
	}
	if len(conflicting) == 0 && settings.GetTestsExcludePattern() != "" {
		conflicting = append(conflicting, "the tests exclude pattern setting")
	}
	if len(conflicting) > 0 {
		return fmt.Errorf("plan --inventory plans the tests the inventory collected; it does not discover them, so drop %s", strings.Join(conflicting, ", "))
	}
	return nil
}
