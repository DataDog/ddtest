package selection

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/DataDog/ddtest/internal/planner"
	"github.com/DataDog/ddtest/internal/testoptimization"
	"github.com/stretchr/testify/require"
)

func TestCatalogRequiresDeclaredCustomConfigurations(t *testing.T) {
	t.Setenv("DD_TAGS", "test.configuration.variant:worker")
	job := PythonCIJob{CICommandJob: CICommandJob{Variables: map[string]string{"DD_TAGS": os.Getenv("DD_TAGS")}}}
	tags := map[string]string{}
	require.NoError(t, json.Unmarshal([]byte(planRuntimeTags), &tags))
	command := PythonCICommand{PythonCatalogCommand: PythonCatalogCommand{Cwd: "."}, PythonVersion: "3.12", CandidateTestFiles: []string{"tests/test_case.py"}, DiscoveredTests: []testoptimization.Test{{Name: "test_case", Suite: "test_case.py", SuiteSourceFile: "tests/test_case.py"}}, Configurations: tags}
	require.Contains(t, commandPlanningGap(job, command, "https://example.com/org/repo.git", plannerEnvironment()), "worker custom configuration differs")
	tags["test.configuration.variant"] = "other"
	require.Contains(t, commandPlanningGap(job, command, "https://example.com/org/repo.git", plannerEnvironment()), "worker custom configuration differs")
	tags["test.configuration.variant"] = "worker"
	require.Empty(t, commandPlanningGap(job, command, "https://example.com/org/repo.git", plannerEnvironment()))
}

func TestCatalogKeepsExplicitEmptyWorkerIdentityRunnable(t *testing.T) {
	tags := map[string]string{}
	require.NoError(t, json.Unmarshal([]byte(planRuntimeTags), &tags))
	command := PythonCICommand{PythonCatalogCommand: PythonCatalogCommand{Cwd: "."}, PythonVersion: "3.12", CandidateTestFiles: []string{"tests/test_case.py"}, DiscoveredTests: []testoptimization.Test{{Name: "test_case", Suite: "test_case.py", SuiteSourceFile: "tests/test_case.py"}}, Configurations: tags}
	for _, key := range []string{"DD_SERVICE", "DD_ENV", "DD_TAGS"} {
		t.Run(key, func(t *testing.T) {
			t.Setenv(key, "planner")
			job := PythonCIJob{CICommandJob: CICommandJob{Variables: map[string]string{key: ""}}}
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
	command := PythonCICommand{PythonCatalogCommand: PythonCatalogCommand{Cwd: "."}, PythonVersion: "3.12", CandidateTestFiles: []string{"tests/test_case.py"}, DiscoveredTests: []testoptimization.Test{{Name: "test_case", Suite: "test_case.py", SuiteSourceFile: "tests/test_case.py"}}, Configurations: tags}
	job := PythonCIJob{CICommandJob: CICommandJob{Variables: map[string]string{"DD_SERVICE": "repo", "DD_ENV": "none"}}}
	require.Empty(t, commandPlanningGap(job, command, "https://example.com/org/repo.git", plannerEnvironment()))
	job.Variables["DD_ENV"] = "ci"
	require.Contains(t, commandPlanningGap(job, command, "https://example.com/org/repo.git", plannerEnvironment()), "worker identity override")
}

func TestCatalogPassesDeclaredWorkerSkippingControlsToSelection(t *testing.T) {
	job := PythonCIJob{CICommandJob: CICommandJob{Variables: map[string]string{"DD_CIVISIBILITY_ITR_ENABLED": "false"}}}
	controls := commandControls(job, map[string]string{"DD_CIVISIBILITY_ITR_ENABLED": "true", "_DD_CIVISIBILITY_ITR_PREVENT_TEST_SKIPPING": "1"})
	require.Equal(t, map[string]string{"DD_CIVISIBILITY_ITR_ENABLED": "false", "_DD_CIVISIBILITY_ITR_PREVENT_TEST_SKIPPING": "1"}, controls)
	require.Contains(t, planner.SkippingControlReason(controls), "worker skipping disabled")
}

func TestCatalogComparesWorkersWithTheGivenPlannerEnvironment(t *testing.T) {
	t.Setenv("DD_ENV", "process")
	tags := map[string]string{}
	require.NoError(t, json.Unmarshal([]byte(planRuntimeTags), &tags))
	command := PythonCICommand{PythonCatalogCommand: PythonCatalogCommand{Cwd: "."}, PythonVersion: "3.12", CandidateTestFiles: []string{"tests/test_case.py"}, DiscoveredTests: []testoptimization.Test{{Name: "test_case", Suite: "test_case.py", SuiteSourceFile: "tests/test_case.py"}}, Configurations: tags}
	job := PythonCIJob{CICommandJob: CICommandJob{Variables: map[string]string{"DD_ENV": "ci"}}}
	require.Empty(t, commandPlanningGap(job, command, "https://example.com/org/repo.git", map[string]string{"DD_ENV": "ci"}))
	require.Contains(t, commandPlanningGap(job, command, "https://example.com/org/repo.git", map[string]string{}), "worker identity override")
}
