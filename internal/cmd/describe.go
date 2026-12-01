package cmd

import (
	"fmt"
	"github.com/DataDog/ddtest/internal/onboard"
	"github.com/DataDog/ddtest/internal/platform"
	"github.com/DataDog/ddtest/internal/settings"
	"github.com/spf13/cobra"
)

func newDescribeCommand() *cobra.Command {
	var options onboard.PythonCommandOptions
	var output string
	command := &cobra.Command{
		Use:   "describe [options] [-- command arguments ...]",
		Short: "Discover test commands, candidate suites, and execution identities",
		Long:  "Detects the project platform and exports a command catalog as JSON. Command discovery currently supports Python with pytest. It can probe available runtimes. It does not run tests, contact Datadog, install test environments, or change saved plans.",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) != 0 && cmd.ArgsLenAtDash() != 0 {
				return fmt.Errorf("supply a command override after --")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			selected, err := detectPlatform()
			if err != nil {
				return fmt.Errorf("failed to detect platform: %w", err)
			}
			python, ok := selected.(*platform.Python)
			if !ok {
				return fmt.Errorf("describe does not support platform %q. Supported platforms: python", selected.Name())
			}
			checkout, err := describeCheckout()
			if err != nil {
				return err
			}
			options.Args = args
			if cmd.Flags().Changed("test-skipping-mode") {
				options.TestLevel = settings.GetTestSkippingLevel()
			}
			job, err := onboard.DiscoverPythonCommand(cmd.Context(), python, options, checkout.RepositoryURL)
			if err != nil {
				return err
			}
			catalog := onboard.PythonCICommandCatalog{SchemaVersion: onboard.CommandCatalogSchemaVersion,
				Source: "project", TestLevel: "suite", RepositoryURL: checkout.RepositoryURL, SHA: checkout.CommitSha,
				Jobs: []onboard.PythonCIJob{job}}
			return writeDescription(cmd, output, catalog)
		},
	}
	command.Flags().StringVar(&options.ID, "id", "", "Override the discovered command ID")
	command.Flags().StringArrayVar(&options.Roots, "test-root", nil, "Override discovered test directories (repeatable)")
	command.Flags().StringVar(&options.Interpreter, "python", "", "Override the discovered Python interpreter")
	command.Flags().StringVar(&output, "output", "", "Also write the JSON catalog to this file")
	return command
}
