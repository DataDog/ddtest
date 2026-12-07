package cmd

import (
	"bytes"
	"errors"
	"testing"

	"github.com/DataDog/ddtest/internal/errcode"
	"github.com/DataDog/ddtest/internal/framework"
	"github.com/DataDog/ddtest/internal/platform"
	"github.com/DataDog/ddtest/internal/selection"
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
	for _, args := range [][]string{{"--output", "selection.json", "tests"}} {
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

func collectTestCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "collect", Args: validateCollectArguments, RunE: func(cmd *cobra.Command, _ []string) error {
		return runCollection(cmd)
	}}
	addCollectFlags(cmd)
	return cmd
}

func TestSelectFromInventoriesRejectsCollectionInputs(t *testing.T) {
	for _, args := range [][]string{
		{"--inventory", "inventory.json", "--output", "selection.json", "--command", "pytest"},
		{"--inventory", "inventory.json", "--output", "selection.json", "--runtime-tags", "{}"},
		{"--inventory", "inventory.json", "--output", "selection.json", "tests"},
		{"--inventory", "inventory.json"},
		{"--output", "selection.json", "--changed-files", "changed.txt"},
	} {
		root := &cobra.Command{Use: "ddtest"}
		root.PersistentFlags().String("command", "", "")
		root.PersistentFlags().String("runtime-tags", "", "")
		root.AddCommand(selectTestCommand())
		root.SetArgs(append([]string{"select"}, args...))
		root.SilenceUsage, root.SilenceErrors = true, true
		require.Error(t, root.Execute(), args)
	}
}

func TestSelectFromInventoriesNeedsNoCheckout(t *testing.T) {
	t.Chdir(t.TempDir())
	cmd := &cobra.Command{Use: "select"}
	addSelectFlags(cmd)
	require.NoError(t, cmd.ParseFlags([]string{"--inventory", "inventory.json", "--output", "selection.json"}))
	require.NoError(t, runPersistentPreRun(cmd, nil))
	require.ErrorContains(t, runSelection(cmd, telemetry.NoopClient()), "inventory.json")
}

func TestCollectRequiresOutputAndRejectsNodeSplittingFlags(t *testing.T) {
	command := collectTestCommand()
	command.SetArgs([]string{})
	command.SilenceUsage, command.SilenceErrors = true, true
	require.ErrorContains(t, command.Execute(), "collect requires --output")

	root := &cobra.Command{Use: "ddtest"}
	root.PersistentFlags().Int("ci-node", -1, "")
	root.AddCommand(collectTestCommand())
	root.SetArgs([]string{"collect", "--ci-node", "1", "--output", "inventory.json"})
	root.SilenceUsage, root.SilenceErrors = true, true
	require.ErrorContains(t, root.Execute(), "collect does not use --ci-node")
	command = collectTestCommand()
	command.SetArgs([]string{"--output", "inventory.json", "--job", " "})
	command.SilenceUsage, command.SilenceErrors = true, true
	require.ErrorContains(t, command.Execute(), "collect --job requires a name")
	require.NotNil(t, collectCmd.Flags().Lookup("job"))
	require.Nil(t, selectCmd.Flags().Lookup("job"))
	require.NotNil(t, collectCmd.Flags().Lookup("output"))
	require.Nil(t, collectCmd.Flags().Lookup("inventory"))
}

func TestCommandsFileArguments(t *testing.T) {
	newRoot := func(sub *cobra.Command) *cobra.Command {
		root := &cobra.Command{Use: "ddtest"}
		root.PersistentFlags().String("command", "", "")
		root.PersistentFlags().String("runtime-tags", "", "")
		root.AddCommand(sub)
		return root
	}
	for _, tc := range []struct {
		command func() *cobra.Command
		args    []string
		message string
	}{
		{selectTestCommand, []string{"select", "--commands", "c.json", "--inventory", "i.json", "--output", "s.json"}, "not both"},
		{selectTestCommand, []string{"select", "--commands", "c.json", "--command", "pytest", "--output", "s.json"}, "drop --command"},
		{selectTestCommand, []string{"select", "--commands", "c.json", "--output", "s.json", "tests"}, "test patterns"},
		{selectTestCommand, []string{"select", "--commands", "c.json", "--changed-files", "x.txt", "--output", "s.json"}, "requires --inventory"},
		{collectTestCommand, []string{"collect", "--commands", "c.json"}, "requires --output-dir"},
		{collectTestCommand, []string{"collect", "--output-dir", "out"}, "requires --commands"},
		{collectTestCommand, []string{"collect", "--commands", "c.json", "--output-dir", "out", "--job", "unit"}, "drop --job"},
		{collectTestCommand, []string{"collect", "--commands", "c.json", "--output-dir", "out", "--output", "x.json.gz"}, "drop --output"},
	} {
		root := newRoot(tc.command())
		root.SetArgs(tc.args)
		root.SilenceUsage, root.SilenceErrors = true, true
		require.ErrorContains(t, root.Execute(), tc.message, tc.args)
	}
	root := newRoot(selectTestCommand())
	root.SetArgs([]string{"select", "--commands", "missing.json", "--runtime-tags", "{}", "--output", "s.json"})
	root.SilenceUsage, root.SilenceErrors = true, true
	err := root.Execute()
	require.Error(t, err)
	require.NotContains(t, err.Error(), "drop", "--runtime-tags still applies to every listed command")
}

