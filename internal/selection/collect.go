package selection

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/DataDog/ddtest/internal/buildinfo"
	"github.com/DataDog/ddtest/internal/constants"
	"github.com/DataDog/ddtest/internal/discovery"
	"github.com/DataDog/ddtest/internal/environment"
	"github.com/DataDog/ddtest/internal/framework"
	"github.com/DataDog/ddtest/internal/git"
	"github.com/DataDog/ddtest/internal/platform"
	"github.com/DataDog/ddtest/internal/runmetadata"
	"github.com/DataDog/ddtest/internal/settings"
	"github.com/DataDog/ddtest/internal/telemetry"
	"github.com/DataDog/ddtest/internal/testoptimization"
	"github.com/kballard/go-shellquote"
)

// CommandPlatform is what a platform provides so select can collect its test commands: the arguments a command
// passes to a framework, the environment name and skipping level the command's workers report, the runtime tags
// and installed packages of the interpreter the command runs, or the configurations of the runtime tags measured
// where a repository runner runs it, and the lock files a job installs from. Python implements it; another platform
// joins select by implementing it.
type CommandPlatform interface {
	platform.Platform
	CommandEnvironmentName() string
	CommandTestSkippingLevel(override settings.TestSkippingLevel) settings.TestSkippingLevel
	CommandConfigurations(ctx context.Context, argv []string) (map[string]string, error)
	MeasuredCommandConfigurations(measured map[string]string) (map[string]string, error)
	CommandPackages(ctx context.Context, argv []string, framework, pluginGroup string) (platform.CommandPackages, error)
	CommandLockFiles() []string
	ResetCommandEnvironment()
	FrameworkArguments(name string, argv []string) ([]string, bool)
}

// CommandFramework is what a framework provides so select can collect its commands: it collects the tests a
// command runs without running them, names the configuration file the command reads and the entry point group
// its plugins register. A framework that implements it must also be listed in decisionFramework.
type CommandFramework interface {
	framework.Framework
	framework.CommandDiscoverer
	CommandConfigFile(args []string) string
	CommandPluginGroup() string
}

// startupEnviron is the environment ddtest started with, before ddtest itself set anything in it.
var startupEnviron = os.Environ()

// collectionEnviron returns the collection environment the inventory records.
var collectionEnviron = func() []string { return startupEnviron }

// collectProjectCommand collects the project's test command, from --command or the framework's default, into an
// inventory. environ is the collection environment as ddtest received it.
func (s *Selector) collectProjectCommand(ctx context.Context, options Options, environ []string) (Inventory, error) {
	executable, args := s.framework.Command()
	job := options.Job
	if job == "" {
		job = s.framework.Name()
	}
	command := CallerCommand{Job: job, EnvHash: options.EnvHash, Argv: append([]string{executable}, args...), Cwd: "."}
	return s.collectCommand(ctx, options, command, environ)
}

// collectCallerCommand collects one command of a commands file, with its env applied as its job sets it. The
// platform reads its environment again, since it read it when it detected the framework.
func (s *Selector) collectCallerCommand(ctx context.Context, options Options, command CallerCommand, environ []string) (Inventory, error) {
	reset := func() {}
	if commandPlatform, ok := s.platform.(CommandPlatform); ok {
		reset = commandPlatform.ResetCommandEnvironment
	}
	defer reset()
	var inventory Inventory
	err := withCommandEnvironment(command.Env, func() error {
		reset()
		var err error
		inventory, err = s.collectCommand(ctx, options, command, overlayEnviron(environ, command.Env))
		return err
	})
	return inventory, err
}

