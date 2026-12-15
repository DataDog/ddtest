package cmd

import (
	"context"
	"os"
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

// planTestRoot is a root command with the root flags plan reads, and a plan command that records the options it
// would plan with.
func planTestRoot(planned *selection.PlanOptions) *cobra.Command {
	root := &cobra.Command{Use: "ddtest"}
	for _, name := range discoveryRootFlags {
		root.PersistentFlags().String(name, "", "")
	}
	root.PersistentFlags().String("test-skipping-mode", "test", "")
	root.PersistentFlags().String("runtime-tags", "", "")
	root.PersistentFlags().Int("max-parallelism", 1, "")
	plan := &cobra.Command{Use: "plan", Args: validatePlanArguments, RunE: func(cmd *cobra.Command, _ []string) error {
		*planned = selection.PlanOptions{Inventories: planInventories(cmd)}
		return nil
	}}
	addPlanFlags(plan)
	root.AddCommand(plan)
	root.SilenceUsage, root.SilenceErrors = true, true
	return root
}

func TestPlanFromInventoriesRejectsDiscoveryInputs(t *testing.T) {
	t.Cleanup(func() { viper.Reset(); settings.Init() })
	for _, args := range [][]string{
		{"tests/unit"},
		{"--command", "pytest"},
		{"--vitest-config", "vitest.config.ts"},
		{"--tests-location", "tests/**/*.py"},
		{"--tests-exclude-pattern", "tests/slow/**"},
		{"--test-discovery-cache", "tests.json"},
		{"--force-full-test-discovery", "true"},
		{"--strict-discovery", "true"},
	} {
		var planned selection.PlanOptions
		root := planTestRoot(&planned)
		root.SetArgs(append([]string{"plan", "--inventory", "inventory.json.gz"}, args...))
		require.ErrorContains(t, root.Execute(), "plan --inventory plans the tests the inventory collected", args)
	}
	for _, variable := range []string{"DD_TEST_OPTIMIZATION_RUNNER_TESTS_LOCATION", "DD_TEST_OPTIMIZATION_RUNNER_TESTS_EXCLUDE_PATTERN"} {
		t.Run(variable, func(t *testing.T) {
			t.Setenv(variable, "tests/**")
			settings.Init()
			var planned selection.PlanOptions
			root := planTestRoot(&planned)
			root.SetArgs([]string{"plan", "--inventory", "inventory.json.gz"})
			require.ErrorContains(t, root.Execute(), "setting")
		})
	}
}

func TestPlanFromInventoriesTakesSplittingFlags(t *testing.T) {
	t.Cleanup(func() { viper.Reset(); settings.Init() })
	settings.Init()
	var planned selection.PlanOptions
	root := planTestRoot(&planned)
	root.SetArgs([]string{"plan", "--inventory", "unit.json.gz", "--inventory", "integration.json.gz",
		"--max-parallelism", "4", "--test-skipping-mode", "suite", "--runtime-tags", "{}"})
	require.NoError(t, root.Execute())
	require.Equal(t, []string{"unit.json.gz", "integration.json.gz"}, planned.Inventories)

	// Without inventories, plan still takes test patterns.
	t.Chdir(t.TempDir())
	require.NoError(t, os.MkdirAll("tests/unit", 0755))
	root = planTestRoot(&planned)
	root.SetArgs([]string{"plan", "tests/unit"})
	require.NoError(t, root.Execute())
	require.Empty(t, planned.Inventories)
	require.Equal(t, "tests/unit/**/*", settings.GetTestsSelectionPattern())
}

func TestRunPlanCommandPassesTheInventories(t *testing.T) {
	originalPlanCommand, originalExitProcess := planCommand, exitProcess
	t.Cleanup(func() {
		planCommand, exitProcess = originalPlanCommand, originalExitProcess
		viper.Reset()
		settings.Init()
	})
	exitProcess = func(code int) { t.Fatalf("exitProcess(%d) should not be called", code) }
	var planned []selection.PlanOptions
	planCommand = func(_ context.Context, _ telemetry.Client, options selection.PlanOptions) error {
		planned = append(planned, options)
		return nil
	}
	for _, args := range [][]string{{"--inventory", "inventory.json.gz"}, {"--inventory", "inventory.json.gz", "--test-skipping-mode", "test"},
		{"--inventory", "inventory.json.gz", "--changed-files", "changed.txt"}} {
		root := &cobra.Command{Use: "ddtest"}
		root.PersistentFlags().String("test-skipping-mode", "test", "")
		require.NoError(t, viper.BindPFlag("test_skipping_mode", root.PersistentFlags().Lookup("test-skipping-mode")))
		plan := &cobra.Command{Use: "plan", Run: runPlanCommand}
		addPlanFlags(plan)
		root.AddCommand(plan)
		root.SetArgs(append([]string{"plan"}, args...))
		require.NoError(t, root.Execute())
	}
	require.Equal(t, []selection.PlanOptions{
		{Inventories: []string{"inventory.json.gz"}},
		{Inventories: []string{"inventory.json.gz"}, TestSkippingLevel: settings.TestSkippingLevelTest},
		{Inventories: []string{"inventory.json.gz"}, ChangedFiles: "changed.txt"},
	}, planned)
}

func TestPlanChangedFilesRequiresAnInventory(t *testing.T) {
	var planned selection.PlanOptions
	root := planTestRoot(&planned)
	root.SetArgs([]string{"plan", "--changed-files", "changed.txt"})
	require.ErrorContains(t, root.Execute(), "plan --changed-files requires --inventory")
}

func TestPlanCommandFailsOnAnUnusableInventory(t *testing.T) {
	t.Chdir(t.TempDir())
	original := detectPlatform
	t.Cleanup(func() { detectPlatform = original })
	p := &selectionPlatform{platformName: "python", framework: framework.NewPytest(nil)}
	detectPlatform = func() (platform.Platform, error) { return p, nil }
	err := planCommand(t.Context(), telemetry.NoopClient(), selection.PlanOptions{Inventories: []string{"missing.json.gz"}})
	require.ErrorContains(t, err, "missing.json.gz")
	require.Equal(t, errcode.PlanInventoryInvalid, errcode.CodeOf(err))
}
