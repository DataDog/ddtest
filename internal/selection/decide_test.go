package selection

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/DataDog/ddtest/internal/testoptimization"
	"github.com/stretchr/testify/require"
)

func TestCatalogRequiresDeclaredCustomConfigurations(t *testing.T) {
	t.Setenv("DD_TAGS", "test.configuration.variant:worker")
	job := CatalogJob{CICommandJob: CICommandJob{Variables: map[string]string{"DD_TAGS": os.Getenv("DD_TAGS")}}}
	tags := map[string]string{}
	require.NoError(t, json.Unmarshal([]byte(planRuntimeTags), &tags))
	command := CatalogCommand{CommandInvocation: CommandInvocation{Cwd: "."}, Framework: "pytest", RuntimeVersion: "3.12", CandidateTestFiles: []string{"tests/test_case.py"}, DiscoveredTests: []testoptimization.Test{{Name: "test_case", Suite: "test_case.py", SuiteSourceFile: "tests/test_case.py"}}, Configurations: tags}
	require.Contains(t, commandPlanningGap(job, command, "https://example.com/org/repo.git", plannerEnvironment()), "worker custom configuration differs")
	tags["test.configuration.variant"] = "other"
	require.Contains(t, commandPlanningGap(job, command, "https://example.com/org/repo.git", plannerEnvironment()), "worker custom configuration differs")
	tags["test.configuration.variant"] = "worker"
	require.Empty(t, commandPlanningGap(job, command, "https://example.com/org/repo.git", plannerEnvironment()))
}

