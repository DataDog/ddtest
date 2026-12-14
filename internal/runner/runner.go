package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/DataDog/ddtest/internal/constants"
	ciUtils "github.com/DataDog/ddtest/internal/environment"
	"github.com/DataDog/ddtest/internal/errcode"
	"github.com/DataDog/ddtest/internal/framework"
	"github.com/DataDog/ddtest/internal/planner"
	"github.com/DataDog/ddtest/internal/platform"
	"github.com/DataDog/ddtest/internal/runmetadata"
	"github.com/DataDog/ddtest/internal/settings"
	"github.com/DataDog/ddtest/internal/telemetry"
)

type Runner interface {
	Run(ctx context.Context) error
}

type Planner interface {
	Plan(ctx context.Context) error
	LoadPlan() (planner.PlanMetadata, error)
	DistributeTestFiles(testFiles []string, parallelRunners int) [][]string
}

type TestRunner struct {
	platform        platform.Platform
	framework       framework.Framework
	planner         Planner
	telemetryClient telemetry.Client
	reportWriter    io.Writer
}

func New(p platform.Platform, fw framework.Framework) *TestRunner {
	return NewWithTelemetry(p, fw, telemetry.NoopClient())
}

// NewWithTelemetry creates a runner and planner that share one telemetry
// client for the lifetime of the command.
func NewWithTelemetry(p platform.Platform, fw framework.Framework, telemetryClient telemetry.Client) *TestRunner {
	runner := NewWithDependencies(
		p, fw,
		planner.NewWithTelemetry(p, fw, telemetryClient),
	)
	runner.telemetryClient = telemetryClient
	return runner
}

func NewWithDependencies(
	p platform.Platform,
	fw framework.Framework,
	testPlanner Planner,
) *TestRunner {
	runner := newTestRunnerWithDefaults()
	runner.platform = p
	runner.framework = fw
	runner.planner = testPlanner
	return runner
}

func newTestRunnerWithDefaults() *TestRunner {
	return &TestRunner{
		telemetryClient: telemetry.NoopClient(),
		reportWriter:    os.Stderr,
	}
}

func (tr *TestRunner) Run(ctx context.Context) error {
	// Check if parallel runners output file exists
	if _, err := os.Stat(constants.ParallelRunnersOutputPath); os.IsNotExist(err) {
		slog.Info("Test optimization planning data not found, running planning phase...")

		// Run Setup if the file doesn't exist
		if err := tr.planner.Plan(ctx); err != nil {
			return errcode.WithCode(errcode.RunPlanningFailed, fmt.Errorf("failed to run planning phase: %w", err))
		}
	} else if err != nil {
		return errcode.WithCode(errcode.RunPlanStatusCheckFailed, fmt.Errorf("failed to check parallel runners count at %s: %w", constants.ParallelRunnersOutputPath, err))
	}

	planMetadata, err := tr.planner.LoadPlan()
	if err != nil {
		slog.Error("Test optimization plan is not available", "error", err)
		return errcode.WithCode(errcode.RunPlanLoadFailed, fmt.Errorf("test optimization plan is not available: %w", err))
	}

	parallelRunners, err := readParallelRunnersCount()
	if err != nil {
		return err
	}
	slog.Info("Got parallel runners count", "parallelRunners", parallelRunners)

	// Parse worker environment variables if provided in settings
	workerEnvMap := settings.GetWorkerEnvMap()
	var recorder *payloadRecorder
	if payloadsDir := settings.GetRecordPayloads(); payloadsDir != "" {
		upstream, err := payloadsUpstream(settings.GetRecordPayloadsUpstream(), workerEnvMap)
		if err != nil {
			return err
		}
		recorder, err = startPayloadRecorder(payloadsDir, upstream)
		if err != nil {
			return err
		}
		recorder.pointWorkers(workerEnvMap, runtime.GOOS)
	}
	slog.Info("Worker environment variables", "workerEnvKeys", workerEnvKeys(workerEnvMap))

	detectedPlatform, framework := tr.platform, tr.framework
	applyPlanTestSkippingLevel(detectedPlatform, planMetadata)
	telemetry.RecordCLICommandAttributes(tr.telemetryClient, telemetry.CLICommandAttributes{
		Platform:         detectedPlatform.Name(),
		Framework:        framework.Name(),
		TestSkippingMode: detectedPlatform.TestSkippingLevel().String(),
	})
	runInfo := runmetadata.New(ciUtils.GetCITags())
	if planMetadata.IsZero() {
		planMetadata = planner.NewPlanMetadata(nil, detectedPlatform.Name(), framework.Name(), detectedPlatform.TestSkippingLevel())
	}

	ciNode := settings.GetCiNode()
	startTime := time.Now()
	executor := newTestExecutor(ctx, framework, workerEnvMap, tr.planner)
	var executionResult runExecutionResult
	if ciNode >= 0 {
		executionResult = executor.runCINode(ciNode, settings.GetCiNodeWorkers())
	} else if parallelRunners > 1 {
		executionResult = executor.runParallel()
	} else {
		executionResult = executor.runSequential()
	}
	if recorder != nil {
		executionResult.err = errors.Join(executionResult.err, recorder.stop(ctx))
	}

	if settings.GetReportEnabled() {
		printRunReport(tr.reportWriter, runReport{
			RunInfo:      runInfo,
			PlanMetadata: planMetadata,
			Execution:    executionResult.report,
			Duration:     time.Since(startTime),
			Err:          executionResult.err,
		})
	}
	return executionResult.err
}

// applyPlanTestSkippingLevel makes the workers skip at the level the saved plan asked Datadog about and split
// at, which can differ from this process's default: plan --inventory takes it from the inventory.
func applyPlanTestSkippingLevel(p platform.Platform, plan planner.PlanMetadata) {
	level := settings.TestSkippingLevel(plan.TestSkippingLevel)
	settable, ok := p.(interface {
		SetTestSkippingLevel(settings.TestSkippingLevel)
	})
	if !ok || (level != settings.TestSkippingLevelSuite && level != settings.TestSkippingLevelTest) || level == p.TestSkippingLevel() {
		return
	}
	slog.Info("Using the saved plan's test skipping level", "testSkippingLevel", level, "defaultTestSkippingLevel", p.TestSkippingLevel())
	settable.SetTestSkippingLevel(level)
}

func readParallelRunnersCount() (int, error) {
	runnersData, err := os.ReadFile(constants.ParallelRunnersOutputPath)
	if err != nil {
		return 0, errcode.WithCode(errcode.RunParallelRunnersReadFailed, fmt.Errorf("failed to read parallel runners count from %s: %w", constants.ParallelRunnersOutputPath, err))
	}
	runnersString := strings.TrimSpace(string(runnersData))

	parallelRunners := 0
	if _, err := fmt.Sscanf(runnersString, "%d", &parallelRunners); err != nil {
		return 0, errcode.WithCode(errcode.RunParallelRunnersParseFailed, fmt.Errorf("failed to parse parallel runners count from %s: %w", runnersString, err))
	}

	return parallelRunners, nil
}