// collectCommand collects command into an inventory. environ is the command's environment as its job runs it,
// before collection changes anything; the process environment holds the same values while it runs.
func (s *Selector) collectCommand(ctx context.Context, options Options, command CallerCommand, environ []string) (Inventory, error) {
	mode := options.TestSkippingLevel
	commandPlatform, ok := s.platform.(CommandPlatform)
	if !ok {
		return Inventory{}, fmt.Errorf("select does not support platform %q", s.platform.Name())
	}
	collector, ok := s.framework.(CommandFramework)
	if !ok {
		return Inventory{}, fmt.Errorf("select does not support framework %q", s.framework.Name())
	}
	fw := s.framework
	telemetry.RecordCLICommandAttributes(s.telemetryClient, telemetry.CLICommandAttributes{
		Platform:         s.platform.Name(),
		Framework:        fw.Name(),
		TestSkippingMode: commandPlatform.CommandTestSkippingLevel(mode).String(),
	})
	checkout, err := repositoryCheckout()
	if err != nil {
		return Inventory{}, err
	}
	argv, job := command.Argv, command.Job
	identity := collectionIdentity()
	lockFiles, lockSHA256, err := lockFileDigest(options.LockFiles, commandPlatform.CommandLockFiles())
	if err != nil {
		return Inventory{}, err
	}
	env, excluded, setByProducer := environmentInputs(environ, producerVariables(ctx, commandPlatform))
	image := options.Image
	if image == "" {
		image = os.Getenv("CI_JOB_IMAGE")
	}
	inventory := Inventory{
		SchemaVersion: InventorySchemaVersion,
		Identity: InventoryIdentity{Repo: repositoryName(checkout.RepositoryURL), Commit: checkout.Tags[constants.GitCommitSHA],
			Job: job, EnvHash: command.EnvHash, Argv: argv, Cwd: filepath.ToSlash(filepath.Clean(command.Cwd))},
		CommandID: command.ID,
		Inputs: InventoryInputs{LockFiles: lockFiles, LockSHA256: lockSHA256, Image: image, Configurations: map[string]string{},
			Plugins: map[string]string{}, Env: env, EnvExcluded: excluded, EnvSetByProducer: setByProducer},
		Producer: InventoryProducer{Name: "ddtest", Version: buildinfo.CurrentVersion(), CreatedAt: time.Now().UTC().Format(time.RFC3339)},
		Datadog: InventoryDatadog{Framework: fw.Name(), Service: runmetadata.ResolveServiceName(checkout.RepositoryURL),
			Env: commandPlatform.CommandEnvironmentName(), TestLevel: commandPlatform.CommandTestSkippingLevel(mode).String(),
			Variables: identity, Git: checkout.Tags},
		Errors: []string{},
	}
	inventory.Identity.Runner = command.Runner
	frameworkArgs, runsFramework := commandPlatform.FrameworkArguments(fw.Name(), argv)
	if command.Runner != nil {
		if inventory.Identity.Cwd != "." {
			inventory.Errors = append(inventory.Errors, "collection supports commands that run at the repository root only")
		} else {
			inventory.Errors = append(inventory.Errors, s.collectInRunner(ctx, &inventory, commandPlatform, collector, *command.Runner, mode, checkout.RepositoryURL)...)
		}
		if settings.GetStrictDiscovery() && len(inventory.Errors) > 0 {
			return Inventory{}, fmt.Errorf("%s", strings.Join(inventory.Errors, "; "))
		}
	} else if inventory.Identity.Cwd != "." {
		inventory.Errors = append(inventory.Errors, "collection supports commands that run at the repository root only")
	} else if !runsFramework {
		inventory.Errors = append(inventory.Errors, "command planning requires a "+fw.Name()+" invocation")
	} else if reason := suitePlanningPolicy(identity); reason != "" {
		inventory.Errors = append(inventory.Errors, reason)
	} else {
		inventory.Identity.PytestConfig = fileDigest(collector.CommandConfigFile(append(inheritedFrameworkArgs(), frameworkArgs...)))
		collected, collectErr := collector.DiscoverCommand(ctx, argv, framework.RuntimeOptions{})
		// The command may install dependencies as it starts, as uv run does, so the packages are listed after it ran.
		packages, packagesErr := commandPlatform.CommandPackages(ctx, argv, fw.Name(), collector.CommandPluginGroup())
		if packagesErr != nil {
			inventory.Errors = append(inventory.Errors, "installed packages unavailable: "+packagesErr.Error())
		} else {
			inventory.Inputs.VenvSHA256 = sha256Hex([]byte(strings.Join(packages.Distributions, "\n")))
			inventory.Inputs.Plugins = packages.Plugins
		}
		if collectErr != nil {
			if settings.GetStrictDiscovery() {
				return Inventory{}, fmt.Errorf("full discovery failed: %w", collectErr)
			}
			inventory.Errors = append(inventory.Errors, "full discovery failed: "+collectErr.Error())
		} else {
			tags, configErr := commandPlatform.CommandConfigurations(ctx, argv)
			if configErr != nil {
				inventory.Errors = append(inventory.Errors, "runtime configuration unavailable: "+configErr.Error())
			} else {
				inventory.Inputs.Configurations = tags
			}
			inventory.Tests = collected
			if len(collected) == 0 {
				inventory.Errors = append(inventory.Errors, "full discovery returned no tests")
			}
			inventory.UnskippableFiles = unskippableFiles(fw, candidateTestFiles(collected))
			if settings.GetStrictDiscovery() && len(inventory.Errors) > 0 {
				return Inventory{}, fmt.Errorf("%s", strings.Join(inventory.Errors, "; "))
			}
		}
	}
	inventory.Complete = len(inventory.Errors) == 0
	if err := inventory.seal(); err != nil {
		return Inventory{}, err
	}
	return inventory, ctx.Err()
}

