package cmd

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"sync"
	"time"

	"github.com/DataDog/ddtest/internal/buildinfo"
	"github.com/DataDog/ddtest/internal/constants"
	"github.com/DataDog/ddtest/internal/environment"
	"github.com/DataDog/ddtest/internal/errcode"
	"github.com/DataDog/ddtest/internal/framework"
	"github.com/DataDog/ddtest/internal/git"
	"github.com/DataDog/ddtest/internal/planner"
	"github.com/DataDog/ddtest/internal/platform"
	"github.com/DataDog/ddtest/internal/runmetadata"
	"github.com/DataDog/ddtest/internal/runner"
	"github.com/DataDog/ddtest/internal/selection"
	"github.com/DataDog/ddtest/internal/settings"
	"github.com/DataDog/ddtest/internal/telemetry"
	"github.com/DataDog/ddtest/internal/utils"
	"github.com/kballard/go-shellquote"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

// defaultParallelism stores the computed default at init time for CLI flags
var defaultParallelism = settings.DefaultParallelism()

var rootCmd = &cobra.Command{
	Use:   "ddtest",
	Short: "A test runner from Datadog",
	Long: `Command line tool for running tests with Datadog Test Optimization.

Start here:

  cd <repository>
  ddtest onboard

The onboard command detects the test and CI setup, explains the required
changes, points to local verification, and tells you when human action is needed.
Coding agents: each onboard/testdrive result is one bounded document; read it
whole, without head, tail or other truncation.`,
	Version:           buildinfo.CurrentVersion(),
	PersistentPreRunE: runPersistentPreRun,
}

var (
	// planCommand plans the project's tests, or with options.Inventories the tests the inventories of a job's
	// commands collected, without discovering them.
	planCommand = func(ctx context.Context, telemetryClient telemetry.Client, options selection.PlanOptions) error {
		p, fw, err := resolveTestEnvironment(errcode.PlanPlatformDetectionFailed, errcode.PlanFrameworkDetectionFailed)
		if err != nil {
			return err
		}
		plan := planner.NewWithTelemetry(p, fw, telemetryClient)
		if len(options.Inventories) > 0 {
			options.Framework = fw.Name()
			collected, err := selection.PlanningTests(options)
			if err != nil {
				return errcode.WithCode(errcode.PlanInventoryInvalid, err)
			}
			plan.WithCollectedTests(collected)
		}
		return plan.Plan(ctx)
	}
	newRunner = func(ctx context.Context, telemetryClient telemetry.Client) (runner.Runner, error) {
		p, fw, err := resolveTestEnvironment(errcode.RunPlatformDetectionFailed, errcode.RunFrameworkDetectionFailed)
		if err != nil {
			return nil, err
		}
		return runner.NewWithTelemetry(p, fw, telemetryClient), nil
	}
	detectPlatform     = platform.DetectPlatform
	newTelemetryClient = createTelemetryClient
	exitProcess        = os.Exit
)

var planCmd = &cobra.Command{
	Use:   "plan [test-pattern ...]",
	Short: "Prepare test optimization data",
	Long: fmt.Sprintf(
		"Discovers test files and calculates the percentage of tests that can be skipped using Datadog's Test Impact Analysis. Outputs results to %s and %s. Optional files, directories, or glob patterns narrow framework discovery; quote globs to prevent shell expansion.\n\nWith --inventory, plan splits the tests that ddtest collect wrote to the job's inventories instead of discovering them, and takes the test level from them; it runs no discovery and no test command. Supports Python with pytest.",
		constants.TestFilesOutputPath,
		constants.SkippablePercentageOutputPath,
	),
	Args: validatePlanArguments,
	Run:  runPlanCommand,
}

var selectCmd = &cobra.Command{
	Use:   "select",
	Short: "Decide which CI test commands can skip",
	Long: `Finds the CI test commands that Test Impact Analysis lets you skip, and writes the decisions as JSON to --output.

By default, select collects your project's test command the way CI runs it. Collection imports your modules, but it never runs a test.

With --commands, select decides every command in a commands file, each in its own job's environment. A job skips only when all of its commands can.

With --inventory, select decides from inventories that ddtest collect wrote, so it needs no checkout.

Supports Python with pytest.`,
	Args: validateSelectArguments,
	Run:  runSelectCommand,
}

