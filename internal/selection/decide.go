package selection

import (
	"context"
	"log/slog"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/DataDog/ddtest/internal/constants"
	"github.com/DataDog/ddtest/internal/environment"
	"github.com/DataDog/ddtest/internal/framework"
	"github.com/DataDog/ddtest/internal/planner"
	"github.com/DataDog/ddtest/internal/runmetadata"
	"github.com/DataDog/ddtest/internal/telemetry"
	"github.com/DataDog/ddtest/internal/testoptimization"
)

// plannerVariables are the identity variables the planner's requests use, and the skipping controls.
var plannerVariables = []string{"DD_SERVICE", "DD_ENV", "DD_TAGS", "DD_CIVISIBILITY_ITR_ENABLED", "_DD_CIVISIBILITY_ITR_PREVENT_TEST_SKIPPING"}

// requestVariables are the identity and Test Management variables the Datadog client reads from the process
// environment.
var requestVariables = []string{"DD_SERVICE", "DD_ENV", "DD_TAGS", "DD_TEST_MANAGEMENT_ENABLED"}

// ignoredSelectVariables are the identity variables of the select process that an inventory overrides.
var ignoredSelectVariables = []string{"DD_SERVICE", "DD_ENV", "DD_TAGS", "DD_TEST_MANAGEMENT_ENABLED"}

// decideInventories decides the command of every inventory, grouped by job in the order the inventories name
// them. checkout reports whether this process collected them in its own checkout; otherwise the inventories' git
// values and identities are the ones Datadog is asked about. Only an inventory of the commit select decides for can
// skip; another commit's inventory keeps its command at run.
func decideInventories(ctx context.Context, inventories []Inventory, checkout bool, telemetryClient telemetry.Client) (catalogSelection, error) {
	if err := ctx.Err(); err != nil {
		return catalogSelection{}, err
	}
	commit, err := selectionCommit(inventories)
	if err != nil {
		return catalogSelection{}, err
	}
	result := catalogSelection{SchemaVersion: 1, SHA: commit, TestLevel: "suite", Commands: []commandSelection{}, Jobs: []jobSelection{}}
	jobs, byJob := []string{}, map[string][]Inventory{}
	for _, inventory := range inventories {
		if result.RepositoryURL == "" {
			result.RepositoryURL = inventory.Datadog.Git[constants.GitRepositoryURL]
		}
		if !checkout && strings.EqualFold(inventory.Identity.Commit, commit) {
			environment.AddCITagsMap(inventory.Datadog.Git)
		}
		if _, seen := byJob[inventory.Identity.Job]; !seen {
			jobs = append(jobs, inventory.Identity.Job)
		}
		byJob[inventory.Identity.Job] = append(byJob[inventory.Identity.Job], inventory)
	}
	// The select process can only turn skipping off. With live collection its controls are the inventory's.
	selectControls := disablingSkippingControls()
	noticed := map[string]bool{}
	for _, name := range jobs {
		job := CatalogJob{CICommandJob: CICommandJob{Name: name}}
		planned := jobSelection{CICommandJob: job.CICommandJob, Decision: "run", Commands: []string{}}
		allSkip := true
		for _, inventory := range byJob[name] {
			if err := ctx.Err(); err != nil {
				return catalogSelection{}, err
			}
			if !checkout {
				noticeIgnoredSelectVariables(inventory.Datadog.Variables, noticed)
			}
			collected := collectedCommandOf(inventory, commandID(inventory, len(byJob[name])))
			job.Variables = workerVariables(collected)
			command := catalogCommand(collected)
			if command.Unresolved == "" && !strings.EqualFold(inventory.Identity.Commit, commit) {
				command.Unresolved = "inventory is for commit " + inventory.Identity.Commit + "; another commit's inventory is never used to skip"
			}
			if command.Unresolved == "" && !checkout {
				command.Unresolved = suitePlanningPolicy(selectControls)
			}
			decision, err := decideCommand(ctx, job, command, collected.Identity, selectControls, result.RepositoryURL, checkout, telemetryClient)
			if err != nil {
				return catalogSelection{}, err
			}
			allSkip = allSkip && decision.Decision == "skip"
			planned.Commands = append(planned.Commands, command.ID)
			result.Commands = append(result.Commands, decision)
		}
		if allSkip {
			planned.Decision, planned.Reason = "skip", "all commands skippable"
		} else {
			planned.Reason = "a command requires execution"
		}
		result.Jobs = append(result.Jobs, planned)
	}
	recordSelectedJobs(telemetryClient, result.Jobs)
	return result, nil
}

// commandID names an inventory's command in the selection: its job, and the start of its exact key when the job
// has more than one command.
func commandID(inventory Inventory, commandsInJob int) string {
	if commandsInJob == 1 {
		return inventory.Identity.Job
	}
	return inventory.Identity.Job + ":" + inventory.Keys.Exact[:min(12, len(inventory.Keys.Exact))]
}

// collectedCommand is an inventory's command as select decides it.
type collectedCommand struct {
	ID               string
	Argv             []string
	Cwd              string
	Framework        string
	Service          string
	Env              string
	TestLevel        string
	Identity         map[string]string
	Configurations   map[string]string
	Tests            []testoptimization.Test
	UnskippableFiles []string
	Unusable         string
}

