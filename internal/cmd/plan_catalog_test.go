package cmd

import (
	"bytes"
	"encoding/json"
	"github.com/DataDog/ddtest/internal/onboard"
	"github.com/DataDog/ddtest/internal/telemetry"
	"github.com/DataDog/ddtest/internal/testoptimization"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
	"os"
	"testing"
)

func selectTestCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "select", Args: validateSelectArguments, RunE: func(cmd *cobra.Command, _ []string) error {
		return runCatalogPlan(cmd, telemetry.NoopClient())
	}}
	addSelectFlags(cmd)
	return cmd
}

func TestCatalogRequiresDeclaredCustomConfigurations(t *testing.T) {
	t.Setenv("DD_TAGS", "test.configuration.variant:worker")
	job := onboard.PythonCIJob{CICommandJob: onboard.CICommandJob{Variables: map[string]string{"DD_TAGS": os.Getenv("DD_TAGS")}}}
	tags := map[string]string{}
	require.NoError(t, json.Unmarshal([]byte(planRuntimeTags), &tags))
	command := onboard.PythonCICommand{PythonCatalogCommand: onboard.PythonCatalogCommand{Cwd: "."}, PythonVersion: "3.12", CandidateTestFiles: []string{"tests/test_case.py"}, DiscoveredTests: []testoptimization.Test{{Name: "test_case", Suite: "test_case.py", SuiteSourceFile: "tests/test_case.py"}}, Configurations: tags}
	require.Contains(t, commandPlanningGap(job, command, "https://example.com/org/repo.git", plannerEnvironment()), "worker custom configuration differs")
	tags["test.configuration.variant"] = "other"
	require.Contains(t, commandPlanningGap(job, command, "https://example.com/org/repo.git", plannerEnvironment()), "worker custom configuration differs")
	tags["test.configuration.variant"] = "worker"
	require.Empty(t, commandPlanningGap(job, command, "https://example.com/org/repo.git", plannerEnvironment()))
}

func TestCatalogKeepsExplicitEmptyWorkerIdentityRunnable(t *testing.T) {
	tags := map[string]string{}
	require.NoError(t, json.Unmarshal([]byte(planRuntimeTags), &tags))
	command := onboard.PythonCICommand{PythonCatalogCommand: onboard.PythonCatalogCommand{Cwd: "."}, PythonVersion: "3.12", CandidateTestFiles: []string{"tests/test_case.py"}, DiscoveredTests: []testoptimization.Test{{Name: "test_case", Suite: "test_case.py", SuiteSourceFile: "tests/test_case.py"}}, Configurations: tags}
	for _, key := range []string{"DD_SERVICE", "DD_ENV", "DD_TAGS"} {
		t.Run(key, func(t *testing.T) {
			t.Setenv(key, "planner")
			job := onboard.PythonCIJob{CICommandJob: onboard.CICommandJob{Variables: map[string]string{key: ""}}}
			require.Contains(t, commandPlanningGap(job, command, "https://example.com/org/repo.git", plannerEnvironment()), "worker identity override")
			delete(job.Variables, key)
			require.Empty(t, commandPlanningGap(job, command, "https://example.com/org/repo.git", plannerEnvironment()))
		})
	}
}

func TestCatalogUsesEffectiveWorkerIdentityDefaults(t *testing.T) {
	t.Setenv("DD_SERVICE", "")
	t.Setenv("DD_ENV", "")
	tags := map[string]string{}
	require.NoError(t, json.Unmarshal([]byte(planRuntimeTags), &tags))
	command := onboard.PythonCICommand{PythonCatalogCommand: onboard.PythonCatalogCommand{Cwd: "."}, PythonVersion: "3.12", CandidateTestFiles: []string{"tests/test_case.py"}, DiscoveredTests: []testoptimization.Test{{Name: "test_case", Suite: "test_case.py", SuiteSourceFile: "tests/test_case.py"}}, Configurations: tags}
	job := onboard.PythonCIJob{CICommandJob: onboard.CICommandJob{Variables: map[string]string{"DD_SERVICE": "repo", "DD_ENV": "none"}}}
	require.Empty(t, commandPlanningGap(job, command, "https://example.com/org/repo.git", plannerEnvironment()))
	job.Variables["DD_ENV"] = "ci"
	require.Contains(t, commandPlanningGap(job, command, "https://example.com/org/repo.git", plannerEnvironment()), "worker identity override")
}

func TestCatalogHonorsDeclaredWorkerSkippingControls(t *testing.T) {
	job := onboard.PythonCIJob{CICommandJob: onboard.CICommandJob{Variables: map[string]string{"DD_CIVISIBILITY_ITR_ENABLED": "false"}}}
	command := onboard.PythonCICommand{PythonCatalogCommand: onboard.PythonCatalogCommand{Cwd: "."}, CandidateTestFiles: []string{"tests/test_case.py"}, DiscoveredTests: []testoptimization.Test{{Name: "test_case", Suite: "test_case.py", SuiteSourceFile: "tests/test_case.py"}}}
	require.Contains(t, commandPlanningGap(job, command, "https://example.com/org/repo.git", plannerEnvironment()), "worker skipping disabled")
	job.Variables = map[string]string{"_DD_CIVISIBILITY_ITR_PREVENT_TEST_SKIPPING": "1"}
	require.Contains(t, commandPlanningGap(job, command, "https://example.com/org/repo.git", plannerEnvironment()), "worker skipping disabled")
}

func TestCatalogComparesWorkersWithTheGivenPlannerEnvironment(t *testing.T) {
	t.Setenv("DD_ENV", "process")
	tags := map[string]string{}
	require.NoError(t, json.Unmarshal([]byte(planRuntimeTags), &tags))
	command := onboard.PythonCICommand{PythonCatalogCommand: onboard.PythonCatalogCommand{Cwd: "."}, PythonVersion: "3.12", CandidateTestFiles: []string{"tests/test_case.py"}, DiscoveredTests: []testoptimization.Test{{Name: "test_case", Suite: "test_case.py", SuiteSourceFile: "tests/test_case.py"}}, Configurations: tags}
	job := onboard.PythonCIJob{CICommandJob: onboard.CICommandJob{Variables: map[string]string{"DD_ENV": "ci"}}}
	require.Empty(t, commandPlanningGap(job, command, "https://example.com/org/repo.git", map[string]string{"DD_ENV": "ci"}))
	require.Contains(t, commandPlanningGap(job, command, "https://example.com/org/repo.git", map[string]string{}), "worker identity override")
	require.Contains(t, commandPlanningGap(onboard.PythonCIJob{}, command, "https://example.com/org/repo.git", map[string]string{"DD_CIVISIBILITY_ITR_ENABLED": "false"}), "worker skipping disabled")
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
