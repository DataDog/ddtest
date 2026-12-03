package selection

import (
	"context"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/DataDog/ddtest/internal/constants"
	"github.com/DataDog/ddtest/internal/environment"
	"github.com/DataDog/ddtest/internal/framework"
	"github.com/DataDog/ddtest/internal/git"
	"github.com/DataDog/ddtest/internal/planner"
	"github.com/DataDog/ddtest/internal/runmetadata"
	"github.com/DataDog/ddtest/internal/telemetry"
)

// plannerEnvironment reads, once, the planner's values of the variables that decide what Datadog answers and
// whether skipping can happen. Selection compares the workers' declared values with these.
func plannerEnvironment() map[string]string {
	environment := map[string]string{}
	for _, key := range []string{"DD_SERVICE", "DD_ENV", "DD_TAGS", "DD_CIVISIBILITY_ITR_ENABLED", "_DD_CIVISIBILITY_ITR_PREVENT_TEST_SKIPPING", "DD_TEST_MANAGEMENT_ENABLED"} {
		if value, exists := os.LookupEnv(key); exists {
			environment[key] = value
		}
	}
	return environment
}

func selectCatalogCommands(ctx context.Context, catalog CommandCatalog, plannerEnv map[string]string, telemetryClient telemetry.Client) (catalogSelection, error) {
	if err := ctx.Err(); err != nil {
		return catalogSelection{}, err
	}
	seen := map[string]bool{}
	for _, job := range catalog.Jobs {
		for _, command := range job.Commands {
			if seen[command.ID] {
				return catalogSelection{}, fmt.Errorf("duplicate command identity %q", command.ID)
			}
			seen[command.ID] = true
		}
	}
	result := catalogSelection{SchemaVersion: 1, RepositoryURL: catalog.RepositoryURL, SHA: catalog.SHA,
		TestLevel: "suite", Commands: []commandSelection{}, Jobs: []jobSelection{}, Unresolved: catalog.Unresolved}
	for _, job := range catalog.Jobs {
		planned := jobSelection{CICommandJob: job.CICommandJob, Decision: "run",
			Reason: "job contains unresolved commands", Commands: []string{}}
		allSkip := len(job.Commands) > 0 && len(job.Unresolved) == 0 && len(catalog.Unresolved) == 0
		for _, command := range job.Commands {
			if err := ctx.Err(); err != nil {
				return catalogSelection{}, err
			}
			decision := commandSelection{CatalogCommand: command, Job: job.Name, Decision: "run",
				RunnableFiles: slices.Clone(command.CandidateTestFiles)}
			effectiveJob := job
			effectiveJob.Variables = maps.Clone(job.Variables)
			if effectiveJob.Variables == nil {
				effectiveJob.Variables = map[string]string{}
			}
			maps.Copy(effectiveJob.Variables, command.Variables)
			decision.Reason = commandPlanningGap(effectiveJob, command, catalog.RepositoryURL, plannerEnv)
			if decision.Reason == "" {
				base, _ := decisionFramework(command.Framework)
				fw := planner.WithUnskippableFiles(base, command.UnskippableFiles)
				selected, err := planner.SelectDiscoveredSuiteTests(ctx, command.DiscoveredTests, fw, command.Configurations, plannerEnv, telemetryClient)
				switch {
				case ctx.Err() != nil:
					return catalogSelection{}, ctx.Err()
				case err != nil:
					decision.Reason = "suite planning unavailable: " + err.Error()
				default:
					decision.RunnableFiles = selected.RunnableFiles
					decision.UnskippableSuites = selected.UnskippableSuites
					decision.Reason = "runnable suites"
					if selected.UnskippableSuites > 0 {
						decision.Reason = "unskippable suites require execution"
					}
					if len(selected.RunnableFiles) == 0 {
						decision.Decision, decision.Reason = "skip", "all current suites skippable"
					}
				}
			}
			allSkip = allSkip && decision.Decision == "skip"
			planned.Commands = append(planned.Commands, command.ID)
			result.Commands = append(result.Commands, decision)
		}
		if allSkip {
			planned.Decision, planned.Reason = "skip", "all commands skippable"
		} else if len(job.Unresolved) == 0 && len(job.Commands) > 0 {
			planned.Reason = "a command requires execution"
		}
		result.Jobs = append(result.Jobs, planned)
	}
	return result, nil
}

