package cmd

import (
	"bytes"
	"errors"
	"testing"

	"github.com/DataDog/ddtest/internal/errcode"
	"github.com/DataDog/ddtest/internal/framework"
	"github.com/DataDog/ddtest/internal/platform"
	"github.com/DataDog/ddtest/internal/settings"
	"github.com/DataDog/ddtest/internal/telemetry"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

func selectTestCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "select", Args: validateSelectArguments, RunE: func(cmd *cobra.Command, _ []string) error {
		return runSelection(cmd, telemetry.NoopClient())
	}}
	addSelectFlags(cmd)
	return cmd
}

func TestSelectRejectsDescriptionInputs(t *testing.T) {
	for _, args := range [][]string{{"--commands", "commands.json", "--output", "selection.json"}, {"--output", "selection.json", "tests"}} {
		cmd := selectTestCommand()
		cmd.SetArgs(args)
		require.Error(t, cmd.Execute())
	}
}

func TestSelectRejectsNodeSplittingFlags(t *testing.T) {
	root := &cobra.Command{Use: "ddtest"}
	root.PersistentFlags().Int("ci-node", -1, "")
	root.PersistentFlags().String("command", "", "")
	selectCommand := selectTestCommand()
	root.AddCommand(selectCommand)
	root.SetArgs([]string{"select", "--ci-node", "1", "--output", "selection.json"})
	root.SilenceUsage, root.SilenceErrors = true, true
	require.ErrorContains(t, root.Execute(), "select does not use --ci-node")
	require.False(t, root.PersistentFlags().Lookup("ci-node").Hidden)

	var usage bytes.Buffer
	selectCommand.SetOut(&usage)
	selectCommand.SetErr(&usage)
	require.NoError(t, selectCommand.Usage())
	require.Contains(t, usage.String(), "--command")
	require.NotContains(t, usage.String(), "--ci-node")
	selectCommand.SetOut(nil)
	selectCommand.SetErr(nil)

	var help bytes.Buffer
	root.SetOut(&help)
	root.SetArgs([]string{"select", "--help"})
	require.NoError(t, root.Execute())
	require.Contains(t, help.String(), "--command")
	require.NotContains(t, help.String(), "--ci-node")
	require.False(t, root.PersistentFlags().Lookup("ci-node").Hidden)
}

func TestPlanNoLongerWritesSelections(t *testing.T) {
	require.Nil(t, planCmd.Flags().Lookup("output"))
	require.NotNil(t, selectCmd.Flags().Lookup("output"))
}

func TestSelectRejectsSelectionErrorsBeforeCollecting(t *testing.T) {
	for _, stage := range []string{"platform", "framework"} {
		t.Run(stage, func(t *testing.T) {
			original := detectPlatform
			t.Cleanup(func() { detectPlatform = original })
			failure := errors.New("selection failed")
			p := &selectionPlatform{framework: framework.NewJest(platform.NewJavaScript())}
			detectPlatform = func() (platform.Platform, error) {
				if stage == "platform" {
					return nil, failure
				}
				return p, nil
			}
			code := errcode.SelectPlatformDetectionFailed
			if stage == "framework" {
				p.frameworkErr = failure
				code = errcode.SelectFrameworkDetectionFailed
			}
			command := selectTestCommand()
			command.SetArgs([]string{"--output", "selection.json"})
			command.SilenceUsage, command.SilenceErrors = true, true
			err := command.Execute()
			require.ErrorIs(t, err, failure)
			require.Equal(t, code, errcode.CodeOf(err))
		})
	}
}

func TestSelectRejectsIncompleteOrMixedCIFlags(t *testing.T) {
	for _, args := range [][]string{
		{"--ci-provider", "gitlab"},
		{"--ci-config", "ci.yml"},
		{"--ci-provider", "gitlab", "--ci-config", "ci.yml", "--command", "pytest"},
		{"--ci-provider", "gitlab", "--ci-config", "ci.yml", "--output", "selection.json", "tests"},
		{"--commands", "old.json", "--output", "selection.json"},
	} {
		command := selectTestCommand()
		command.SetArgs(args)
		require.Error(t, command.Execute(), args)
	}
}

func TestSelectRejectsIncompleteOrMixedCIArguments(t *testing.T) {
	viper.Reset()
	settings.Init()
	t.Cleanup(func() { viper.Reset(); settings.Init() })
	for _, args := range [][]string{
		{"--ci-provider", "gitlab"},

		{"--ci-provider", "gitlab", "--ci-config", "generated.yml", "--command-environments", "env.json", "--output", "selection.json", "tests"},
	} {
		command := selectTestCommand()
		command.SetArgs(args)
		require.Error(t, command.Execute())
	}
}