// collectInRunner collects a command that runs its tests in a repository runner's environment. The runner prepares
// the environment and runs ddtest's worker there, which reports what the command runs with: its interpreter's
// runtime and packages, and the identity and skipping controls its environment sets, which the inventory records
// instead of ddtest's own. It returns the collection's errors.
func (s *Selector) collectInRunner(ctx context.Context, inventory *Inventory, commandPlatform CommandPlatform, collector CommandFramework, reference RunnerReference, mode settings.TestSkippingLevel, repositoryURL string) []string {
	runner, err := s.runner()
	if err != nil {
		return []string{err.Error()}
	}
	invocation, err := runner.resolve(ctx, reference)
	if err != nil {
		return []string{err.Error()}
	}
	frameworkArgs, runsFramework := commandPlatform.FrameworkArguments(s.framework.Name(), invocation.Argv)
	if !runsFramework {
		return []string{"command planning requires a " + s.framework.Name() + " invocation; the runner runs " + strconv.Quote(invocation.Command)}
	}
	// The worker reports the identity variables and the framework options the runner gives the command.
	variables := append(slices.Clone(inventoryIdentityVariables), "PYTEST_ADDOPTS")
	collection, err := runner.collect(ctx, invocation, s.framework.Name(), collector.CommandPluginGroup(), variables)
	if err != nil {
		return []string{"full discovery failed: " + err.Error()}
	}
	inventory.Inputs.VenvSHA256 = sha256Hex([]byte(strings.Join(collection.Packages.Distributions, "\n")))
	inventory.Inputs.Plugins = collection.Packages.Plugins
	// The measured runtime is checked against the environment before any runtime tags name the workers' runtime.
	if measured := collection.RuntimeTags["runtime.version"]; !runnerVersionMatches(measured, invocation.RuntimeVersion) {
		return []string{fmt.Sprintf("the runner environment declares runtime %s, but its command collects with %s %s", invocation.RuntimeVersion, collection.RuntimeTags["runtime.name"], measured)}
	}
	var problems []string
	withExactEnvironment(variables, collection.Variables, func() {
		identity := collectionIdentity()
		inventory.Datadog.Variables = identity
		inventory.Datadog.Service = runmetadata.ResolveServiceName(repositoryURL)
		inventory.Datadog.Env = commandPlatform.CommandEnvironmentName()
		inventory.Datadog.TestLevel = commandPlatform.CommandTestSkippingLevel(mode).String()
		inventory.Identity.PytestConfig = fileDigest(collector.CommandConfigFile(append(inheritedFrameworkArgs(), frameworkArgs...)))
		if reason := suitePlanningPolicy(identity); reason != "" {
			problems = append(problems, reason)
		}
		tags, err := commandPlatform.MeasuredCommandConfigurations(collection.RuntimeTags)
		if err != nil {
			problems = append(problems, "runtime configuration unavailable: "+err.Error())
		} else {
			inventory.Inputs.Configurations = tags
		}
	})
	inventory.Tests = collection.Tests
	if len(collection.Tests) == 0 {
		problems = append(problems, "full discovery returned no tests")
	}
	inventory.UnskippableFiles = unskippableFiles(s.framework, candidateTestFiles(collection.Tests))
	return problems
}

