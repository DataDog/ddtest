package cmd

import (
	"fmt"
	"slices"
	"strings"

	"github.com/DataDog/ddtest/internal/errcode"
	"github.com/DataDog/ddtest/internal/selection"
	"github.com/DataDog/ddtest/internal/settings"
	"github.com/DataDog/ddtest/internal/telemetry"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// selectRootFlags are the root flags that apply to select; the others configure node splitting and running.
var selectRootFlags = []string{"platform", "framework", "command", "test-skipping-mode", "strict-discovery", "runtime-tags"}

func addSelectFlags(cmd *cobra.Command) {
	cmd.Flags().String("ci-provider", "", "CI provider whose test jobs to select (gitlab)")
	cmd.Flags().String("ci-config", "", "Expanded CI configuration inside this repository")
	cmd.Flags().String("output", "", "Write CI command decisions as JSON")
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

// hideOtherRootFlags hides the inherited flags select doesn't use and returns a function that shows them again.
func hideOtherRootFlags(cmd *cobra.Command) func() {
	var hidden []*pflag.Flag
	cmd.InheritedFlags().VisitAll(func(flag *pflag.Flag) {
		if !flag.Hidden && !slices.Contains(selectRootFlags, flag.Name) {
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

func validateSelectArguments(cmd *cobra.Command, args []string) error {
	if selectFlag(cmd, "output") == "" {
		return fmt.Errorf("select requires --output")
	}
	var unsupported []string
	cmd.InheritedFlags().VisitAll(func(flag *pflag.Flag) {
		if flag.Changed && !slices.Contains(selectRootFlags, flag.Name) {
			unsupported = append(unsupported, "--"+flag.Name)
		}
	})
	if len(unsupported) > 0 {
		return fmt.Errorf("select does not use %s", strings.Join(unsupported, ", "))
	}
	if selectFlag(cmd, "ci-provider") != "" || selectFlag(cmd, "ci-config") != "" {
		for _, name := range []string{"ci-provider", "ci-config"} {
			if selectFlag(cmd, name) == "" {
				return fmt.Errorf("CI selection requires --%s", name)
			}
		}
		if settings.GetCommand() != "" {
			return fmt.Errorf("CI selection cannot be combined with --command")
		}
	}
	if len(args) != 0 || settings.GetTestsLocation() != "" || settings.GetTestDiscoveryCache() != "" {
		return fmt.Errorf("select takes test selection from the command arguments")
	}
	if cmd.Flags().Changed("test-skipping-mode") && settings.GetTestSkippingLevel() != settings.TestSkippingLevelSuite {
		return fmt.Errorf("select supports suite level only")
	}
	return nil
}

func runSelection(cmd *cobra.Command, telemetryClient telemetry.Client) error {
	options := selection.Options{Output: selectFlag(cmd, "output"),
		CIProvider: selectFlag(cmd, "ci-provider"), CIConfig: selectFlag(cmd, "ci-config")}
	if options.CIConfig != "" {
		// CI selection discovers each job's environment itself.
		return selection.New(nil, nil, telemetryClient).Select(commandContext(cmd), options, cmd.OutOrStdout())
	}
	p, fw, err := resolveTestEnvironment(errcode.SelectPlatformDetectionFailed, errcode.SelectFrameworkDetectionFailed)
	if err != nil {
		return err
	}
	if cmd.Flags().Changed("test-skipping-mode") {
		options.TestSkippingLevel = settings.GetTestSkippingLevel()
	}
	return selection.New(p, fw, telemetryClient).Select(commandContext(cmd), options, cmd.OutOrStdout())
}
