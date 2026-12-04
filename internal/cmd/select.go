package cmd

import (
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/DataDog/ddtest/internal/errcode"
	"github.com/DataDog/ddtest/internal/selection"
	"github.com/DataDog/ddtest/internal/settings"
	"github.com/DataDog/ddtest/internal/telemetry"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// collectionRootFlags are the root flags that apply to collection, in collect and select; the others configure
// node splitting and running.
var collectionRootFlags = []string{"platform", "framework", "command", "test-skipping-mode", "strict-discovery", "runtime-tags"}

func addSelectFlags(cmd *cobra.Command) {
	cmd.Flags().String("output", "", "Write CI command decisions as JSON")
	cmd.Flags().StringArray("inventory", nil, "Decide from an inventory that ddtest collect wrote, instead of collecting (repeat for inventories collected in different places)")
	cmd.Flags().String("changed-files", "", "With --inventory: a file listing the paths changed between the inventories' commits and the selected commit, one per line, such as git diff --name-only --no-renames writes (-z output works too); a change that can affect collection keeps an earlier commit's inventory from skipping")
	showOnlyCollectionRootFlags(cmd)
}

func addCollectFlags(cmd *cobra.Command) {
	cmd.Flags().String("output", "", "Write the collected test commands as an inventory JSON file")
	cmd.Flags().String("job", "", "Name of the collected CI job and its command in the inventory and the selection (default: the framework name); give each collection that select reads together its own name")
	cmd.Flags().String("env-hash", "", "Environment hash of the CI job, such as a test matrix runner computes, recorded in the inventory's identity")
	cmd.Flags().StringArray("lock-file", nil, "Lock file the job installs from (repeatable; default: the platform's lock files at the repository root)")
	cmd.Flags().String("image", "", "Digest of the image the job runs in (default: CI_JOB_IMAGE when set)")
	showOnlyCollectionRootFlags(cmd)
}

// showOnlyCollectionRootFlags makes help and usage list only the root flags that apply to collection.
func showOnlyCollectionRootFlags(cmd *cobra.Command) {
	// The root's help and usage functions render the command they are given.
	cmd.SetHelpFunc(func(c *cobra.Command, args []string) {
		defer hideOtherRootFlags(c)()
		if c.HasParent() {
			c.Parent().HelpFunc()(c, args)
		}
	})
	cmd.SetUsageFunc(func(c *cobra.Command) error {
		defer hideOtherRootFlags(c)()
		if c.HasParent() {
			return c.Parent().UsageFunc()(c)
		}
		return nil
	})
}

// hideOtherRootFlags hides the inherited flags collection doesn't use and returns a function that shows them again.
func hideOtherRootFlags(cmd *cobra.Command) func() {
	var hidden []*pflag.Flag
	cmd.InheritedFlags().VisitAll(func(flag *pflag.Flag) {
		if !flag.Hidden && !slices.Contains(collectionRootFlags, flag.Name) {
			flag.Hidden = true
			hidden = append(hidden, flag)
		}
	})
	return func() {
		for _, flag := range hidden {
			flag.Hidden = false
		}
	}
}

func selectFlag(cmd *cobra.Command, name string) string {
	value, _ := cmd.Flags().GetString(name)
	return value
}

func selectInventories(cmd *cobra.Command) []string {
	inventories, _ := cmd.Flags().GetStringArray("inventory")
	return inventories
}

func validateSelectArguments(cmd *cobra.Command, args []string) error {
	if selectFlag(cmd, "output") == "" {
		return fmt.Errorf("select requires --output")
	}
	if len(selectInventories(cmd)) == 0 && cmd.Flags().Changed("changed-files") {
		return fmt.Errorf("select --changed-files requires --inventory")
	}
	if len(selectInventories(cmd)) > 0 {
		var collection []string
		cmd.InheritedFlags().VisitAll(func(flag *pflag.Flag) {
			if flag.Changed {
				collection = append(collection, "--"+flag.Name)
			}
		})
		if len(collection) > 0 || len(args) != 0 || settings.GetTestsLocation() != "" {
			return fmt.Errorf("select --inventory decides from the inventory; it does not collect, so drop %s", strings.Join(append(collection, args...), ", "))
		}
		return nil
	}
	return validateCollectionArguments(cmd, args)
}

func validateCollectArguments(cmd *cobra.Command, args []string) error {
	if selectFlag(cmd, "output") == "" {
		return fmt.Errorf("collect requires --output")
	}
	if cmd.Flags().Changed("job") && strings.TrimSpace(selectFlag(cmd, "job")) == "" {
		return fmt.Errorf("collect --job requires a name")
	}
	return validateCollectionArguments(cmd, args)
}

func validateCollectionArguments(cmd *cobra.Command, args []string) error {
	var unsupported []string
	cmd.InheritedFlags().VisitAll(func(flag *pflag.Flag) {
		if flag.Changed && !slices.Contains(collectionRootFlags, flag.Name) {
			unsupported = append(unsupported, "--"+flag.Name)
		}
	})
	if len(unsupported) > 0 {
		return fmt.Errorf("%s does not use %s", cmd.Name(), strings.Join(unsupported, ", "))
	}
	if len(args) != 0 || settings.GetTestsLocation() != "" || settings.GetTestDiscoveryCache() != "" {
		return fmt.Errorf("%s takes test selection from the command arguments", cmd.Name())
	}
	if cmd.Flags().Changed("test-skipping-mode") && settings.GetTestSkippingLevel() != settings.TestSkippingLevelSuite {
		return fmt.Errorf("%s supports suite level only", cmd.Name())
	}
	return nil
}

func collectionOptions(cmd *cobra.Command) selection.Options {
	options := selection.Options{Output: selectFlag(cmd, "output")}
	if cmd.Flags().Changed("test-skipping-mode") {
		options.TestSkippingLevel = settings.GetTestSkippingLevel()
	}
	return options
}

func runSelection(cmd *cobra.Command, telemetryClient telemetry.Client) error {
	if inventories := selectInventories(cmd); len(inventories) > 0 {
		options := selection.InventoryOptions{Inventories: inventories, Output: selectFlag(cmd, "output"), ChangedFiles: selectFlag(cmd, "changed-files")}
		return selection.SelectInventories(commandContext(cmd), options, cmd.OutOrStdout(), telemetryClient)
	}
	p, fw, err := resolveTestEnvironment(errcode.SelectPlatformDetectionFailed, errcode.SelectFrameworkDetectionFailed)
	if err != nil {
		return err
	}
	return selection.New(p, fw, telemetryClient).Select(commandContext(cmd), collectionOptions(cmd), cmd.OutOrStdout())
}

// runCollection writes the project's inventory. Collection sends Datadog only the checkout's git metadata, and only
// with an API key; the tracer inside the collected command sends nothing.
func runCollection(cmd *cobra.Command) error {
	if err := os.Setenv("DD_INSTRUMENTATION_TELEMETRY_ENABLED", "false"); err != nil {
		return err
	}
	p, fw, err := resolveTestEnvironment(errcode.CollectPlatformDetectionFailed, errcode.CollectFrameworkDetectionFailed)
	if err != nil {
		return err
	}
	options := collectionOptions(cmd)
	options.Job = selectFlag(cmd, "job")
	options.EnvHash = selectFlag(cmd, "env-hash")
	options.Image = selectFlag(cmd, "image")
	if options.LockFiles, err = cmd.Flags().GetStringArray("lock-file"); err != nil {
		return err
	}
	return selection.New(p, fw, telemetry.NoopClient()).Collect(commandContext(cmd), options, cmd.OutOrStdout())
}
