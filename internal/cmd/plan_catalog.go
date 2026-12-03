package cmd

import (
	"context"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/DataDog/ddtest/internal/framework"
	"github.com/DataDog/ddtest/internal/onboard"
	"github.com/DataDog/ddtest/internal/planner"
	"github.com/DataDog/ddtest/internal/runmetadata"
	"github.com/DataDog/ddtest/internal/settings"
	"github.com/DataDog/ddtest/internal/telemetry"
	"github.com/DataDog/ddtest/internal/testoptimization/api"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

type commandSelection struct {
	onboard.PythonCICommand
	Job               string   `json:"job"`
	Decision          string   `json:"decision"`
	Reason            string   `json:"reason"`
	RunnableFiles     []string `json:"runnable_files"`
	UnskippableSuites int      `json:"unskippable_suites,omitempty"`
}

type jobSelection struct {
	onboard.CICommandJob
	Decision string   `json:"decision"`
	Reason   string   `json:"reason"`
	Commands []string `json:"commands"`
}

type catalogSelection struct {
	SchemaVersion int                `json:"schema_version"`
	RepositoryURL string             `json:"repository_url"`
	SHA           string             `json:"sha"`
	TestLevel     string             `json:"test_level"`
	Commands      []commandSelection `json:"commands"`
	Jobs          []jobSelection     `json:"jobs"`
	Unresolved    []string           `json:"unresolved,omitempty"`
}

// selectRootFlags are the root flags that apply to select; the others configure node splitting and running.
var selectRootFlags = []string{"platform", "framework", "command", "test-skipping-mode", "strict-discovery", "runtime-tags"}

func addSelectFlags(cmd *cobra.Command) {
	cmd.Flags().String("output", "", "Write CI command decisions as JSON")
	// The root's help and usage functions render the command they are given.
	cmd.SetHelpFunc(func(c *cobra.Command, args []string) {
		defer hideOtherRootFlags(c)()
		if c.HasParent() {
			c.Parent().HelpFunc()(c, args)
		}
	})
	cmd.SetUsageFunc(func(c *cobra.Command) error {
		defer hideOtherRootFlags(c)()
		if c.HasParent() {
			return c.Parent().UsageFunc()(c)
		}
		return nil
	})
}

// hideOtherRootFlags hides the inherited flags select doesn't use and returns a function that shows them again.
func hideOtherRootFlags(cmd *cobra.Command) func() {
	var hidden []*pflag.Flag
	cmd.InheritedFlags().VisitAll(func(flag *pflag.Flag) {
		if !flag.Hidden && !slices.Contains(selectRootFlags, flag.Name) {
			flag.Hidden = true
			hidden = append(hidden, flag)
		}
	})
	return func() {
		for _, flag := range hidden {
			flag.Hidden = false
		}
	}
}

func catalogFlag(cmd *cobra.Command, name string) string {
	value, _ := cmd.Flags().GetString(name)
	return value
}

func validateSelectArguments(cmd *cobra.Command, args []string) error {
	if catalogFlag(cmd, "output") == "" {
		return fmt.Errorf("select requires --output")
	}
	var unsupported []string
	cmd.InheritedFlags().VisitAll(func(flag *pflag.Flag) {
		if flag.Changed && !slices.Contains(selectRootFlags, flag.Name) {
			unsupported = append(unsupported, "--"+flag.Name)
		}
	})
	if len(unsupported) > 0 {
		return fmt.Errorf("select does not use %s", strings.Join(unsupported, ", "))
	}
	if len(args) != 0 || settings.GetTestsLocation() != "" || settings.GetTestDiscoveryCache() != "" {
		return fmt.Errorf("select takes test selection from the command arguments")
	}
	if cmd.Flags().Changed("test-skipping-mode") && settings.GetTestSkippingLevel() != settings.TestSkippingLevelSuite {
		return fmt.Errorf("select supports suite level only")
	}
	return nil
}

func runCatalogPlan(cmd *cobra.Command, telemetryClient telemetry.Client) error {
	var mode settings.TestSkippingLevel
	if cmd.Flags().Changed("test-skipping-mode") {
		mode = settings.GetTestSkippingLevel()
	}
	catalog, err := collectProjectCommand(cmd.Context(), mode)
	if err != nil {
		return err
	}
	selection, err := selectCatalogCommands(cmd.Context(), catalog, plannerEnvironment(), telemetryClient)
	if err != nil {
		return err
	}
	return writeSelection(cmd, catalogFlag(cmd, "output"), selection)
}

// plannerEnvironment reads, once, the planner's values of the variables that decide what Datadog answers and
// whether skipping can happen. Selection compares the workers' declared values with these.
func plannerEnvironment() map[string]string {
	environment := map[string]string{}
	for _, key := range []string{"DD_SERVICE", "DD_ENV", "DD_TAGS", "DD_CIVISIBILITY_ITR_ENABLED", "_DD_CIVISIBILITY_ITR_PREVENT_TEST_SKIPPING"} {
		if value, exists := os.LookupEnv(key); exists {
			environment[key] = value
		}
	}
	return environment
}

func selectCatalogCommands(ctx context.Context, catalog onboard.PythonCICommandCatalog, plannerEnv map[string]string, telemetryClient telemetry.Client) (catalogSelection, error) {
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
		allSkip := len(job.Commands) > 0 && len(job.Unresolved) == 0
		for _, command := range job.Commands {
			if err := ctx.Err(); err != nil {
				return catalogSelection{}, err
			}
			decision := commandSelection{PythonCICommand: command, Job: job.Name, Decision: "run",
				RunnableFiles: slices.Clone(command.CandidateTestFiles)}
			decision.Reason = commandPlanningGap(job, command, catalog.RepositoryURL, plannerEnv)
			if decision.Reason == "" {
				fw := planner.WithUnskippableFiles(framework.NewPytest(nil), command.UnskippableFiles)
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

func commandPlanningGap(job onboard.PythonCIJob, command onboard.PythonCICommand, repositoryURL string, plannerEnv map[string]string) string {
	if command.Unresolved != "" {
		return command.Unresolved
	}
	if len(job.Unresolved) > 0 {
		return "unresolved job"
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
	if command.PythonVersion == "" || (tags["runtime.version"] != command.PythonVersion &&
		!strings.HasPrefix(tags["runtime.version"], command.PythonVersion+".")) {
		return "worker Python version differs from the command environment"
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
	for key, value := range api.CustomConfigurationsFromTags(customTags) {
		if actual, exists := tags["test.configuration."+key]; !exists || actual != value {
			return "worker custom configuration differs from command metadata: " + key
		}
	}
	return ""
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
	return planner.SuiteSelectionPolicyReason(variables)
}
