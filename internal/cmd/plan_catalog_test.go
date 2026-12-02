package cmd

import (
	"encoding/json"
	"github.com/DataDog/ddtest/internal/onboard"
	"github.com/DataDog/ddtest/internal/telemetry"
	"github.com/DataDog/ddtest/internal/testoptimization"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
	"os"
	"testing"
)

func catalogTestCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "plan", Args: validatePlanArguments, RunE: func(cmd *cobra.Command, _ []string) error {
		return runCatalogPlan(cmd, telemetry.NoopClient())
	}}
	addCatalogPlanFlags(cmd)
	return cmd
}

func TestCatalogRequiresDeclaredCustomConfigurations(t *testing.T) {
	t.Setenv("DD_TAGS", "test.configuration.variant:worker")
	job := onboard.PythonCIJob{CICommandJob: onboard.CICommandJob{Variables: map[string]string{"DD_TAGS": os.Getenv("DD_TAGS")}}}
	tags := map[string]string{}
	require.NoError(t, json.Unmarshal([]byte(planRuntimeTags), &tags))
	command := onboard.PythonCICommand{PythonCatalogCommand: onboard.PythonCatalogCommand{Cwd: "."}, PythonVersion: "3.12", CandidateTestFiles: []string{"tests/test_case.py"}, DiscoveredTests: []testoptimization.Test{{Name: "test_case", Suite: "test_case.py", SuiteSourceFile: "tests/test_case.py"}}, Configurations: tags}
	require.Contains(t, commandPlanningGap(job, command, "https://example.com/org/repo.git"), "worker custom configuration differs")
	tags["test.configuration.variant"] = "other"
	require.Contains(t, commandPlanningGap(job, command, "https://example.com/org/repo.git"), "worker custom configuration differs")
	tags["test.configuration.variant"] = "worker"
	require.Empty(t, commandPlanningGap(job, command, "https://example.com/org/repo.git"))
}

func TestCatalogKeepsExplicitEmptyWorkerIdentityRunnable(t *testing.T) {
	tags := map[string]string{}
	require.NoError(t, json.Unmarshal([]byte(planRuntimeTags), &tags))
	command := onboard.PythonCICommand{PythonCatalogCommand: onboard.PythonCatalogCommand{Cwd: "."}, PythonVersion: "3.12", CandidateTestFiles: []string{"tests/test_case.py"}, DiscoveredTests: []testoptimization.Test{{Name: "test_case", Suite: "test_case.py", SuiteSourceFile: "tests/test_case.py"}}, Configurations: tags}
	for _, key := range []string{"DD_SERVICE", "DD_ENV", "DD_TAGS"} {
		t.Run(key, func(t *testing.T) {
			t.Setenv(key, "planner")
			job := onboard.PythonCIJob{CICommandJob: onboard.CICommandJob{Variables: map[string]string{key: ""}}}
			require.Contains(t, commandPlanningGap(job, command, "https://example.com/org/repo.git"), "worker identity override")
			delete(job.Variables, key)
			require.Empty(t, commandPlanningGap(job, command, "https://example.com/org/repo.git"))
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
	require.Empty(t, commandPlanningGap(job, command, "https://example.com/org/repo.git"))
	job.Variables["DD_ENV"] = "ci"
	require.Contains(t, commandPlanningGap(job, command, "https://example.com/org/repo.git"), "worker identity override")
}

func TestCatalogHonorsDeclaredWorkerSkippingControls(t *testing.T) {
	job := onboard.PythonCIJob{CICommandJob: onboard.CICommandJob{Variables: map[string]string{"DD_CIVISIBILITY_ITR_ENABLED": "false"}}}
	command := onboard.PythonCICommand{PythonCatalogCommand: onboard.PythonCatalogCommand{Cwd: "."}, CandidateTestFiles: []string{"tests/test_case.py"}, DiscoveredTests: []testoptimization.Test{{Name: "test_case", Suite: "test_case.py", SuiteSourceFile: "tests/test_case.py"}}}
	require.Contains(t, commandPlanningGap(job, command, "https://example.com/org/repo.git"), "worker skipping disabled")
	job.Variables = map[string]string{"_DD_CIVISIBILITY_ITR_PREVENT_TEST_SKIPPING": "1"}
	require.Contains(t, commandPlanningGap(job, command, "https://example.com/org/repo.git"), "worker skipping disabled")
}