func commandPlanningGap(job CatalogJob, command CatalogCommand, repositoryURL string, plannerEnv map[string]string) string {
	if command.Unresolved != "" {
		return command.Unresolved
	}
	if len(job.Unresolved) > 0 {
		return "unresolved job"
	}
	if _, ok := decisionFramework(command.Framework); !ok {
		return "select does not support framework " + strconv.Quote(command.Framework)
	}
	if reason := workerPlanningContextGap(job.Variables, repositoryURL, plannerEnv); reason != "" {
		return reason
	}
	if command.Cwd != "." || len(command.DiscoveredTests) == 0 {
		return "no supported suite inventory"
	}
	controls := maps.Clone(plannerEnv)
	maps.Copy(controls, job.Variables)
	if reason := suitePlanningPolicy(controls); reason != "" {
		return reason
	}
	if command.TestLevel != "" {
		if command.TestLevel != "suite" {
			return "command planning supports suite level only"
		}
		if command.Service != runmetadata.ResolveServiceName(repositoryURL) || command.Env != runmetadata.EnvironmentName(plannerEnv["DD_ENV"]) {
			return "worker identity override requires separate planning"
		}
	}
	tags := command.Configurations
	for _, key := range []string{"runtime.name", "runtime.version", "os.platform", "os.architecture", "os.version"} {
		if strings.TrimSpace(tags[key]) == "" {
			return "missing worker configuration: " + key
		}
	}
	if command.RuntimeVersion == "" || (tags["runtime.version"] != command.RuntimeVersion &&
		!strings.HasPrefix(tags["runtime.version"], command.RuntimeVersion+".")) {
		return "worker runtime version differs from the command environment"
	}
	for key := range tags {
		if !slices.Contains([]string{"runtime.name", "runtime.version", "runtime.architecture",
			"os.platform", "os.architecture", "os.version", "test.bundle"}, key) &&
			!strings.HasPrefix(key, "test.configuration.") {
			return "unsupported worker configuration: " + key
		}
	}
	for _, key := range []string{"DD_SERVICE", "DD_ENV", "DD_TAGS"} {
		if value, declared := job.Variables[key]; declared && planningIdentityValue(key, value, repositoryURL) != planningIdentityValue(key, plannerEnv[key], repositoryURL) {
			return "worker identity override requires separate planning: " + key
		}
	}
	customTags := job.Variables["DD_TAGS"]
	if inherited, exists := job.Variables["_CI_DD_TAGS"]; exists {
		customTags = inherited
	}
	for key, value := range runmetadata.CustomConfigurations(customTags) {
		if actual, exists := tags["test.configuration."+key]; !exists || actual != value {
			return "worker custom configuration differs from command metadata: " + key
		}
	}
	return ""
}

// decisionFramework returns the framework that maps a collected command's suites to source files when select
// decides. It needs only the framework's name, so the decision does not depend on the collecting environment.
func decisionFramework(name string) (framework.Framework, bool) {
	switch name {
	case "pytest":
		return framework.NewPytest(nil), true
	}
	return nil, false
}

func planningIdentityValue(key, value, repositoryURL string) string {
	switch key {
	case "DD_SERVICE":
		if value == "" {
			return runmetadata.ServiceNameFromRepositoryURL(repositoryURL)
		}
	case "DD_ENV":
		return runmetadata.EnvironmentName(value)
	}
	return value
}

func suitePlanningPolicy(variables map[string]string) string {
	return planner.SkippingControlReason(variables)
}

func workerPlanningContextGap(variables map[string]string, repositoryURL string, plannerEnv map[string]string) string {
	tags := environment.GetGitCheckoutTags()
	for _, identity := range []struct{ variable, tag string }{
		{"DD_GIT_REPOSITORY_URL", constants.GitRepositoryURL},
		{"DD_GIT_COMMIT_SHA", constants.GitCommitSHA},
		{"DD_GIT_BRANCH", constants.GitBranch},
		{"DD_GIT_TAG", constants.GitTag},
		{"DD_GIT_COMMIT_HEAD_SHA", constants.GitHeadCommit},
		{"DD_GIT_PULL_REQUEST_BASE_BRANCH", constants.GitPrBaseBranch},
		{"DD_GIT_PULL_REQUEST_BASE_BRANCH_SHA", constants.GitPrBaseCommit},
		{"DD_GIT_COMMIT_MESSAGE", constants.GitCommitMessage},
	} {
		variable, tag := identity.variable, identity.tag
		value, declared := variables[variable]
		if !declared || strings.TrimSpace(value) == "" {
			continue
		}
		selected := tags[tag]
		if tag == constants.GitRepositoryURL {
			value = git.FilterSensitiveInfo(value)
			selected = repositoryURL
		}
		if strings.Contains(variable, "SHA") {
			value = strings.ToLower(value)
			selected = strings.ToLower(selected)
		}
		if value != selected {
			return "worker Git override requires separate planning: " + variable
		}
	}
	// Workers run Attempt to Fix only with Test Management on, which is the default. The planner must agree, or
	// it would fetch no Attempt to Fix data and skip suites the workers have to run.
	workerTestManagement := true
	if value, declared := variables["DD_TEST_MANAGEMENT_ENABLED"]; declared {
		enabled, err := strconv.ParseBool(value)
		if err != nil {
			return "worker Test Management override requires separate planning"
		}
		workerTestManagement = enabled
	}
	if workerTestManagement != plannerTestManagementEnabled(plannerEnv) {
		return "worker Test Management override requires separate planning"
	}
	return ""
}

// plannerTestManagementEnabled reads DD_TEST_MANAGEMENT_ENABLED from the planner's values, enabled by default.
func plannerTestManagementEnabled(plannerEnv map[string]string) bool {
	value, exists := plannerEnv["DD_TEST_MANAGEMENT_ENABLED"]
	if !exists {
		return true
	}
	enabled, err := strconv.ParseBool(value)
	return err != nil || enabled
}
