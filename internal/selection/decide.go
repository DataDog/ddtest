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
	"github.com/DataDog/ddtest/internal/git"
	"github.com/DataDog/ddtest/internal/planner"
	"github.com/DataDog/ddtest/internal/runmetadata"
	"github.com/DataDog/ddtest/internal/settings"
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
// values and identities are the ones Datadog is asked about, and the selected commit's git metadata is uploaded only
// from a repository at that commit, before any command asks (see uploadsSelectedCommit). Datadog is always asked
// about the commit select decides for, also for an inventory of an earlier commit. changed lists the paths changed since the inventories' commits,
// or is nil when the changes are unknown; an earlier commit's inventory can't skip when one of them can change what
// its command collects.
//
// unknownJobs are the jobs with an inventory this ddtest can't read; they run, whatever their other commands decide.
func decideInventories(ctx context.Context, inventories []Inventory, checkout bool, changed []string, unknownJobs []string, telemetryClient telemetry.Client) (catalogSelection, error) {
	if err := ctx.Err(); err != nil {
		return catalogSelection{}, err
	}
	commit, err := selectionCommit(inventories)
	if err != nil {
		return catalogSelection{}, err
	}
	result := catalogSelection{SchemaVersion: 1, SHA: commit, Commands: []commandSelection{}, Jobs: []jobSelection{}}
	jobs, byJob := []string{}, map[string][]Inventory{}
	for _, inventory := range inventories {
		if _, seen := byJob[inventory.Identity.Job]; !seen {
			jobs = append(jobs, inventory.Identity.Job)
		}
		byJob[inventory.Identity.Job] = append(byJob[inventory.Identity.Job], inventory)
	}
	if len(inventories) > 0 {
		git := requestGit(inventories, commit)
		result.RepositoryURL = git[constants.GitRepositoryURL]
		if !checkout {
			environment.AddCITagsMap(git)
		}
	}
	if !checkout && uploadsSelectedCommit(commit) {
		// Once, before any command asks Datadog, so that every answer can use the commit's metadata.
		uploaded, restore := startGitMetadataUpload()
		waitGitMetadataUpload(uploaded)
		restore()
	}
	// The select process can only turn skipping off. With live collection its controls are the inventory's.
	selectControls := disablingSkippingControls()
	noticed := map[string]bool{}
	for _, name := range jobs {
		job := CatalogJob{CICommandJob: CICommandJob{Name: name}}
		planned := jobSelection{CICommandJob: job.CICommandJob, Decision: "run", Commands: []string{}}
		allSkip := true
		ids := commandIDs(byJob[name])
		for i, inventory := range byJob[name] {
			if err := ctx.Err(); err != nil {
				return catalogSelection{}, err
			}
			if !checkout {
				noticeIgnoredSelectVariables(inventory.Datadog.Variables, noticed)
			}
			collected := collectedCommandOf(inventory, ids[i])
			job.Variables = workerVariables(collected)
			command := catalogCommand(collected)
			stale := false
			if command.Unresolved == "" && !strings.EqualFold(inventory.Identity.Commit, commit) {
				// A command that names its interpreter can run the framework through files ddtest doesn't know, such as a
				// repository runner's definitions, so their changes can't be told apart.
				if inventory.Identity.Interpreter != "" {
					command.Unresolved = "inventory is for commit " + inventory.Identity.Commit + ", and a command that names its interpreter can read files that change what it collects"
				} else if file := collectionChange(inventory, changed); file != "" {
					command.Unresolved = "inventory is for commit " + inventory.Identity.Commit + ", and " + file + " changed since, which can change the collected tests"
					stale = true
				}
			}
			if command.Unresolved == "" && !checkout {
				command.Unresolved = suitePlanningPolicy(selectControls)
			}
			decision, err := decideCommand(ctx, job, command, collected.Identity, selectControls, result.RepositoryURL, checkout, telemetryClient)
			if err != nil {
				return catalogSelection{}, err
			}
			if stale {
				decision.Inventory, planned.Inventory = staleInventory, staleInventory
			}
			allSkip = allSkip && decision.Decision == "skip"
			planned.Commands = append(planned.Commands, command.ID)
			result.Commands = append(result.Commands, decision)
		}
		switch {
		case slices.Contains(unknownJobs, name):
			planned.Reason = "an inventory of this job has an unknown schema version"
		case allSkip:
			planned.Decision, planned.Reason = "skip", "all commands skippable"
		default:
			planned.Reason = "a command requires execution"
		}
		result.Jobs = append(result.Jobs, planned)
	}
	for _, name := range unknownJobs {
		if _, decided := byJob[name]; !decided && !slices.ContainsFunc(result.Jobs, func(job jobSelection) bool { return job.Name == name }) {
			result.Jobs = append(result.Jobs, jobSelection{CICommandJob: CICommandJob{Name: name}, Decision: "run",
				Reason: "an inventory of this job has an unknown schema version", Commands: []string{}})
		}
	}
	result.TestLevel = selectionTestLevel(result.Commands)
	recordSelectedJobs(telemetryClient, result.Jobs)
	return result, nil
}