var collectCmd = &cobra.Command{
	Use:   "collect",
	Short: "Collect the project's test command into an inventory",
	Long: `Collects your project's test command the way CI runs it, and writes it to --output as a gzipped inventory. The inventory holds every test the command runs, the identity its tests report to Datadog and fingerprints of its environment. Collection imports your modules, but it never runs a test.

collect prints the inventory's keys. They find the inventory again for the same command and environment, on this commit or any other.

With --commands, collect collects every command in a commands file, each in its own job's environment, and writes one inventory per command to --output-dir.

Run ddtest select --inventory to decide from inventories where there is no checkout.

With DD_API_KEY set, collect uploads the checkout's git metadata to Datadog, which select --inventory needs. The commands it runs never see the key. Without the key, collect sends nothing to Datadog.

Supports Python with pytest.`,
	Args: validateCollectArguments,
	Run:  runCollectCommand,
}

var fingerprintCmd = &cobra.Command{
	Use:   "fingerprint",
	Short: "Print the keys of the inventory collect would write, without collecting",
	Long: `Computes the keys of the inventory that ddtest collect writes for your project's test command, and prints them as collect does. fingerprint reads the files and runs the interpreter probes that collect hashes, but it doesn't run the command, so it takes seconds and collects no tests.

Look up the environment key among your stored inventories: on a miss, or when ddtest select --inventory --changed-files marks the job's inventory stale, run ddtest collect again.

With --commands, fingerprint prints the keys of every command in a commands file, each in its own job's environment.

fingerprint fails when a probe fails, or when a command that runs through uv run would first install its environment; run uv sync, or the job's setup, first. It writes no file and sends nothing to Datadog.

Supports Python with pytest.`,
	Args: validateFingerprintArguments,
	Run:  runFingerprintCommand,
}

var runCmd = &cobra.Command{
	Use:   "run [test-pattern ...]",
	Short: "Run tests using test optimization",
	Long:  "Runs tests using Datadog Test Optimization to execute only necessary test files based on code changes. Optional files, directories, or glob patterns narrow framework discovery and require that no saved plan exists; quote globs to prevent shell expansion.",
	Args:  usePositionalTestPatterns,
	Run:   runTestCommand,
}

func usePositionalTestPatterns(cmd *cobra.Command, args []string) error {
	if len(args) == 0 {
		return nil
	}
	if cmd.Name() == "run" {
		if _, err := os.Stat(constants.ParallelRunnersOutputPath); err == nil {
			arguments := shellquote.Join(args...)
			return fmt.Errorf("you called `ddtest run %s`, but a saved plan already exists; run `ddtest plan %s` to replace it, then `ddtest run`", arguments, arguments)
		} else if !os.IsNotExist(err) {
			return fmt.Errorf("cannot check saved plan: %w", err)
		}
	}

	pattern, err := utils.ParseTestSelection(args)
	if err != nil {
		return err
	}
	settings.Get().TestsSelectionPattern = pattern
	return nil
}

type persistentFlagBinding struct {
	configKey string
	flagName  string
}

var rootPersistentFlagBindings = []persistentFlagBinding{
	{configKey: "platform", flagName: "platform"},
	{configKey: "framework", flagName: "framework"},
	{configKey: "min_parallelism", flagName: "min-parallelism"},
	{configKey: "max_parallelism", flagName: "max-parallelism"},
	{configKey: "parallel_runner_overhead", flagName: "ci-job-overhead"},
	{configKey: "target_time", flagName: "target-time"},
	{configKey: "worker_env", flagName: "worker-env"},
	{configKey: "ci_node", flagName: "ci-node"},
	{configKey: "ci_node_workers", flagName: "ci-node-workers"},
	{configKey: "command", flagName: "command"},
	{configKey: "vitest_config", flagName: "vitest-config"},
	{configKey: "tests_location", flagName: "tests-location"},
	{configKey: "tests_exclude_pattern", flagName: "tests-exclude-pattern"},
	{configKey: "test_discovery_cache", flagName: "test-discovery-cache"},
	{configKey: "durations_file", flagName: "durations-file"},
	{configKey: "split_files_over", flagName: "split-files-over"},
	{configKey: "test_skipping_mode", flagName: "test-skipping-mode"},
	{configKey: "force_full_test_discovery", flagName: "force-full-test-discovery"},
	{configKey: "strict_discovery", flagName: "strict-discovery"},
	{configKey: "runtime_tags", flagName: "runtime-tags"},
}