// inheritedFrameworkArgs are the arguments pytest reads from PYTEST_ADDOPTS before the command's own.
func inheritedFrameworkArgs() []string {
	args, err := shellquote.Split(os.Getenv("PYTEST_ADDOPTS"))
	if err != nil {
		return nil
	}
	return args
}

// collectionIdentity reads the allowlisted variables of the collection environment.
func collectionIdentity() map[string]string {
	identity := map[string]string{}
	for _, key := range inventoryIdentityVariables {
		if value, exists := os.LookupEnv(key); exists {
			identity[key] = value
		}
	}
	return identity
}

// perRunVariables are the variables that change on every run, rerun or commit of the same job: the CI's run,
// build, job and pipeline IDs, numbers, attempts and URLs, the files a CI runner creates for each step, the commit's
// SHA, message and author, and the session ID the Go tracer sets when ddtest starts. Hashing them would give every
// run or every commit its own environment key, so they are left out of it and listed instead.
var perRunVariables = []string{
	"_DD_ROOT_GO_SESSION_ID",
	"DD_GIT_COMMIT_SHA", "DD_GIT_COMMIT_MESSAGE", "DD_GIT_COMMIT_HEAD_SHA", "DD_GIT_COMMIT_HEAD_MESSAGE",
	"DD_GIT_COMMIT_AUTHOR_NAME", "DD_GIT_COMMIT_AUTHOR_EMAIL", "DD_GIT_COMMIT_AUTHOR_DATE",
	"DD_GIT_COMMIT_COMMITTER_NAME", "DD_GIT_COMMIT_COMMITTER_EMAIL", "DD_GIT_COMMIT_COMMITTER_DATE", "DD_GIT_PULL_REQUEST_BASE_BRANCH_SHA",
	// GitHub Actions
	"GITHUB_RUN_ID", "GITHUB_RUN_NUMBER", "GITHUB_RUN_ATTEMPT", "JOB_CHECK_RUN_ID", "RUNNER_TRACKING_ID", "GITHUB_SHA", "GITHUB_WORKFLOW_SHA",
	"GITHUB_ENV", "GITHUB_OUTPUT", "GITHUB_PATH", "GITHUB_STATE", "GITHUB_STEP_SUMMARY",
	// GitLab
	"CI_PIPELINE_ID", "CI_PIPELINE_IID", "CI_PIPELINE_URL", "CI_PIPELINE_CREATED_AT", "CI_JOB_ID", "CI_JOB_URL",
	"CI_JOB_STARTED_AT", "CI_CONCURRENT_ID", "CI_CONCURRENT_PROJECT_ID", "CI_COMMIT_SHA", "CI_COMMIT_SHORT_SHA",
	"CI_COMMIT_BEFORE_SHA", "CI_COMMIT_MESSAGE", "CI_COMMIT_TITLE", "CI_COMMIT_DESCRIPTION", "CI_COMMIT_TIMESTAMP", "CI_COMMIT_AUTHOR",
	"CI_MERGE_REQUEST_DIFF_BASE_SHA", "CI_MERGE_REQUEST_SOURCE_BRANCH_SHA", "CI_MERGE_REQUEST_TARGET_BRANCH_SHA",
	// Buildkite
	"BUILDKITE_BUILD_ID", "BUILDKITE_BUILD_NUMBER", "BUILDKITE_BUILD_URL", "BUILDKITE_JOB_ID", "BUILDKITE_AGENT_ID",
	"BUILDKITE_COMMIT", "BUILDKITE_MESSAGE", "BUILDKITE_BUILD_AUTHOR", "BUILDKITE_BUILD_AUTHOR_EMAIL",
	"BUILDKITE_BUILD_CREATOR", "BUILDKITE_BUILD_CREATOR_EMAIL",
	// CircleCI
	"CIRCLE_WORKFLOW_ID", "CIRCLE_WORKFLOW_JOB_ID", "CIRCLE_WORKFLOW_WORKSPACE_ID", "CIRCLE_BUILD_NUM", "CIRCLE_BUILD_URL",
	"CIRCLE_PIPELINE_ID", "CIRCLE_PIPELINE_NUMBER", "CIRCLE_SHA1",
	// Jenkins
	"BUILD_ID", "BUILD_NUMBER", "BUILD_URL", "BUILD_TAG", "RUN_DISPLAY_URL", "EXECUTOR_NUMBER",
	"GIT_COMMIT", "GIT_PREVIOUS_COMMIT", "GIT_PREVIOUS_SUCCESSFUL_COMMIT",
	// Azure Pipelines
	"BUILD_BUILDID", "BUILD_BUILDNUMBER", "SYSTEM_JOBID", "SYSTEM_TASKINSTANCEID", "SYSTEM_TIMELINEID",
	"BUILD_SOURCEVERSION", "BUILD_SOURCEVERSIONMESSAGE", "SYSTEM_PULLREQUEST_SOURCECOMMITID",
	// Travis CI
	"TRAVIS_BUILD_ID", "TRAVIS_BUILD_NUMBER", "TRAVIS_BUILD_WEB_URL", "TRAVIS_JOB_ID", "TRAVIS_JOB_NUMBER", "TRAVIS_JOB_WEB_URL",
	"TRAVIS_COMMIT", "TRAVIS_COMMIT_MESSAGE", "TRAVIS_COMMIT_RANGE", "TRAVIS_PULL_REQUEST_SHA",
	// AppVeyor
	"APPVEYOR_BUILD_ID", "APPVEYOR_BUILD_NUMBER", "APPVEYOR_BUILD_VERSION", "APPVEYOR_JOB_ID", "APPVEYOR_JOB_NUMBER",
	"APPVEYOR_REPO_COMMIT", "APPVEYOR_REPO_COMMIT_MESSAGE", "APPVEYOR_REPO_COMMIT_MESSAGE_EXTENDED",
	"APPVEYOR_REPO_COMMIT_AUTHOR", "APPVEYOR_REPO_COMMIT_AUTHOR_EMAIL", "APPVEYOR_REPO_COMMIT_TIMESTAMP",
	// Bitbucket, Bitrise, Buddy, Codefresh, Drone
	"BITBUCKET_BUILD_NUMBER", "BITBUCKET_PIPELINE_UUID", "BITBUCKET_STEP_UUID", "BITBUCKET_COMMIT",
	"BITRISE_BUILD_NUMBER", "BITRISE_BUILD_SLUG", "BITRISE_BUILD_URL", "BITRISE_GIT_COMMIT", "BITRISE_GIT_MESSAGE", "GIT_CLONE_COMMIT_HASH",
	"BUDDY_EXECUTION_ID", "BUDDY_EXECUTION_URL", "BUDDY_EXECUTION_REVISION", "BUDDY_EXECUTION_REVISION_MESSAGE",
	"BUDDY_EXECUTION_REVISION_COMMITTER_NAME", "BUDDY_EXECUTION_REVISION_COMMITTER_EMAIL",
	"CF_BUILD_ID", "CF_BUILD_URL", "CF_REVISION", "CF_COMMIT_MESSAGE", "CF_COMMIT_AUTHOR",
	"DRONE_BUILD_NUMBER", "DRONE_BUILD_LINK", "DRONE_COMMIT_SHA", "DRONE_COMMIT_MESSAGE", "DRONE_COMMIT_BEFORE",
	"DRONE_COMMIT_AFTER", "DRONE_COMMIT_AUTHOR", "DRONE_COMMIT_AUTHOR_EMAIL",
}