// uploadsSelectedCommit reports whether select, deciding from inventories, uploads the selected commit's git metadata
// before it asks Datadog: in a git repository whose HEAD is that commit, with DD_API_KEY set. Datadog can then answer
// about a commit no collection uploaded, such as one whose every job skips. Elsewhere this process has no repository
// of the commit to upload from. The upload runs as collect's does, so its git commands never see DD_API_KEY.
func uploadsSelectedCommit(commit string) bool {
	if os.Getenv("DD_API_KEY") == "" || commit == "" {
		return false
	}
	defer withoutAPIKey()()
	return git.HeadCommit() == strings.ToLower(commit)
}

// requestGit are the git values Datadog is asked about: those of an inventory of the selected commit, or else the
// first inventory's with the selected commit, and the branch, tag and messages the select process sets, since an
// earlier commit's values don't describe the selected one.
func requestGit(inventories []Inventory, commit string) map[string]string {
	for _, inventory := range inventories {
		if strings.EqualFold(inventory.Identity.Commit, commit) {
			return inventory.Datadog.Git
		}
	}
	git := maps.Clone(inventories[0].Datadog.Git)
	git[constants.GitCommitSHA] = commit
	for key, variable := range map[string]string{constants.GitTag: "DD_GIT_TAG", constants.GitCommitMessage: "DD_GIT_COMMIT_MESSAGE",
		constants.GitHeadCommit: "DD_GIT_COMMIT_HEAD_SHA", constants.GitHeadMessage: "DD_GIT_COMMIT_HEAD_MESSAGE"} {
		git[key] = os.Getenv(variable)
	}
	git[constants.GitTag] = environment.NormalizeRef(git[constants.GitTag])
	if branch := os.Getenv("DD_GIT_BRANCH"); branch != "" {
		git[constants.GitBranch] = environment.NormalizeRef(branch)
	}
	return git
}

// collectionChange returns the first changed path that can change what an inventory's command collects: its
// configuration or lock files, a file its framework names, or a file its framework's matcher says can hold tests
// the inventory doesn't list. Without the changes, it returns "".
func collectionChange(inventory Inventory, changed []string) string {
	changes := newCollectionChanges(inventory, len(changed) > 0)
	for _, path := range changed {
		if changes.collection(path) || changes.mayHoldTests(path) {
			return path
		}
	}
	return ""
}

// collectionChanges tell, for an inventory's command, which changed paths can change what it collects.
type collectionChanges struct {
	inventory Inventory
	// known says whether ddtest knows the framework's files; for another framework any change counts.
	known    bool
	affects  interface{ AffectsCollection(path string) bool }
	testFile interface{ IsDefaultTestFile(path string) bool }
	matcher  framework.TestFileMatcher
}

// newCollectionChanges reads the inventory's framework and, when matching is set, its tests' files, which tell what
// other files can hold tests.
func newCollectionChanges(inventory Inventory, matching bool) collectionChanges {
	detector, known := decisionFramework(inventory.Datadog.Framework)
	changes := collectionChanges{inventory: inventory}
	changes.affects, changes.known = detector.(interface{ AffectsCollection(path string) bool })
	changes.known = changes.known && known
	changes.testFile, _ = detector.(interface{ IsDefaultTestFile(path string) bool })
	if matcher, matches := detector.(interface {
		TestFileMatcher(tests []testoptimization.Test) framework.TestFileMatcher
	}); matches && matching {
		changes.matcher = matcher.TestFileMatcher(inventory.Tests)
	}
	return changes
}

// collection reports whether a change to path can change the tests of any file: the inventory's configuration or
// lock files, or a file the framework reads to collect, such as a conftest.py, and any path of a framework ddtest
// doesn't know.
func (c collectionChanges) collection(path string) bool {
	return !c.known || path == c.inventory.Identity.ConfigFile.File || slices.Contains(c.inventory.Inputs.LockFiles, path) ||
		(c.affects.AffectsCollection(path) && !c.isDefaultTestFile(path))
}