func TestCatalogKeepsExplicitEmptyWorkerIdentityRunnable(t *testing.T) {
	tags := map[string]string{}
	require.NoError(t, json.Unmarshal([]byte(planRuntimeTags), &tags))
	command := CatalogCommand{CommandInvocation: CommandInvocation{Cwd: "."}, Framework: "pytest", RuntimeVersion: "3.12", CandidateTestFiles: []string{"tests/test_case.py"}, DiscoveredTests: []testoptimization.Test{{Name: "test_case", Suite: "test_case.py", SuiteSourceFile: "tests/test_case.py"}}, Configurations: tags}
	for _, key := range []string{"DD_SERVICE", "DD_ENV", "DD_TAGS"} {
		t.Run(key, func(t *testing.T) {
			t.Setenv(key, "planner")
			job := CatalogJob{CICommandJob: CICommandJob{Variables: map[string]string{key: ""}}}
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
	command := CatalogCommand{CommandInvocation: CommandInvocation{Cwd: "."}, Framework: "pytest", RuntimeVersion: "3.12", CandidateTestFiles: []string{"tests/test_case.py"}, DiscoveredTests: []testoptimization.Test{{Name: "test_case", Suite: "test_case.py", SuiteSourceFile: "tests/test_case.py"}}, Configurations: tags}
	job := CatalogJob{CICommandJob: CICommandJob{Variables: map[string]string{"DD_SERVICE": "repo", "DD_ENV": "none"}}}
	require.Empty(t, commandPlanningGap(job, command, "https://example.com/org/repo.git", plannerEnvironment()))
	job.Variables["DD_ENV"] = "ci"
	require.Contains(t, commandPlanningGap(job, command, "https://example.com/org/repo.git", plannerEnvironment()), "worker identity override")
}

func TestCatalogHonorsDeclaredWorkerSkippingControls(t *testing.T) {
	job := CatalogJob{CICommandJob: CICommandJob{Variables: map[string]string{"DD_CIVISIBILITY_ITR_ENABLED": "false"}}}
	command := CatalogCommand{CommandInvocation: CommandInvocation{Cwd: "."}, Framework: "pytest", CandidateTestFiles: []string{"tests/test_case.py"}, DiscoveredTests: []testoptimization.Test{{Name: "test_case", Suite: "test_case.py", SuiteSourceFile: "tests/test_case.py"}}}
	require.Contains(t, commandPlanningGap(job, command, "https://example.com/org/repo.git", plannerEnvironment()), "worker skipping disabled")
	job.Variables = map[string]string{"_DD_CIVISIBILITY_ITR_PREVENT_TEST_SKIPPING": "1"}
	require.Contains(t, commandPlanningGap(job, command, "https://example.com/org/repo.git", plannerEnvironment()), "worker skipping disabled")
}

func TestCatalogComparesWorkersWithTheGivenPlannerEnvironment(t *testing.T) {
	t.Setenv("DD_ENV", "process")
	tags := map[string]string{}
	require.NoError(t, json.Unmarshal([]byte(planRuntimeTags), &tags))
	command := CatalogCommand{CommandInvocation: CommandInvocation{Cwd: "."}, Framework: "pytest", RuntimeVersion: "3.12", CandidateTestFiles: []string{"tests/test_case.py"}, DiscoveredTests: []testoptimization.Test{{Name: "test_case", Suite: "test_case.py", SuiteSourceFile: "tests/test_case.py"}}, Configurations: tags}
	job := CatalogJob{CICommandJob: CICommandJob{Variables: map[string]string{"DD_ENV": "ci"}}}
	require.Empty(t, commandPlanningGap(job, command, "https://example.com/org/repo.git", map[string]string{"DD_ENV": "ci"}))
	require.Contains(t, commandPlanningGap(job, command, "https://example.com/org/repo.git", map[string]string{}), "worker identity override")
	require.Contains(t, commandPlanningGap(CatalogJob{}, command, "https://example.com/org/repo.git", map[string]string{"DD_CIVISIBILITY_ITR_ENABLED": "false"}), "worker skipping disabled")
}

func TestCatalogKeepsCommandsOfUnsupportedFrameworksRunnable(t *testing.T) {
	command := CatalogCommand{CommandInvocation: CommandInvocation{Cwd: "."}, Framework: "rspec", CandidateTestFiles: []string{"spec/case_spec.rb"}, DiscoveredTests: []testoptimization.Test{{Name: "case", Suite: "Case", SuiteSourceFile: "spec/case_spec.rb"}}}
	require.Equal(t, `select does not support framework "rspec"`, commandPlanningGap(CatalogJob{}, command, "https://example.com/org/repo.git", map[string]string{}))
}

func TestCatalogGuardsWorkerGitAndManagementContext(t *testing.T) {
	planRepositoryFixture(t)
	planTestSettings(t)
	t.Setenv("DD_TEST_MANAGEMENT_ENABLED", "false")
	for _, variables := range []map[string]string{
		{"DD_GIT_REPOSITORY_URL": "https://example.com/other/repo.git"},
		{"DD_GIT_COMMIT_SHA": "1111111111111111111111111111111111111111"},
		{"DD_TEST_MANAGEMENT_ENABLED": "true"},
	} {
		require.NotEmpty(t, workerPlanningContextGap(variables, "https://example.com/org/repo.git", plannerEnvironment()))
	}
	require.Empty(t, workerPlanningContextGap(map[string]string{"DD_GIT_REPOSITORY_URL": "https://example.com/org/repo.git", "DD_TEST_MANAGEMENT_ENABLED": "0"}, "https://example.com/org/repo.git", plannerEnvironment()))
}

func TestCatalogRequiresThePlannerToShareTheWorkersDefaultTestManagement(t *testing.T) {
	require.NotEmpty(t, workerPlanningContextGap(map[string]string{}, "https://example.com/org/repo.git", map[string]string{"DD_TEST_MANAGEMENT_ENABLED": "false"}))
	require.Empty(t, workerPlanningContextGap(map[string]string{}, "https://example.com/org/repo.git", map[string]string{}))
	require.Empty(t, workerPlanningContextGap(map[string]string{"DD_TEST_MANAGEMENT_ENABLED": "false"}, "https://example.com/org/repo.git", map[string]string{"DD_TEST_MANAGEMENT_ENABLED": "false"}))
}