// runPersistentFlagBindings are the flags only ddtest run has.
var runPersistentFlagBindings = []persistentFlagBinding{
	{configKey: "record_payloads", flagName: "record-payloads"},
	{configKey: "record_payloads_upstream", flagName: "record-payloads-upstream"},
}

func init() {
	rootCmd.SetVersionTemplate("{{ .Version }}\n")

	rootCmd.PersistentFlags().String("platform", "", "Language of the tests: "+strings.Join(platform.Names(), ", ")+" (auto-detected when omitted). Not the CI provider: select that with --ci-provider")
	rootCmd.PersistentFlags().String("framework", "", "Test framework to use (auto-detected when omitted)")
	rootCmd.PersistentFlags().Int("min-parallelism", defaultParallelism, "Minimum number of parallel test processes (default: number of physical CPUs)")
	rootCmd.PersistentFlags().Int("max-parallelism", defaultParallelism, "Maximum number of parallel test processes (default: number of physical CPUs)")
	rootCmd.PersistentFlags().String("ci-job-overhead", settings.DefaultParallelRunnerOverhead().String(), "Modeled overhead for adding one more CI job / parallel runner (for example, 25s, 1m, 1500ms, or 0s to disable the bias). Increase it to use fewer CI jobs; decrease it to prefer faster wall time")
	rootCmd.PersistentFlags().String("target-time", settings.DefaultTargetTime().String(), "Target wall time for selected CI job / parallel runner split (for example, 10m, 300s, 1500ms, or 0s to disable the target)")
	rootCmd.PersistentFlags().String("worker-env", "", "Worker environment configuration")
	rootCmd.PersistentFlags().Int("ci-node", -1, "CI node index to run (0-indexed; default: -1 disables CI-node mode)")
	rootCmd.PersistentFlags().String("ci-node-workers", "1", `Number of parallel workers per CI node (positive integer or "ncpu"; default: 1)`)
	rootCmd.PersistentFlags().String("command", "", "Test command that ddtest should wrap")
	rootCmd.PersistentFlags().String("vitest-config", "", "Vitest configuration file for discovery and execution (defaults to Vitest config discovery)")
	rootCmd.PersistentFlags().String("tests-location", "", "Glob pattern used to discover test files")
	rootCmd.PersistentFlags().String("tests-exclude-pattern", "", "Glob pattern used to exclude test files from discovery")
	rootCmd.PersistentFlags().String("test-discovery-cache", "", "Path to a restored test discovery cache file to import before planning")
	rootCmd.PersistentFlags().String("durations-file", "", "Plan with the durations in this JSON file instead of fetching them from Datadog; its test_suites section maps modules to suites to their source_file and p50/p90 nanoseconds, and its files section maps test files to their tests' nanoseconds (see --split-files-over)")
	rootCmd.PersistentFlags().String("split-files-over", "0s", "Split each test file expected to take longer than this, and whose tests the files section of --durations-file lists, into parts of its tests for different CI nodes (for example, 30s; 0s disables it)")
	rootCmd.PersistentFlags().String("test-skipping-mode", "test", `TIA skipping granularity for Ruby and Python ("test" or "suite"; invalid values fall back to "test")`)
	rootCmd.PersistentFlags().Bool("force-full-test-discovery", false, "Force full test discovery when the framework supports it")
	rootCmd.PersistentFlags().Bool("strict-discovery", false, "Fail planning when full test discovery fails")
	rootCmd.PersistentFlags().String("runtime-tags", "", "JSON string to override runtime tags (e.g. '{\"os.platform\":\"linux\",\"runtime.version\":\"3.2.0\"}')")
	if err := bindPersistentFlags(rootCmd, rootPersistentFlagBindings); err != nil {
		fmt.Fprintf(os.Stderr, "Error binding CLI flags: %v\n", err)
		os.Exit(1)
	}

	addPlanFlags(planCmd)
	runCmd.PersistentFlags().String("record-payloads", "", "Save the workers' Test Optimization payloads as files in this directory instead of sending them to Datadog")
	runCmd.PersistentFlags().String("record-payloads-upstream", "", "With --record-payloads, the agent that gets every request the recorder doesn't record: an agent's URL (http://host:port, https://host:port or unix:///path), or none; by default the one the workers' environment names, if any")
	if err := bindPersistentFlags(runCmd, runPersistentFlagBindings); err != nil {
		fmt.Fprintf(os.Stderr, "Error binding CLI flags: %v\n", err)
		os.Exit(1)
	}

	addSelectFlags(selectCmd)
	addCollectFlags(collectCmd)
	addFingerprintFlags(fingerprintCmd)
	addRecordFlags(recordCmd)
	rootCmd.AddCommand(planCmd)
	rootCmd.AddCommand(collectCmd)
	rootCmd.AddCommand(fingerprintCmd)
	rootCmd.AddCommand(selectCmd)
	rootCmd.AddCommand(runCmd)
	rootCmd.AddCommand(recordCmd)
	rootCmd.AddCommand(onboardCmd)
	rootCmd.AddCommand(testdriveCmd)
	rootCmd.AddCommand(instrumentCmd)

	cobra.OnInitialize(settings.Init)
}