// mayHoldTests reports whether path can hold tests itself: a test file by the framework's default names, or a file
// the matcher says can hold tests the inventory doesn't list.
func (c collectionChanges) mayHoldTests(path string) bool {
	return c.isDefaultTestFile(path) || (c.matcher != nil && c.matcher.MayHoldTests(path))
}

func (c collectionChanges) isDefaultTestFile(path string) bool {
	return c.known && c.testFile != nil && c.testFile.IsDefaultTestFile(path)
}

// commandIDs name a job's commands in the selection: the caller's names when it named each command differently,
// otherwise the job alone for one command, or the job and the start of the exact key of each command's contents.
// Contents a newer ddtest told apart by fields this one drops share that key, so those add the start of their
// stored key.
func commandIDs(inventories []Inventory) []string {
	job := inventories[0].Identity.Job
	named := map[string]int{}
	for _, inventory := range inventories {
		if inventory.CommandID != "" {
			named[inventory.CommandID]++
		}
	}
	if len(named) == len(inventories) && !slices.ContainsFunc(slices.Collect(maps.Values(named)), func(count int) bool { return count > 1 }) {
		// The caller named every command, each differently.
		ids := make([]string, len(inventories))
		for i, inventory := range inventories {
			ids[i] = inventory.CommandID
		}
		return ids
	}
	if len(inventories) == 1 {
		return []string{job}
	}
	computed, seen := make([]string, len(inventories)), map[string]int{}
	for i, inventory := range inventories {
		if keys, err := inventory.computeKeys(); err == nil {
			computed[i] = keys.Exact[:12]
		}
		seen[computed[i]]++
	}
	ids := make([]string, len(inventories))
	for i, inventory := range inventories {
		ids[i] = job + ":" + computed[i]
		if seen[computed[i]] > 1 {
			ids[i] += ":" + inventory.Keys.Exact[:min(12, len(inventory.Keys.Exact))]
		}
	}
	return ids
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
	level := commandTestSkippingLevel(command)
	var selected planner.FileSelection
	// The command's identity, which for live collection of one project command is the process's own, and for a
	// commands file's command its job's. Each command asks Datadog at the level its workers' tracer skips at.
	err := withRequestIdentity(identity, true, func() error {
		var err error
		selected, err = planner.SelectDiscoveredTests(ctx, command.DiscoveredTests, fw, level, command.Configurations, plannerEnv, checkout, telemetryClient)
		return err
	})
	switch {
	case ctx.Err() != nil:
		return commandSelection{}, ctx.Err()
	case err != nil:
		decision.Reason = level.String() + " planning unavailable: " + err.Error()
	default:
		// A command that still runs runs unchanged: at test level its workers' tracer skips the skippable tests.
		decision.RunnableFiles = selected.RunnableFiles
		decision.UnskippableSuites = selected.UnskippableSuites
		decision.Reason = "runnable " + level.String() + "s"
		if selected.UnskippableSuites > 0 {
			decision.Reason = "unskippable suites require execution"
		}
		if len(selected.RunnableFiles) == 0 {
			decision.Decision, decision.Reason = "skip", "all current "+level.String()+"s skippable"
		}
	}
	return decision, nil
}

// commandTestSkippingLevel is the level the command's workers' tracer skips at. An inventory that records none was
// collected when selection supported suite level only.
func commandTestSkippingLevel(command CatalogCommand) settings.TestSkippingLevel {
	if command.TestLevel == string(settings.TestSkippingLevelTest) {
		return settings.TestSkippingLevelTest
	}
	return settings.TestSkippingLevelSuite
}

// selectionTestLevel is the level of every decided command, or "mixed" when commands differ. Without commands, it
// is suite.
func selectionTestLevel(commands []commandSelection) string {
	levels := map[settings.TestSkippingLevel]bool{}
	for _, command := range commands {
		levels[commandTestSkippingLevel(command.CatalogCommand)] = true
	}
	switch len(levels) {
	case 0:
		return settings.TestSkippingLevelSuite.String()
	case 1:
		return slices.Collect(maps.Keys(levels))[0].String()
	}
	return "mixed"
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
		if !slices.Contains([]settings.TestSkippingLevel{settings.TestSkippingLevelSuite, settings.TestSkippingLevelTest}, settings.TestSkippingLevel(command.TestLevel)) {
			return "unsupported test level " + strconv.Quote(command.TestLevel)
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