func collectedCommandOf(inventory Inventory, id string) collectedCommand {
	return collectedCommand{ID: id, Argv: inventory.Identity.Argv, Cwd: inventory.Identity.Cwd,
		Framework: inventory.Datadog.Framework, Service: inventory.Datadog.Service, Env: inventory.Datadog.Env,
		TestLevel: inventory.Datadog.TestLevel, Identity: inventory.Datadog.Variables,
		Configurations: inventory.Inputs.Configurations, Tests: inventory.Tests,
		UnskippableFiles: inventory.UnskippableFiles, Unusable: inventory.usableReason()}
}

func decideCommand(ctx context.Context, job CatalogJob, command CatalogCommand, identity, selectControls map[string]string, repositoryURL string, checkout bool, telemetryClient telemetry.Client) (commandSelection, error) {
	plannerEnv := map[string]string{}
	for _, key := range plannerVariables {
		if value, exists := identity[key]; exists {
			plannerEnv[key] = value
		}
	}
	maps.Copy(plannerEnv, selectControls)
	decision := commandSelection{CatalogCommand: command, Job: job.Name, Decision: "run",
		RunnableFiles: slices.Clone(command.CandidateTestFiles)}
	decision.Reason = commandPlanningGap(job, command, repositoryURL, plannerEnv)
	if decision.Reason != "" {
		return decision, nil
	}
	base, _ := decisionFramework(command.Framework)
	fw := planner.WithUnskippableFiles(base, command.UnskippableFiles)
	var selected planner.SuiteFileSelection
	err := withRequestIdentity(identity, !checkout, func() error {
		var err error
		selected, err = planner.SelectDiscoveredSuiteTests(ctx, command.DiscoveredTests, fw, command.Configurations, plannerEnv, checkout, telemetryClient)
		return err
	})
	switch {
	case ctx.Err() != nil:
		return commandSelection{}, ctx.Err()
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
	return decision, nil
}

// catalogCommand is the selection record of an inventory command.
func catalogCommand(command collectedCommand) CatalogCommand {
	return CatalogCommand{
		DiscoveredTests:    command.Tests,
		CommandInvocation:  CommandInvocation{ID: command.ID, Argv: command.Argv, Cwd: command.Cwd},
		Framework:          command.Framework,
		Service:            command.Service,
		Env:                command.Env,
		TestLevel:          command.TestLevel,
		Configurations:     command.Configurations,
		RuntimeVersion:     majorMinor(command.Configurations["runtime.version"]),
		CandidateTestFiles: candidateTestFiles(command.Tests),
		UnskippableFiles:   command.UnskippableFiles,
		Unresolved:         command.Unusable,
	}
}

// workerVariables are the identity and skipping controls the command's workers run with.
func workerVariables(command collectedCommand) map[string]string {
	variables := map[string]string{"DD_SERVICE": command.Service, "DD_ENV": command.Env}
	for _, key := range []string{"DD_TAGS", "_CI_DD_TAGS", "DD_CIVISIBILITY_ITR_ENABLED", "_DD_CIVISIBILITY_ITR_PREVENT_TEST_SKIPPING"} {
		if value, exists := command.Identity[key]; exists {
			variables[key] = value
		}
	}
	return variables
}

// disablingSkippingControls returns the skipping controls of this process that turn skipping off, or can't be read.
func disablingSkippingControls() map[string]string {
	controls := map[string]string{}
	for _, key := range []string{"DD_CIVISIBILITY_ITR_ENABLED", "_DD_CIVISIBILITY_ITR_PREVENT_TEST_SKIPPING"} {
		if value, exists := os.LookupEnv(key); exists && suitePlanningPolicy(map[string]string{key: value}) != "" {
			controls[key] = value
		}
	}
	return controls
}

// noticeIgnoredSelectVariables says, once per variable, that the select process's value doesn't apply.
func noticeIgnoredSelectVariables(identity map[string]string, noticed map[string]bool) {
	for _, key := range ignoredSelectVariables {
		value, exists := os.LookupEnv(key)
		recorded, recordedExists := identity[key]
		if noticed[key] || (exists == recordedExists && value == recorded) {
			continue
		}
		noticed[key] = true
		slog.Info("Ignoring the select process's value; the inventory sets it", "variable", key)
	}
}

// withRequestIdentity runs fn with the process's request identity set to the inventory's, when apply is true.
func withRequestIdentity(identity map[string]string, apply bool, fn func() error) error {
	if !apply {
		return fn()
	}
	previous := map[string]*string{}
	for _, key := range requestVariables {
		if value, exists := os.LookupEnv(key); exists {
			previous[key] = &value
		} else {
			previous[key] = nil
		}
		if value, exists := identity[key]; exists {
			_ = os.Setenv(key, value)
		} else {
			_ = os.Unsetenv(key)
		}
	}
	defer func() {
		for key, value := range previous {
			if value == nil {
				_ = os.Unsetenv(key)
			} else {
				_ = os.Setenv(key, *value)
			}
		}
	}()
	return fn()
}

// recordSelectedJobs reports how many jobs select decided and how many it skips.
func recordSelectedJobs(telemetryClient telemetry.Client, jobs []jobSelection) {
	skipped := 0
	for _, job := range jobs {
		if job.Decision == "skip" {
			skipped++
		}
	}
	telemetry.SelectionJobs(telemetryClient, len(jobs), len(jobs)-skipped, skipped)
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
		if command.Service != planningIdentityValue("DD_SERVICE", plannerEnv["DD_SERVICE"], repositoryURL) || command.Env != runmetadata.EnvironmentName(plannerEnv["DD_ENV"]) {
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