// secretNameParts are the parts of a variable name that mark a secret. Secrets are never recorded, not even hashed.
var secretNameParts = []string{"TOKEN", "SECRET", "PASSWORD", "PASSWD", "CREDENTIAL", "APIKEY", "PRIVATE"}

func isSecretVariable(name string) bool {
	upper := strings.ToUpper(name)
	for _, part := range strings.Split(upper, "_") {
		if part == "KEY" || part == "AUTH" || part == "PAT" {
			return true
		}
	}
	for _, part := range secretNameParts {
		if strings.Contains(upper, part) {
			return true
		}
	}
	return false
}

// producerVariables are the variables collection sets for the command it runs.
func producerVariables(ctx context.Context, commandPlatform CommandPlatform) []string {
	names := []string{"DD_INSTRUMENTATION_TELEMETRY_ENABLED"}
	names = append(names, slices.Collect(maps.Keys(discovery.BaseEnv()))...)
	if env, err := commandPlatform.DiscoveryEnv(ctx, framework.FullDiscovery, framework.RuntimeOptions{}); err == nil {
		names = append(names, slices.Collect(maps.Keys(env))...)
	}
	return names
}

// environmentInputs records every variable of environ as its name and the sha256 of its value. Per-run CI
// variables are left out and listed in excluded. Secrets are left out and listed with the variables collection
// sets in setByProducer; a producer-set variable the environment also sets keeps its hashed value, since
// collection adds to it.
func environmentInputs(environ []string, producer []string) (env map[string]string, excluded, setByProducer []string) {
	env, excludedSet, producerSet := map[string]string{}, map[string]bool{}, map[string]bool{}
	for _, name := range producer {
		producerSet[name] = true
	}
	for _, entry := range environ {
		name, value, ok := strings.Cut(entry, "=")
		if !ok || name == "" {
			continue
		}
		switch {
		case isSecretVariable(name):
			producerSet[name] = true
		case slices.Contains(perRunVariables, name):
			excludedSet[name] = true
		default:
			env[name] = "sha256:" + sha256Hex([]byte(value))
		}
	}
	return env, slices.Sorted(maps.Keys(excludedSet)), slices.Sorted(maps.Keys(producerSet))
}