func TestCollectionAcceptsBothTestSkippingLevels(t *testing.T) {
	for _, level := range []settings.TestSkippingLevel{settings.TestSkippingLevelSuite, settings.TestSkippingLevelTest} {
		for _, name := range []string{"select", "collect"} {
			t.Run(name+" "+level.String(), func(t *testing.T) {
				viper.Set("test_skipping_mode", level)
				settings.Init()
				t.Cleanup(func() { viper.Reset(); settings.Init() })
				var options selection.Options
				sub := &cobra.Command{Use: name, Args: validateSelectArguments, RunE: func(cmd *cobra.Command, _ []string) error {
					options = collectionOptions(cmd)
					return nil
				}}
				if name == "collect" {
					sub.Args = validateCollectArguments
					addCollectFlags(sub)
				} else {
					addSelectFlags(sub)
				}
				root := &cobra.Command{Use: "ddtest"}
				root.PersistentFlags().String("test-skipping-mode", "test", "")
				root.AddCommand(sub)
				root.SetArgs([]string{name, "--test-skipping-mode", level.String(), "--output", "out.json"})
				root.SilenceUsage, root.SilenceErrors = true, true
				require.NoError(t, root.Execute())
				require.Equal(t, level, options.TestSkippingLevel)
			})
		}
	}
}

func fingerprintTestCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "fingerprint", Args: validateFingerprintArguments, RunE: func(cmd *cobra.Command, _ []string) error {
		return nil
	}}
	addFingerprintFlags(cmd)
	return cmd
}

func TestFingerprintArguments(t *testing.T) {
	newRoot := func() *cobra.Command {
		root := &cobra.Command{Use: "ddtest"}
		root.PersistentFlags().String("command", "", "")
		root.PersistentFlags().String("runtime-tags", "", "")
		root.PersistentFlags().Int("ci-node", -1, "")
		root.AddCommand(fingerprintTestCommand())
		root.SilenceUsage, root.SilenceErrors = true, true
		return root
	}
	for _, tc := range []struct {
		args    []string
		message string
	}{
		{[]string{"fingerprint", "--output", "inventory.json.gz"}, "unknown flag: --output"},
		{[]string{"fingerprint", "--output-dir", "inventories"}, "unknown flag: --output-dir"},
		{[]string{"fingerprint", "--ci-node", "1"}, "fingerprint does not use --ci-node"},
		{[]string{"fingerprint", "tests"}, "takes test selection from the command arguments"},
		{[]string{"fingerprint", "--job", " "}, "fingerprint --job requires a name"},
		{[]string{"fingerprint", "--commands", "c.json", "--job", "unit"}, "drop --job"},
		{[]string{"fingerprint", "--commands", "c.json", "--env-hash", "py312"}, "drop --env-hash"},
		{[]string{"fingerprint", "--commands", "c.json", "--command", "pytest"}, "drop --command"},
		{[]string{"fingerprint", "--commands", "c.json", "tests"}, "test patterns"},
	} {
		root := newRoot()
		root.SetArgs(tc.args)
		require.ErrorContains(t, root.Execute(), tc.message, tc.args)
	}
	for _, args := range [][]string{
		{"fingerprint"},
		{"fingerprint", "--job", "unit", "--env-hash", "py312", "--lock-file", "uv.lock", "--image", "sha256:image", "--command", "pytest", "--runtime-tags", "{}"},
		{"fingerprint", "--commands", "c.json", "--lock-file", "uv.lock", "--image", "sha256:image", "--runtime-tags", "{}"},
	} {
		root := newRoot()
		root.SetArgs(args)
		require.NoError(t, root.Execute(), args)
	}
	for _, name := range []string{"commands", "job", "env-hash", "lock-file", "image"} {
		require.NotNil(t, fingerprintCmd.Flags().Lookup(name), name)
	}
	require.Nil(t, fingerprintCmd.Flags().Lookup("output"))
}

func TestFingerprintOptionsMatchCollect(t *testing.T) {
	args := []string{"--job", "unit", "--env-hash", "py312", "--lock-file", "uv.lock", "--lock-file", "requirements.txt", "--image", "sha256:image"}
	options := func(cmd *cobra.Command) selection.Options {
		require.NoError(t, cmd.ParseFlags(args))
		parsed, err := collectionInputOptions(cmd)
		require.NoError(t, err)
		return parsed
	}
	fingerprint := options(fingerprintTestCommand())
	require.Equal(t, selection.Options{Job: "unit", EnvHash: "py312", LockFiles: []string{"uv.lock", "requirements.txt"}, Image: "sha256:image"}, fingerprint)
	require.Equal(t, fingerprint, options(collectTestCommand()))
}
