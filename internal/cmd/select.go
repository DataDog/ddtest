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
	cmd.Flags().String("commands", "", "Collect and decide the commands that a JSON commands file lists for each CI job, instead of the project's test command")
	cmd.Flags().String("changed-files", "", "With --inventory: a file listing the paths changed between the inventories' commits and the selected commit, one per line, such as git diff --name-only --no-renames writes (-z output works too); a change that can affect collection keeps an earlier commit's inventory from skipping, and so does leaving the flag out")
	showOnlyCollectionRootFlags(cmd)
}

func addCollectFlags(cmd *cobra.Command) {
	cmd.Flags().String("output", "", "Write the collected test commands as an inventory JSON file")
	cmd.Flags().String("commands", "", "Collect the commands that a JSON commands file lists for each CI job, instead of the project's test command; requires --output-dir")
	cmd.Flags().String("output-dir", "", "With --commands: write one inventory per command to this directory, as <id>.json.gz")
	addCollectionInputFlags(cmd)
}

func addFingerprintFlags(cmd *cobra.Command) {
	cmd.Flags().String("commands", "", "Fingerprint the commands that a JSON commands file lists for each CI job, instead of the project's test command")
	addCollectionInputFlags(cmd)
}

// addCollectionInputFlags adds the flags that name a collected command's job and environment, which collect and
// fingerprint both record in the inventory's keys.
func addCollectionInputFlags(cmd *cobra.Command) {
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

// validateCommandsArguments rejects the collection flags a commands file replaces: the command, its test selection,
// and, for collect, the job and environment hash, which each listed command carries.
func validateCommandsArguments(cmd *cobra.Command, args []string, replaced ...string) error {
	if len(args) != 0 || settings.GetTestsLocation() != "" {
		return fmt.Errorf("%s --commands takes each command's tests from its argv, so drop the test patterns", cmd.Name())
	}
	var conflicting []string
	for _, name := range append([]string{"command"}, replaced...) {
		if flag := cmd.Flags().Lookup(name); flag != nil && flag.Changed {
			conflicting = append(conflicting, "--"+name)
		}
	}
	if len(conflicting) > 0 {
		return fmt.Errorf("%s --commands takes every command from the file, so drop %s", cmd.Name(), strings.Join(conflicting, ", "))
	}
	return validateCollectionArguments(cmd, args)
}

func validateSelectArguments(cmd *cobra.Command, args []string) error {
	if selectFlag(cmd, "output") == "" {
		return fmt.Errorf("select requires --output")
	}
	if selectFlag(cmd, "commands") != "" {
		if len(selectInventories(cmd)) > 0 {
			return fmt.Errorf("select takes --commands or --inventory, not both")
		}
		if cmd.Flags().Changed("changed-files") {
			return fmt.Errorf("select --changed-files requires --inventory")
		}
		return validateCommandsArguments(cmd, args)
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
	if selectFlag(cmd, "commands") != "" {
		if selectFlag(cmd, "output-dir") == "" {
			return fmt.Errorf("collect --commands requires --output-dir")
		}
		return validateCommandsArguments(cmd, args, "output", "job", "env-hash")
	}
	if cmd.Flags().Changed("output-dir") {
		return fmt.Errorf("collect --output-dir requires --commands")
	}
	if selectFlag(cmd, "output") == "" {
		return fmt.Errorf("collect requires --output")
	}
	return validateCollectionInputArguments(cmd, args)
}

func validateFingerprintArguments(cmd *cobra.Command, args []string) error {
	if selectFlag(cmd, "commands") != "" {
		return validateCommandsArguments(cmd, args, "job", "env-hash")
	}
	return validateCollectionInputArguments(cmd, args)
}

func validateCollectionInputArguments(cmd *cobra.Command, args []string) error {
	if cmd.Flags().Changed("job") && strings.TrimSpace(selectFlag(cmd, "job")) == "" {
		return fmt.Errorf("%s --job requires a name", cmd.Name())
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
	selector := selection.New(p, fw, telemetryClient)
	if file := selectFlag(cmd, "commands"); file != "" {
		commands, err := selection.ReadCommands(file)
		if err != nil {
			return err
		}
		return selector.SelectCommands(commandContext(cmd), collectionOptions(cmd), commands, cmd.OutOrStdout())
	}
	return selector.Select(commandContext(cmd), collectionOptions(cmd), cmd.OutOrStdout())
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
	options, err := collectionInputOptions(cmd)
	if err != nil {
		return err
	}
	selector := selection.New(p, fw, telemetry.NoopClient())
	if file := selectFlag(cmd, "commands"); file != "" {
		commands, err := selection.ReadCommands(file)
		if err != nil {
			return err
		}
		return selector.CollectCommands(commandContext(cmd), options, commands, selectFlag(cmd, "output-dir"), cmd.OutOrStdout())
	}
	return selector.Collect(commandContext(cmd), options, cmd.OutOrStdout())
}

// runFingerprint prints the keys collect would print for the same command and environment, without collecting its
// tests. It writes no file and sends nothing to Datadog.
func runFingerprint(cmd *cobra.Command) error {
	if err := os.Setenv("DD_INSTRUMENTATION_TELEMETRY_ENABLED", "false"); err != nil {
		return err
	}
	p, fw, err := resolveTestEnvironment(errcode.FingerprintPlatformDetectionFailed, errcode.FingerprintFrameworkDetectionFailed)
	if err != nil {
		return err
	}
	options, err := collectionInputOptions(cmd)
	if err != nil {
		return err
	}
	selector := selection.New(p, fw, telemetry.NoopClient())
	if file := selectFlag(cmd, "commands"); file != "" {
		commands, err := selection.ReadCommands(file)
		if err != nil {
			return err
		}
		return selector.FingerprintCommands(commandContext(cmd), options, commands, cmd.OutOrStdout())
	}
	return selector.Fingerprint(commandContext(cmd), options, cmd.OutOrStdout())
}

// collectionInputOptions are the options of collect and fingerprint, which compute the same keys from them.
func collectionInputOptions(cmd *cobra.Command) (selection.Options, error) {
	options := collectionOptions(cmd)
	options.Job = selectFlag(cmd, "job")
	options.EnvHash = selectFlag(cmd, "env-hash")
	options.Image = selectFlag(cmd, "image")
	var err error
	options.LockFiles, err = cmd.Flags().GetStringArray("lock-file")
	return options, err
}