// lockFileDigest hashes the lock files a job installs from: the explicit files, or the platform's lock files found
// at the repository root, the working directory. Files are recorded relative to it, as changed-file lists name them;
// a file outside the repository is an error. The digest is the sha256 of a single file, the sha256 of the canonical JSON of each
// file's sha256 for several, and "none" without one.
func lockFileDigest(explicit []string, patterns []string) ([]string, string, error) {
	files := slices.Clone(explicit)
	if len(files) == 0 {
		for _, pattern := range patterns {
			matches, err := filepath.Glob(pattern)
			if err != nil {
				return nil, "", err
			}
			files = append(files, matches...)
		}
	}
	cwd, err := os.Getwd()
	if err != nil {
		return nil, "", err
	}
	digests := map[string]string{}
	for _, file := range files {
		relative := filepath.Clean(file)
		if filepath.IsAbs(relative) {
			if relative, err = filepath.Rel(cwd, relative); err != nil {
				return nil, "", fmt.Errorf("lock file %q: %w", file, err)
			}
		}
		if !filepath.IsLocal(relative) {
			return nil, "", fmt.Errorf("lock file %q is outside the repository", file)
		}
		data, err := os.ReadFile(relative)
		if err != nil {
			return nil, "", fmt.Errorf("read lock file: %w", err)
		}
		digests[filepath.ToSlash(relative)] = sha256Hex(data)
	}
	names := slices.Sorted(maps.Keys(digests))
	switch len(names) {
	case 0:
		return []string{}, "none", nil
	case 1:
		return names, digests[names[0]], nil
	}
	digest, err := canonicalSHA256(digests)
	return names, digest, err
}