func bindPersistentFlags(cmd *cobra.Command, bindings []persistentFlagBinding) error {
	for _, binding := range bindings {
		flag := cmd.PersistentFlags().Lookup(binding.flagName)
		if flag == nil {
			return fmt.Errorf("flag %q not found", binding.flagName)
		}
		if err := viper.BindPFlag(binding.configKey, flag); err != nil {
			return fmt.Errorf("bind %s flag: %w", binding.flagName, err)
		}
	}
	return nil
}

func runPersistentPreRun(cmd *cobra.Command, _ []string) error {
	if cmd.Name() == "select" && len(selectInventories(cmd)) > 0 {
		// Selecting from inventories needs no checkout.
		return nil
	}
	if cmd == recordCmd {
		// The recorder reads no repository.
		return nil
	}
	if err := git.CheckAvailable(); err != nil {
		if cmd.Name() == "onboard" || cmd.Name() == "testdrive" {
			observeUsage(cmd, "blocked_environment", "preparation", "git_unavailable")
			agent, _ := cmd.Flags().GetBool("agent")
			if agent || cmd.Flags().Changed("format") {
				return protocolFailure(cmd, "preparation", "git_unavailable", err, nil)
			}
		}
		commandType, errorCode, ok := gitAvailabilityTelemetryContext(cmd)
		if !ok {
			return err
		}
		return runWithTelemetry(commandContext(cmd), commandType, func(telemetry.Client) error {
			return errcode.WithCode(errorCode, err)
		})
	}
	if cmd.Name() == "onboard" || cmd.Name() == "testdrive" {
		return locatePackage(cmd)
	}
	return nil
}

func gitAvailabilityTelemetryContext(cmd *cobra.Command) (telemetry.CLICommandType, errcode.Code, bool) {
	switch cmd.Name() {
	case string(telemetry.CLICommandPlan):
		return telemetry.CLICommandPlan, errcode.PlanGitUnavailable, true
	case string(telemetry.CLICommandRun):
		return telemetry.CLICommandRun, errcode.RunGitUnavailable, true
	case string(telemetry.CLICommandSelect):
		return telemetry.CLICommandSelect, errcode.SelectGitUnavailable, true
	default:
		return "", errcode.Unknown, false
	}
}

func runPlanCommand(cmd *cobra.Command, args []string) {
	ctx := commandContext(cmd)
	err := runWithTelemetry(ctx, telemetry.CLICommandPlan, func(telemetryClient telemetry.Client) error {
		options := selection.PlanOptions{Inventories: planInventories(cmd), ChangedFiles: selectFlag(cmd, "changed-files")}
		if cmd.Flags().Changed("test-skipping-mode") {
			options.TestSkippingLevel = settings.GetTestSkippingLevel()
		}
		return planCommand(ctx, telemetryClient, options)
	})
	if err != nil {
		slog.Error("Planner failed", "error", err)
		exitProcess(1)
		return
	}
}

func runSelectCommand(cmd *cobra.Command, args []string) {
	ctx := commandContext(cmd)
	err := runWithTelemetry(ctx, telemetry.CLICommandSelect, func(telemetryClient telemetry.Client) error {
		return runSelection(cmd, telemetryClient)
	})
	if err != nil {
		slog.Error("Selection failed", "error", err)
		exitProcess(1)
		return
	}
}

