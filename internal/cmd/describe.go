package cmd

import (
	"fmt"
	"github.com/DataDog/ddtest/internal/onboard"
	"github.com/DataDog/ddtest/internal/settings"
	"github.com/spf13/cobra"
)

func newDescribeCommand() *cobra.Command {
	var options onboard.PythonCommandOptions
	var output string
	command := &cobra.Command{
		Use:   "describe [options] [-- pytest arguments ...]",
		Short: "Discover test commands, candidate suites, and execution identities",
		Long:  "Inspects a Python project and exports a command catalog as JSON. Available Python interpreters can be probed. It does not run tests, contact Datadog, install test environments, or change saved plans.",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) != 0 && cmd.ArgsLenAtDash() != 0 {
				return fmt.Errorf("supply a command override after --")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			checkout, err := describeCheckout()
			if err != nil {
				return err
			}
			options.Args = args
			if cmd.Flags().Changed("test-skipping-mode") {
				options.TestLevel = settings.GetTestSkippingLevel()
			}
			job, err := onboard.DiscoverPythonCommand(cmd.Context(), options, checkout.RepositoryURL)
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