// fileDigest names file and hashes its bytes, or is empty without a file.
func fileDigest(file string) InventoryFileDigest {
	if file == "" {
		return InventoryFileDigest{}
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return InventoryFileDigest{File: file}
	}
	return InventoryFileDigest{File: file, SHA256: sha256Hex(data)}
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// repositoryName is the repository URL as host and path, such as github.com/acme/widgets, without the scheme,
// credentials, port separator of scp-like URLs or the .git suffix.
func repositoryName(repositoryURL string) string {
	name := git.FilterSensitiveInfo(strings.TrimSpace(repositoryURL))
	if scheme, rest, ok := strings.Cut(name, "://"); ok && !strings.Contains(scheme, "/") {
		name = rest
	} else if user, rest, ok := strings.Cut(name, "@"); ok && !strings.Contains(user, "/") {
		name = strings.Replace(rest, ":", "/", 1)
	}
	if _, rest, ok := strings.Cut(name, "@"); ok {
		name = rest
	}
	return strings.TrimSuffix(strings.TrimRight(name, "/"), ".git")
}

func majorMinor(version string) string {
	parts := strings.Split(version, ".")
	if len(parts) >= 2 {
		return strings.Join(parts[:2], ".")
	}
	return version
}

// unskippableFiles runs the source checks for unskippable markers where the sources are, at collection.
func unskippableFiles(fw framework.Framework, files []string) []string {
	marked := []string{}
	for _, file := range files {
		if fw.HasUnskippableMarker(file) {
			marked = append(marked, file)
		}
	}
	return marked
}

// candidateTestFiles are the source files of the collected tests, sorted.
func candidateTestFiles(tests []testoptimization.Test) []string {
	files := map[string]bool{}
	for _, test := range tests {
		if test.SuiteSourceFile != "" {
			files[test.SuiteSourceFile] = true
		}
	}
	return append([]string{}, slices.Sorted(maps.Keys(files))...)
}

// collectedCheckout is the checkout a collection reads: its git values as requests send them.
type collectedCheckout struct {
	RepositoryURL string
	Tags          map[string]string
}

// repositoryCheckout reads the checkout identity requests use, and requires the repository root.
func repositoryCheckout() (collectedCheckout, error) {
	metadata, err := git.GetLocalGitData()
	if err != nil {
		return collectedCheckout{}, fmt.Errorf("read checkout metadata: %w", err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return collectedCheckout{}, err
	}
	sourceRoot, err := filepath.EvalSymlinks(metadata.SourceRoot)
	if err != nil {
		return collectedCheckout{}, err
	}
	cwd, err = filepath.EvalSymlinks(cwd)
	if err != nil {
		return collectedCheckout{}, err
	}
	if cwd != sourceRoot {
		return collectedCheckout{}, fmt.Errorf("run select from the repository root")
	}

	selected := environment.GetGitCheckoutTags()
	tags := map[string]string{}
	for _, key := range inventoryGitTags {
		tags[key] = selected[key]
	}
	return collectedCheckout{RepositoryURL: tags[constants.GitRepositoryURL], Tags: tags}, nil
}

// gitMetadataUploadTimeout bounds how long collection waits for the git metadata upload, as plan does.
const gitMetadataUploadTimeout = time.Minute

// startGitMetadataUpload uploads the checkout's git metadata, while collection runs, when a Datadog API key is set.
// The upload takes its connection first; then DD_API_KEY leaves the process environment, so the commands
// collection runs, which run repository code, never see the key. The returned channel closes when the upload ends,
// and restore puts DD_API_KEY back. A failed upload is a warning, as it is for plan.
func startGitMetadataUpload() (done <-chan struct{}, restore func()) {
	finished := make(chan struct{})
	apiKey, exists := os.LookupEnv(constants.APIKeyEnvironmentVariable)
	if apiKey == "" {
		slog.Debug("No Datadog API key; collect uploads no git metadata")
		close(finished)
		return finished, func() {}
	}
	client := testoptimization.NewTestOptimizationClient()
	connected := client.Connect()
	_ = os.Unsetenv(constants.APIKeyEnvironmentVariable)
	restore = func() {
		if exists {
			_ = os.Setenv(constants.APIKeyEnvironmentVariable, apiKey)
		}
	}
	if !connected {
		slog.Warn("Failed to upload git metadata: no Datadog connection")
		close(finished)
		return finished, restore
	}
	go func() {
		defer close(finished)
		bytes, err := client.UploadRepositoryChanges()
		if err != nil {
			slog.Warn("Failed to upload git metadata", "error", err)
			return
		}
		slog.Debug("Uploaded git metadata", "bytes", bytes)
	}()
	return finished, restore
}

func waitGitMetadataUpload(done <-chan struct{}) {
	select {
	case <-done:
	case <-time.After(gitMetadataUploadTimeout):
		slog.Warn("Timed out waiting for the git metadata upload")
	}
}