func runCollectCommand(cmd *cobra.Command, args []string) {
	if err := runCollection(cmd); err != nil {
		slog.Error("Collection failed", "error", err)
		exitProcess(1)
		return
	}
}

func runFingerprintCommand(cmd *cobra.Command, args []string) {
	if err := runFingerprint(cmd); err != nil {
		slog.Error("Fingerprint failed", "error", err)
		exitProcess(1)
		return
	}
}

func runTestCommand(cmd *cobra.Command, args []string) {
	ctx := commandContext(cmd)
	err := runWithTelemetry(ctx, telemetry.CLICommandRun, func(telemetryClient telemetry.Client) error {
		testRunner, err := newRunner(ctx, telemetryClient)
		if err != nil {
			return err
		}
		return testRunner.Run(ctx)
	})
	if err != nil {
		slog.Error("Runner failed", "error", err)
		exitProcess(1)
		return
	}
}

func commandContext(cmd *cobra.Command) context.Context {
	if ctx := cmd.Context(); ctx != nil {
		return ctx
	}
	return context.Background()
}

func createTelemetryClient() (telemetry.Client, error) {
	ciTags := environment.GetCITags()
	return telemetry.NewClient(telemetry.Config{
		ServiceName:    runmetadata.New(ciTags).Service,
		Environment:    os.Getenv("DD_ENV"),
		LibraryVersion: buildinfo.CurrentVersion(),
	})
}

func runWithTelemetry(ctx context.Context, commandType telemetry.CLICommandType, operation func(telemetry.Client) error) error {
	startTime := time.Now()
	telemetryClient, err := newTelemetryClient()
	if err != nil {
		slog.Debug("Failed to create telemetry client", "error", err)
		telemetryClient = telemetry.NoopClient()
	}
	commandTelemetryClient := telemetry.NewCLICommandAttributeTracker(telemetryClient)

	operationErr := operation(commandTelemetryClient)
	exitCode := 0
	if operationErr != nil {
		exitCode = 1
	}
	errorCode := errcode.CodeOf(operationErr)
	attributes := commandTelemetryClient.Attributes()
	telemetry.CLICommand(commandTelemetryClient, commandType, exitCode, errorCode, attributes)
	telemetry.CLICommandMs(commandTelemetryClient, commandType, exitCode, errorCode, attributes, time.Since(startTime))
	if err := commandTelemetryClient.Flush(context.WithoutCancel(ctx)); err != nil {
		slog.Debug("Failed to flush telemetry metrics", "error", err)
	}
	return operationErr
}

type commandSignalCancellation struct {
	signal os.Signal
}

func (c commandSignalCancellation) Error() string {
	return fmt.Sprintf("command cancelled by %s", c.signal)
}

func (c commandSignalCancellation) Signal() os.Signal {
	return c.signal
}

func commandSignalContext(parent context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(parent)
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, commandCancellationSignals()...)

	var stopSignalsOnce sync.Once
	stopSignals := func() {
		stopSignalsOnce.Do(func() {
			signal.Stop(signals)
		})
	}
	stop := func() {
		stopSignals()
		cancel(context.Canceled)
	}

	go func() {
		select {
		case receivedSignal := <-signals:
			stopSignals()
			cancel(commandSignalCancellation{signal: receivedSignal})
		case <-parent.Done():
			stopSignals()
			cancel(context.Cause(parent))
		case <-ctx.Done():
		}
	}()

	return ctx, stop
}

func Execute() error {
	ctx, stop := commandSignalContext(context.Background())
	defer stop()
	return executeWithUsage(ctx, rootCmd)
}

// Resolve selection once. Execution requires tracer prerequisites; planning
// can fall back to test-file discovery without an installed tracer.
func resolveTestEnvironment(platformCode, frameworkCode errcode.Code) (platform.Platform, framework.Framework, error) {
	p, err := detectPlatform()
	if err != nil {
		return nil, nil, errcode.WithCode(platformCode, fmt.Errorf("failed to detect platform: %w", err))
	}
	fw, err := p.DetectFramework()
	if err != nil {
		return nil, nil, errcode.WithCode(frameworkCode, fmt.Errorf("failed to detect framework: %w", err))
	}
	slog.Info("Platform selected", "platform", p.Name())
	slog.Info("Framework selected", "framework", fw.Name())
	return p, fw, nil
}
