package planner

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"slices"
	"strconv"
	"time"

	"github.com/DataDog/ddtest/internal/constants"
	"github.com/DataDog/ddtest/internal/discovery"
	"github.com/DataDog/ddtest/internal/environment"
	"github.com/DataDog/ddtest/internal/errcode"
	"github.com/DataDog/ddtest/internal/framework"
	"github.com/DataDog/ddtest/internal/platform"
	"github.com/DataDog/ddtest/internal/runmetadata"
	"github.com/DataDog/ddtest/internal/settings"
	"github.com/DataDog/ddtest/internal/telemetry"
	"github.com/DataDog/ddtest/internal/testoptimization"
	"github.com/DataDog/ddtest/internal/testoptimization/api"
	"github.com/DataDog/ddtest/internal/utils"
	"golang.org/x/sync/errgroup"
)

type Planner interface {
	Plan(ctx context.Context) error
	LoadPlan() (PlanMetadata, error)
	DistributeTestFiles(testFiles []string, parallelRunners int) [][]string
}

type testOptimizationClient interface {
	Initialize(tags map[string]string) error
	GetSettings() *api.SettingsResponseData
	GetSkippables() api.Skippables
	GetKnownTests() *api.KnownTestsResponseData
	GetTestManagementTestsData() *api.TestManagementTestsResponseDataModules
	GetDisabledTests() map[string]bool
	GetTestSuiteDurations() *api.TestSuiteDurationsResponseData
	BackendRequestTimings() testoptimization.BackendRequestTimings
	StoreCacheAndExit()
}

type PlanMetadata struct {
	Platform          string            `json:"platform"`
	Framework         string            `json:"framework"`
	TestSkippingLevel string            `json:"testSkippingLevel,omitempty"`
	OSTags            map[string]string `json:"osTags"`
	RuntimeTags       map[string]string `json:"runtimeTags"`
	CITags            map[string]string `json:"ciTags,omitempty"`
}

func NewPlanMetadata(tags map[string]string, platformName, frameworkName string, testSkippingLevel settings.TestSkippingLevel) PlanMetadata {
	return PlanMetadata{
		Platform:          platformName,
		Framework:         frameworkName,
		TestSkippingLevel: testSkippingLevel.String(),
		OSTags:            selectTags(tags, constants.OSPlatform, constants.OSArchitecture, constants.OSVersion),
		RuntimeTags:       selectTags(tags, constants.RuntimeName, constants.RuntimeVersion),
	}
}

func (p PlanMetadata) IsZero() bool {
	return p.Platform == "" &&
		p.Framework == "" &&
		p.TestSkippingLevel == "" &&
		len(p.OSTags) == 0 &&
		len(p.RuntimeTags) == 0 &&
		len(p.CITags) == 0
}

type TestPlanner struct {
	testFiles               map[string]struct{}
	suiteAggregates         map[testSuiteKey]testSuiteAggregate
	suitesBySourceFile      map[string][]testSuiteKey
	testSuiteDurations      map[string]map[string]api.TestSuiteDurationInfo
	testFileWeights         map[string]int
	testFileDurationSources map[string]testFileDurationSource
	reportStats             planningReportStats
	skippablePercentage     float64
	planLoaded              bool
	runInfo                 runmetadata.RunInfo
	planMetadata            PlanMetadata
	platform                platform.Platform
	framework               framework.Framework
	optimizationClient      testOptimizationClient
	newOptimizationClient   func(testSkippingLevel settings.TestSkippingLevel) testOptimizationClient
	ciProviderDetector      environment.CIProviderDetector
	telemetryClient         telemetry.Client
	reportWriter            io.Writer
	tiaSkippingEnabled      bool
	// collected, when set, holds the tests planning uses instead of discovering them.
	collected *CollectedTests
	// durationsFile, when set, holds the durations planning uses instead of fetching them.
	durationsFile *durationsFile
	// splitLines maps the parts of long files split by test
	// (--split-files-over) to the test IDs their runner gets.
	splitLines map[string][]string
	// splitListed maps each split pytest file to the test IDs of its parts
	// but the last (see splitLongFiles).
	splitListed map[string][]string
	// splitParts are the parts of split files with their weights and lines,
	// which the plan cache keeps for the local workers of a CI node.
	splitParts map[string]splitPart
	// collectionOrder maps each test file to its place in the order
	// discovery listed the tests (see recordCollectionOrder).
	collectionOrder map[string]int
}

const (
	slowestTestSuitesReportLimit = 10
)

type testSuiteKey struct {
	Module string `json:"module"`
	Suite  string `json:"suite"`
}

func (key testSuiteKey) MarshalText() ([]byte, error) {
	return json.Marshal([2]string{key.Module, key.Suite})
}

func (key *testSuiteKey) UnmarshalText(text []byte) error {
	var values [2]string
	if err := json.Unmarshal(text, &values); err != nil {
		return err
	}

	key.Module = values[0]
	key.Suite = values[1]
	return nil
}

type testFileDurationSource string

const (
	testFileDurationSourceKnown   testFileDurationSource = "known"
	testFileDurationSourceDefault testFileDurationSource = "default"
	testFileDurationSourceMixed   testFileDurationSource = "mixed"
)

type testSuiteAggregate struct {
	Module            string                 `json:"module"`
	Suite             string                 `json:"suite"`
	SourceFile        string                 `json:"sourceFile"`
	TotalDuration     float64                `json:"totalDuration"`
	EstimatedDuration float64                `json:"estimatedDuration"`
	DurationSource    testFileDurationSource `json:"durationSource,omitempty"`
	NumTests          int                    `json:"numTests"`
	NumTestsSkipped   int                    `json:"numTestsSkipped"`
}

type testFileWeightEstimate struct {
	weight int
	source testFileDurationSource
}

func selectTags(tags map[string]string, keys ...string) map[string]string {
	selected := make(map[string]string)
	for _, key := range keys {
		if value := tags[key]; value != "" {
			selected[key] = value
		}
	}
	return selected
}

func New(p platform.Platform, fw framework.Framework) *TestPlanner {
	planner := newTestPlannerWithDefaults()
	planner.platform = p
	planner.framework = fw
	planner.newOptimizationClient = func(testSkippingLevel settings.TestSkippingLevel) testOptimizationClient {
		return testoptimization.NewTestOptimizationClientWithTestSkippingLevel(testSkippingLevel)
	}
	planner.ciProviderDetector = environment.NewCIProviderDetector()
	return planner
}

// NewWithTelemetry creates a planner that reports internal metrics through the
// provided telemetry client.
func NewWithTelemetry(p platform.Platform, fw framework.Framework, telemetryClient telemetry.Client) *TestPlanner {
	planner := New(p, fw)
	planner.telemetryClient = telemetryClient
	planner.newOptimizationClient = func(testSkippingLevel settings.TestSkippingLevel) testOptimizationClient {
		return testoptimization.NewTestOptimizationClientWithTelemetry(testSkippingLevel, telemetryClient)
	}
	return planner
}

func NewWithDependencies(
	p platform.Platform,
	fw framework.Framework,
	optimizationClient testOptimizationClient,
	ciProviderDetector environment.CIProviderDetector,
) *TestPlanner {
	planner := newTestPlannerWithDefaults()
	planner.platform = p
	planner.framework = fw
	planner.optimizationClient = optimizationClient
	planner.ciProviderDetector = ciProviderDetector
	return planner
}

func newTestPlannerWithDefaults() *TestPlanner {
	return &TestPlanner{
		testFiles:               make(map[string]struct{}),
		suiteAggregates:         make(map[testSuiteKey]testSuiteAggregate),
		suitesBySourceFile:      make(map[string][]testSuiteKey),
		testSuiteDurations:      make(map[string]map[string]api.TestSuiteDurationInfo),
		testFileWeights:         make(map[string]int),
		testFileDurationSources: make(map[string]testFileDurationSource),
		reportStats:             newPlanningReportStats(),
		skippablePercentage:     0.0,
		telemetryClient:         telemetry.NoopClient(),
		reportWriter:            os.Stderr,
	}
}

func (tp *TestPlanner) Plan(ctx context.Context) error {
	slog.Info("Planning test execution...")

	if err := tp.PreparePlanningData(ctx); err != nil {
		return err
	}

	if err := writePlanFile(constants.ManifestPath, []byte(constants.ManifestVersion+"\n")); err != nil {
		return errcode.WithCode(errcode.PlanManifestWriteFailed, fmt.Errorf("failed to write test optimization manifest: %w", err))
	}

	// The artifact and the plan cache keep whole files; the split and the
	// report see the parts of long files, and the cache keeps the parts too.
	wholeFileWeights := tp.testFileWeights
	fileSplit := tp.splitLongTestFiles(ctx)

	if err := writePlanMetadata(tp.planMetadata.CITags, fileSplit); err != nil {
		return errcode.WithCode(errcode.PlanMetadataWriteFailed, err)
	}

	if err := tp.storeTestOptimizationPlanCache(wholeFileWeights); err != nil {
		return errcode.WithCode(errcode.PlanCacheWriteFailed, fmt.Errorf("failed to store test optimization plan cache: %w", err))
	}

	if err := writeTestFilesArtifact(wholeFileWeights, tp.collectionOrder); err != nil {
		return errcode.WithCode(errcode.PlanTestFilesWriteFailed, err)
	}

	percentageContent := fmt.Sprintf("%.2f", tp.skippablePercentage)
	if err := writePlanFile(constants.SkippablePercentageOutputPath, []byte(percentageContent)); err != nil {
		return errcode.WithCode(errcode.PlanSkippablePercentageWriteFailed, fmt.Errorf("failed to write skippable percentage: %w", err))
	}

	parallelRunnerSelection := calculateParallelRunnerSplitSelection(
		tp.testFileWeights,
		settings.GetMinParallelism(),
		settings.GetMaxParallelism(),
		settings.GetParallelRunnerOverhead(),
		settings.GetTargetTime(),
		tp.basenameAffinityEnabled(),
	)
	parallelRunnerSplit := parallelRunnerSelection.selected
	parallelRunners := parallelRunnerSplit.parallelRunners
	runnersContent := fmt.Sprintf("%d", parallelRunners)
	if err := writePlanFile(constants.ParallelRunnersOutputPath, []byte(runnersContent)); err != nil {
		return errcode.WithCode(errcode.PlanParallelRunnersWriteFailed, fmt.Errorf("failed to write parallel runners: %w", err))
	}

	if err := tp.CreateTestSplits(tp.testFileWeights, parallelRunners, constants.TestFilesOutputPath); err != nil {
		return errcode.WithCode(errcode.PlanTestSplitsWriteFailed, fmt.Errorf("failed to create test splits: %w", err))
	}

	if ciProvider, err := tp.ciProviderDetector.DetectCIProvider(); err == nil {
		slog.Debug("CI provider detected, configuring with parallel runners",
			"provider", ciProvider.Name(), "parallelRunners", parallelRunners)

		if err := ciProvider.Configure(environment.CIPlan{
			ParallelRunners: parallelRunners,
			HasTests:        len(tp.testFileWeights) > 0,
		}); err != nil {
			return errcode.WithCode(errcode.PlanMetadataWriteFailed, fmt.Errorf("failed to configure CI provider %s: %w", ciProvider.Name(), err))
		}
	} else {
		slog.Info("No CI provider detected, running tests without CI integration", "error", err)
	}

	if settings.GetReportEnabled() {
		printPlanReport(tp.reportWriter, tp, parallelRunnerSelection)
	}

	tp.recordPlanningTelemetry(parallelRunnerSelection)
	tp.planLoaded = true
	return nil
}

func (tp *TestPlanner) PreparePlanningData(ctx context.Context) error {
	detectedPlatform, testFramework := tp.platform, tp.framework

	overrideTags, err := settings.GetRuntimeTagsMap()
	if err != nil {
		return errcode.WithCode(errcode.PlanRuntimeTagsInvalid, fmt.Errorf("failed to parse runtime tags override: %w", err))
	}
	tp.durationsFile = nil
	if path := settings.GetDurationsFile(); path != "" {
		if tp.durationsFile, err = readDurationsFile(path); err != nil {
			return errcode.WithCode(errcode.PlanDurationsFileInvalid, err)
		}
	}

	// A complete supplied configuration can plan for a separate execution
	// environment without probing the planning job's runtime. Partial overrides
	// still merge onto detected tags for compatibility with existing callers.
	tags := map[string]string{"language": detectedPlatform.Name()}
	if !completeRuntimeTags(overrideTags) {
		tags, err = detectedPlatform.CreateTagsMap(ctx)
		if err != nil {
			return errcode.WithCode(errcode.PlanPlatformTagsCreationFailed, fmt.Errorf("failed to create platform tags: %w", err))
		}
	}

	if overrideTags != nil {
		// Merge override tags onto detected tags (override values take precedence)
		maps.Copy(tags, overrideTags)
		slog.Info("Merged runtime tags override from --runtime-tags", "overrideTags", overrideTags, "mergedTags", tags)
	} else {
		slog.Info("Preparing test optimization data", "runtimeTags", tags, "platform", detectedPlatform.Name())
	}

	testSkippingLevel := detectedPlatform.TestSkippingLevel()
	if tp.collected != nil {
		testSkippingLevel = tp.collected.TestSkippingLevel
		testFramework = WithUnskippableFiles(testFramework, tp.collected.UnskippableFiles)
	}
	telemetry.RecordCLICommandAttributes(tp.telemetryClient, telemetry.CLICommandAttributes{
		Platform:         detectedPlatform.Name(),
		Framework:        testFramework.Name(),
		TestSkippingMode: testSkippingLevel.String(),
	})
	isSuiteLevelSkipping := testSkippingLevel == settings.TestSkippingLevelSuite
	isTestLevelSkipping := testSkippingLevel == settings.TestSkippingLevelTest
	fullTestDiscoverySupported := testFramework.SupportsFullTestDiscovery()
	forceFullTestDiscovery := settings.GetForceFullTestDiscovery()
	strictDiscovery := settings.GetStrictDiscovery()
	fullDiscoveryNeeded := fullTestDiscoverySupported && (isTestLevelSkipping || forceFullTestDiscovery)
	ciTags := environment.GetCITags()
	tp.runInfo = runmetadata.New(ciTags)
	tp.planMetadata = NewPlanMetadata(tags, detectedPlatform.Name(), testFramework.Name(), testSkippingLevel)
	tp.planMetadata.CITags = make(map[string]string)
	for key := range constants.TestParallelizationPlanTags {
		if value := ciTags[key]; value != "" {
			tp.planMetadata.CITags[key] = value
		}
	}
	if tp.optimizationClient == nil {
		if tp.newOptimizationClient == nil {
			return errcode.New(errcode.PlanOptimizationClientCreationFailed, "failed to create optimization client: missing client factory")
		}
		tp.optimizationClient = tp.newOptimizationClient(testSkippingLevel)
	}

	// Collected tests are the command's own, as selection decides them, so no file pattern filters them.
	var resolvedTestFiles discovery.TestFileSet
	if tp.collected == nil {
		resolvedTestFiles, err = discovery.ResolveTestFiles(testFramework.TestPattern(), settings.GetTestsExcludePattern())
		if err != nil {
			return errcode.WithCode(errcode.PlanTestFilesResolutionFailed, err)
		}
	}

	var skipMatcher skippableMatcher
	var discoveredTestFiles []string
	var discoveredTests []testoptimization.Test
	var reportedUnskippableFiles []string
	var fullDiscoverySucceeded bool
	var fullDiscoveryErr error
	var fastDiscoveryErr error
	var tiaSkippingEnabled bool
	var fullDiscoveryDuration time.Duration
	var fastDiscoveryDuration time.Duration
	var selectedDiscoveryMode discoveryMode
	var selectedDiscoveryDuration time.Duration
	var cacheResult discoveryCacheResult
	recordDiscoveryTelemetry := func(mode telemetry.TestDiscoveryMode, success bool, duration time.Duration, discovered int) {
		if tp.collected != nil {
			// No discovery ran.
			return
		}
		telemetry.TestDiscovery(tp.telemetryClient, mode, success, detectedPlatform.Name(), testFramework.Name(), duration, discovered)
	}

	tp.resetDiscoveryResults()
	tp.testSuiteDurations = make(map[string]map[string]api.TestSuiteDurationInfo)

	if cwdSubdirPrefix := utils.CwdSubdirPrefix(); cwdSubdirPrefix != "" {
		slog.Info("Running from subdirectory, will normalize repo-root-relative paths", "subdirPrefix", cwdSubdirPrefix)
	}

	discoveryCache := newDiscoveryCache(detectedPlatform.Name(), testFramework)
	g, planningCtx := errgroup.WithContext(ctx)
	// planningCtx cancels discovery if a required planning goroutine fails;
	// cancelDiscovery lets backend settings stop only full discovery.
	discoveryCtx, cancelDiscovery := context.WithCancel(planningCtx)
	defer cancelDiscovery()

	// Goroutine 1: Initialize optimization client and check settings
	g.Go(func() error {
		defer tp.optimizationClient.StoreCacheAndExit()

		var err error
		tiaSkippingEnabled, skipMatcher, err = tp.fetchSkippingData(tags, processSkippingControls(), isTestLevelSkipping && !fullTestDiscoverySupported, func(tiaSkippingEnabled bool) {
			if !tiaSkippingEnabled {
				// Forced full discovery keeps running even when backend settings
				// disable TIA or test skipping, so the discovery cache can still
				// be written for later runs (e.g. on a default branch).
				if forceFullTestDiscovery {
					slog.Info("TIA or test skipping disabled; keeping forced full test discovery running")
				} else {
					slog.Info("TIA or test skipping disabled, cancelling full test discovery")
					cancelDiscovery()
				}
			}
		})
		if err != nil {
			return errcode.WithCode(errcode.PlanOptimizationClientInitializationFailed, fmt.Errorf("failed to initialize optimization client: %w", err))
		}

		if tiaSkippingEnabled && skipMatcher.TIASkippablesCount() == 0 && !forceFullTestDiscovery {
			slog.Info("No TIA-skippable tests or suites found for this run, cancelling full test discovery")
			cancelDiscovery()
		}

		tp.loadSuiteDurations()
		return nil
	})

	// Goroutine 2: Tests discovery (respects context cancellation)
	g.Go(func() error {
		fullDiscoveryStartTime := time.Now()
		if !fullDiscoveryNeeded {
			if isSuiteLevelSkipping && !forceFullTestDiscovery {
				slog.Info("Suite-level skipping does not require full test discovery; using fast test file discovery fallback", "framework", testFramework.Name())
				return nil
			}
			if forceFullTestDiscovery && !fullTestDiscoverySupported {
				slog.Warn("Full test discovery was forced but is not supported by framework; using fast test file discovery fallback", "framework", testFramework.Name())
				return nil
			}
			slog.Info("Full test discovery is not supported by framework; using fast test file discovery fallback", "framework", testFramework.Name())
			return nil
		}

		if tp.collected != nil {
			slog.Info("Using the collected tests instead of full test discovery", "count", len(tp.collected.Tests))
			discoveredTests, fullDiscoverySucceeded = tp.collected.Tests, true
			return nil
		}

		res, restoredCacheResult := discoveryCache.restore()
		cacheResult = restoredCacheResult
		if restoredCacheResult.Used {
			discoveredTests = res
			fullDiscoverySucceeded = true
			fullDiscoveryDuration = time.Since(fullDiscoveryStartTime)
			return nil
		}

		report, discoveryErr := discoverLocalTests(discoveryCtx, testFramework, resolvedTestFiles)
		discoveredTests, reportedUnskippableFiles = report.Tests, report.UnskippableFiles
		fullDiscoveryDuration = time.Since(fullDiscoveryStartTime)
		if discoveryErr != nil {
			if discoveryCtx.Err() == nil {
				fullDiscoveryErr = discoveryErr
			}
			return nil // Don't fail the entire process, we have fast discovery as fallback.
		}
		discoveryCache.store()
		fullDiscoverySucceeded = true

		return nil
	})

	// Goroutine 3: Test files discovery (fast, must always complete)
	g.Go(func() error {
		if tp.collected != nil {
			discoveredTestFiles = tp.collected.testFiles()
			return nil
		}
		startTime := time.Now()
		slog.Info("Discovering test files (fast)...", "framework", testFramework.Name())
		var res []string
		res, discErr := testFramework.DiscoverTestFiles(ctx, resolvedTestFiles)
		discoveredTestFiles = res
		fastDiscoveryDuration = time.Since(startTime)
		if discErr != nil {
			fastDiscoveryErr = discErr
			slog.Warn("Fast test discovery failed", "error", discErr)
			return nil // Don't fail the entire process if full discovery succeeded
		}
		slog.Info("Discovered test files (fast)", "duration", fastDiscoveryDuration, "count", len(discoveredTestFiles))

		return nil
	})

	if err := g.Wait(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// Full discovery starts optimistically in parallel. If it finishes before
	// backend data cancels it, use it even when TIA has no skips: full discovery
	// is more precise than fast file discovery.
	if fullDiscoverySucceeded {
		if reportedUnskippableFiles != nil {
			// The SDK marked each discovered test after every collection hook added its markers, as it decides when
			// the tests run. Without that report, as from a discovery cache, the source checks decide.
			testFramework = WithUnskippableFiles(testFramework, reportedUnskippableFiles)
		}
		recordDiscoveryTelemetry(telemetry.TestDiscoveryModeFull, true, fullDiscoveryDuration, len(discoveredTests))
		if err := tp.recordDiscoveredTests(discoveredTests, resolvedTestFiles, skipMatcher, testFramework); err != nil {
			return errcode.WithCode(errcode.PlanFullDiscoveryResultsProcessingFailed, err)
		}
		selectedDiscoveryMode = discoveryModeFull
		selectedDiscoveryDuration = fullDiscoveryDuration
		tp.warnFastFilesMissingFromFullDiscovery(discoveredTestFiles)

		if tp.collected == nil {
			slog.Info("Full test discovery succeeded; using full discovery results and ignoring fast-discovered-only files",
				"fastDiscoveredTestFilesCount", len(discoveredTestFiles))
		}
	} else {
		if strictDiscovery && fullDiscoveryErr != nil {
			recordDiscoveryTelemetry(telemetry.TestDiscoveryModeFull, false, fullDiscoveryDuration, len(discoveredTests))
			return errcode.WithCode(errcode.PlanFullTestDiscoveryFailed, fmt.Errorf("full test discovery failed: %w", fullDiscoveryErr))
		}
		if fastDiscoveryErr != nil {
			recordDiscoveryTelemetry(telemetry.TestDiscoveryModeFast, false, fastDiscoveryDuration, len(discoveredTestFiles))
			return errcode.WithCode(errcode.PlanFastTestDiscoveryFailed, fmt.Errorf("test discovery failed: %w", fastDiscoveryErr))
		}
		recordDiscoveryTelemetry(telemetry.TestDiscoveryModeFast, true, fastDiscoveryDuration, len(discoveredTestFiles))
		if err := tp.recordFastDiscoveryFallbackFiles(discoveredTestFiles); err != nil {
			return errcode.WithCode(errcode.PlanFastDiscoveryResultsProcessingFailed, err)
		}
		selectedDiscoveryMode = discoveryModeFast
		selectedDiscoveryDuration = fastDiscoveryDuration
		tp.addDurationDataForFastDiscoveryFallback()
		if isSuiteLevelSkipping && tiaSkippingEnabled {
			tp.recordSuiteLevelSkippables(skipMatcher, testFramework)
		}

		if tp.collected == nil {
			slog.Info("Full test discovery did not run or failed; using fast test file discovery fallback",
				"fastDiscoveredTestFilesCount", len(discoveredTestFiles))
		}
	}

	tp.selectRunnableFiles(testFramework)
	// Must run after weights are calculated: only files dropped from the
	// runnable set were actually skipped by the plan.
	tp.recordITRSkippedTelemetry(isSuiteLevelSkipping)

	tp.recordDiscoveryReport(selectedDiscoveryMode, cacheResult, selectedDiscoveryDuration)
	tp.tiaSkippingEnabled = tiaSkippingEnabled

	slog.Info("Test files prepared", "testFilesCount", len(tp.testFiles))

	return nil
}

func completeRuntimeTags(tags map[string]string) bool {
	for _, key := range []string{constants.OSPlatform, constants.OSArchitecture, constants.OSVersion, constants.RuntimeName, constants.RuntimeVersion} {
		if tags[key] == "" {
			return false
		}
	}
	return true
}

func (tp *TestPlanner) recordPlanningTelemetry(selection splitSelection) {
	backendDurationTestFiles := 0
	fileDurationTestFiles := 0
	defaultDurationTestFiles := 0
	mixedDurationTestFiles := 0
	// Known durations all come from the durations file when it has suite durations, and otherwise from Datadog.
	durationsFromFile := tp.durationsFile.suiteDurations() != nil
	for _, source := range tp.testFileDurationSources {
		switch source {
		case testFileDurationSourceKnown:
			if durationsFromFile {
				fileDurationTestFiles++
			} else {
				backendDurationTestFiles++
			}
		case testFileDurationSourceMixed:
			mixedDurationTestFiles++
		default:
			defaultDurationTestFiles++
		}
	}

	fullySkippedTestFiles := tp.fullySkippedTestFiles()

	telemetry.Planning(tp.telemetryClient, telemetry.PlanningMetrics{
		Attributes: telemetry.PlanningAttributes{
			Platform:         tp.planMetadata.Platform,
			Framework:        tp.planMetadata.Framework,
			TestSkippingMode: tp.planMetadata.TestSkippingLevel,
			DiscoveryMode:    telemetry.TestDiscoveryMode(tp.reportStats.discoveryMode),
			TIAEnabled:       tp.tiaSkippingEnabled,
		},
		DecisionReason:            planningDecisionReason(selection, countTestFiles(tp.testFileWeights)),
		TargetStatus:              planningTargetStatus(selection),
		DiscoveredTestFiles:       len(tp.testFiles),
		RunnableTestFiles:         countTestFiles(tp.testFileWeights),
		FullySkippedTestFiles:     fullySkippedTestFiles,
		BackendDurationTestFiles:  backendDurationTestFiles,
		FileDurationTestFiles:     fileDurationTestFiles,
		DefaultDurationTestFiles:  defaultDurationTestFiles,
		MixedDurationTestFiles:    mixedDurationTestFiles,
		EstimatedTimeSavedPercent: tp.skippablePercentage,
		ParallelRunners:           selection.selected.parallelRunners,
		ExpectedFullRuntime:       tp.expectedFullDuration(),
		ExpectedRunnableRuntime:   selection.selected.totalRuntimeDuration(),
		ExpectedWallTime:          selection.selected.wallTimeDuration(),
		SplitImbalancePercent:     splitImbalancePercent(selection.selected),
		DisabledTests:             tp.reportStats.disabledTestsApplied,
		UnskippableMarkerSuites:   tp.reportStats.unskippableMarkerSuitesForced,
	})
}

func planningDecisionReason(selection splitSelection, runnableTestFiles int) telemetry.PlanningDecisionReason {
	if runnableTestFiles == 0 {
		return telemetry.PlanningDecisionNoRunnableTests
	}
	if len(selection.candidates) == 1 && selection.selected.parallelRunners == 1 {
		return telemetry.PlanningDecisionSingleRunnerOnly
	}
	if selection.targetTime <= 0 {
		return telemetry.PlanningDecisionLowestScore
	}
	if selection.meetsTargetTime(selection.selected) {
		if sameSplitScore(selection.selected, selection.bestWithoutTarget) {
			return telemetry.PlanningDecisionTargetMetLowestScore
		}
		return telemetry.PlanningDecisionTargetMetChangedSelection
	}
	return telemetry.PlanningDecisionTargetUnreachableLowestWall
}

func planningTargetStatus(selection splitSelection) telemetry.PlanningTargetStatus {
	if selection.targetTime <= 0 {
		return telemetry.PlanningTargetDisabled
	}
	if selection.meetsTargetTime(selection.selected) {
		return telemetry.PlanningTargetMet
	}
	return telemetry.PlanningTargetMissed
}

func splitImbalancePercent(split splitScore) float64 {
	if split.wallTime <= 0 {
		return 0
	}
	return float64(split.imbalance) / float64(split.wallTime) * 100
}

func discoverLocalTests(ctx context.Context, testFramework framework.Framework, testFiles discovery.TestFileSet) (discovery.CommandReport, error) {
	startTime := time.Now()
	slog.Info("Discovering local tests...", "framework", testFramework.Name())
	report, err := testFramework.DiscoverTests(ctx, testFiles)
	if err != nil {
		if ctx.Err() != nil {
			slog.Debug("Full test discovery was cancelled")
		} else {
			slog.Warn("Full test discovery failed", "error", err)
		}
		return discovery.CommandReport{}, err
	}
	if err := ensureDiscoveredTests(report.Tests); err != nil {
		slog.Warn("Full test discovery results could not be processed; using fast test file discovery fallback",
			"duration", time.Since(startTime),
			"error", err)
		return discovery.CommandReport{}, err
	}

	slog.Info("Discovered local tests", "duration", time.Since(startTime), "count", len(report.Tests))
	return report, nil
}

// fetchSkippingData initializes the client and decides whether TIA skipping applies: the repository settings
// enable it, controls do not disable it, and the framework can apply it (testLevelUnsupported is false). It then
// fetches the skippables and Test Management data. settingsRead, when set, runs once the decision is made from
// known settings, before skippables are fetched. Planning and selection share it, so they skip the same tests.
func (tp *TestPlanner) fetchSkippingData(tags, controls map[string]string, testLevelUnsupported bool, settingsRead func(tiaSkippingEnabled bool)) (bool, skippableMatcher, error) {
	if err := tp.optimizationClient.Initialize(tags); err != nil {
		return false, skippableMatcher{}, err
	}
	tiaSkippingEnabled := false
	if repositorySettings := tp.optimizationClient.GetSettings(); repositorySettings != nil {
		slog.Debug("Repository settings", "tia_enabled", repositorySettings.ItrEnabled, "tests_skipping", repositorySettings.TestsSkipping)
		tiaSkippingEnabled = repositorySettings.ItrEnabled && repositorySettings.TestsSkipping
		if reason := SkippingControlReason(controls); tiaSkippingEnabled && reason != "" {
			slog.Info("TIA skipping disabled for this run", "reason", reason)
			tiaSkippingEnabled = false
		}
		if tiaSkippingEnabled && testLevelUnsupported {
			slog.Info("Framework does not support full test discovery; TIA skippables will not be applied during planning", "framework", tp.framework.Name())
			tiaSkippingEnabled = false
		}
		if settingsRead != nil {
			settingsRead(tiaSkippingEnabled)
		}
	}
	return tiaSkippingEnabled, tp.fetchSkippables(tiaSkippingEnabled), nil
}

// loadSuiteDurations reads the suite durations for weighting the runnable files.
func (tp *TestPlanner) loadSuiteDurations() {
	testSuiteDurations := tp.suiteDurations()
	if testSuiteDurations != nil && testSuiteDurations.TestSuites != nil {
		tp.testSuiteDurations = testSuiteDurations.TestSuites
	}
}

// suiteDurations returns the durations file's suite durations when planning has one, and otherwise the backend's.
func (tp *TestPlanner) suiteDurations() *api.TestSuiteDurationsResponseData {
	if durations := tp.durationsFile.suiteDurations(); durations != nil {
		return durations
	}
	return tp.optimizationClient.GetTestSuiteDurations()
}

// recordDiscoveredTests aggregates discovered tests into suites, applying the skippables, and estimates the
// suites' durations.
func (tp *TestPlanner) recordDiscoveredTests(tests []testoptimization.Test, resolvedTestFiles discovery.TestFileSet, matcher skippableMatcher, testFramework framework.Framework) error {
	if err := tp.recordFullDiscoveryResults(tests, resolvedTestFiles, matcher, testFramework); err != nil {
		return err
	}
	tp.estimateDiscoveredSuiteDurations()
	return nil
}

// selectRunnableFiles keeps unskippable suites runnable and weighs the files that still run.
func (tp *TestPlanner) selectRunnableFiles(testFramework framework.Framework) {
	tp.keepUnskippableMarkerSuitesRunnable(testFramework)
	tp.suitesBySourceFile = indexSuitesBySourceFile(tp.suiteAggregates)
	tp.skippablePercentage = calculateSavedTimePercentage(tp.suiteAggregates)
	tp.testFileWeights = tp.calculateFileWeights()
}

func (tp *TestPlanner) fetchSkippables(tiaSkippingEnabled bool) skippableMatcher {
	startTime := time.Now()
	slog.Info("Fetching skippables from Datadog...")

	skippables := api.NewSkippables()
	if tiaSkippingEnabled {
		skippables = tp.optimizationClient.GetSkippables()
	}

	disabledTests := tp.optimizationClient.GetDisabledTests()
	matcher := newSkippableMatcher(skippables, disabledTests)
	if repositorySettings := tp.optimizationClient.GetSettings(); repositorySettings != nil && repositorySettings.TestManagement.Enabled {
		matcher = matcher.keepAttemptToFixRunnable(tp.optimizationClient.GetTestManagementTestsData())
	}

	slog.Info("Fetched skippables",
		"duration", time.Since(startTime),
		"tiaSkippableTestsCount", len(skippables.Tests),
		"tiaSkippableSuitesCount", len(skippables.Suites),
		"disabledTestsCount", len(disabledTests))

	return matcher
}

func (tp *TestPlanner) estimateDiscoveredSuiteDurations() {
	for key, aggregate := range tp.suiteAggregates {
		// Without backend timing data, use test counts as the estimate:
		// TotalDuration is the full suite before TIA skips, while EstimatedDuration
		// is the runnable remainder after skipped tests are removed.
		aggregate.TotalDuration = float64(aggregate.NumTests) * float64(time.Second)
		aggregate.EstimatedDuration = float64(aggregate.NumTests-aggregate.NumTestsSkipped) * float64(time.Second)
		aggregate.DurationSource = testFileDurationSourceDefault
		if suiteInfo, ok := getTestSuiteDuration(tp.testSuiteDurations, key); ok {
			if p50, ok := parseDurationP50(suiteInfo); ok {
				aggregate.TotalDuration = p50
				aggregate.EstimatedDuration = p50
				if aggregate.NumTests > 0 {
					aggregate.EstimatedDuration = p50 * float64(aggregate.NumTests-aggregate.NumTestsSkipped) / float64(aggregate.NumTests)
				}
				if aggregate.EstimatedDuration > 0 {
					aggregate.DurationSource = testFileDurationSourceKnown
				}
			}
		}
		tp.suiteAggregates[key] = aggregate
	}
}

func (tp *TestPlanner) addDurationDataForFastDiscoveryFallback() {
	for module, suites := range tp.testSuiteDurations {
		for suite, suiteInfo := range suites {
			key := testSuiteKey{Module: module, Suite: suite}
			if _, ok := tp.suiteAggregates[key]; ok {
				continue
			}

			// Fast discovery stores normalized file paths in tp.testFiles, so normalize
			// backend duration paths the same way before checking whether the file survived discovery.
			sourceFile := utils.StripCwdSubdirPrefix(suiteInfo.SourceFile)
			sourceFile = utils.NormalizePath(sourceFile)
			if _, ok := tp.testFiles[sourceFile]; !ok {
				continue
			}

			duration, ok := parseDurationP50(suiteInfo)
			source := testFileDurationSourceKnown
			if !ok {
				// Missing timing must not hide a runnable sibling suite.
				duration = float64(time.Second)
				source = testFileDurationSourceDefault
			}

			tp.suiteAggregates[key] = testSuiteAggregate{
				Module:            module,
				Suite:             suite,
				SourceFile:        sourceFile,
				TotalDuration:     duration,
				EstimatedDuration: duration,
				DurationSource:    source,
				NumTests:          1,
				NumTestsSkipped:   0,
			}
		}
	}
}

func getTestSuiteDuration(
	testSuiteDurations map[string]map[string]api.TestSuiteDurationInfo,
	key testSuiteKey,
) (api.TestSuiteDurationInfo, bool) {
	if suiteDurations, ok := testSuiteDurations[key.Module]; ok {
		suiteInfo, ok := suiteDurations[key.Suite]
		return suiteInfo, ok
	}
	return api.TestSuiteDurationInfo{}, false
}

func parseDurationP50(suiteInfo api.TestSuiteDurationInfo) (float64, bool) {
	p50, err := strconv.ParseInt(suiteInfo.Duration.P50, 10, 64)
	if err != nil {
		return 0, false
	}
	if p50 <= 0 {
		return 0, false
	}
	return float64(p50), true
}

func calculateSavedTimePercentage(suiteAggregates map[testSuiteKey]testSuiteAggregate) float64 {
	var totalDuration float64
	var estimatedDuration float64

	for _, aggregate := range suiteAggregates {
		if aggregate.NumTests == 0 {
			continue
		}

		totalDurationForSuite := aggregate.TotalDuration
		if totalDurationForSuite <= 0 {
			continue
		}

		totalDuration += totalDurationForSuite
		estimatedDuration += aggregate.EstimatedDuration
	}

	if totalDuration == 0 {
		return 0.0
	}

	return (totalDuration - estimatedDuration) / totalDuration * 100.0
}

func countSuiteAggregateTests(suiteAggregates map[testSuiteKey]testSuiteAggregate) int {
	count := 0
	for _, aggregate := range suiteAggregates {
		count += aggregate.NumTests
	}
	return count
}

func indexSuitesBySourceFile(suiteAggregates map[testSuiteKey]testSuiteAggregate) map[string][]testSuiteKey {
	sourceFileLookup := make(map[string][]testSuiteKey)
	for key, aggregate := range suiteAggregates {
		if aggregate.SourceFile == "" {
			continue
		}

		sourceFileLookup[aggregate.SourceFile] = append(sourceFileLookup[aggregate.SourceFile], key)
	}

	for sourceFile := range sourceFileLookup {
		slices.SortFunc(sourceFileLookup[sourceFile], func(a, b testSuiteKey) int {
			if a.Module < b.Module {
				return -1
			}
			if a.Module > b.Module {
				return 1
			}
			if a.Suite < b.Suite {
				return -1
			}
			if a.Suite > b.Suite {
				return 1
			}
			return 0
		})
	}
	return sourceFileLookup
}

func (tp *TestPlanner) calculateFileWeights() map[string]int {
	return tp.estimateTestFileWeights(tp.testFiles)
}

func (tp *TestPlanner) estimateTestFileWeights(testFiles map[string]struct{}) map[string]int {
	testFileWeights := make(map[string]int, len(testFiles))
	tp.testFileDurationSources = make(map[string]testFileDurationSource, len(testFiles))
	for testFile := range testFiles {
		estimate, ok := tp.estimateTestFileWeight(testFile)
		if ok {
			testFileWeights[testFile] = estimate.weight
			tp.testFileDurationSources[testFile] = estimate.source
		}
	}
	return testFileWeights
}

func (tp *TestPlanner) testFileWeight(testFile string) (int, bool) {
	estimate, ok := tp.estimateTestFileWeight(testFile)
	return estimate.weight, ok
}

func (tp *TestPlanner) estimateTestFileWeight(testFile string) (testFileWeightEstimate, bool) {
	suiteKeys := tp.suitesBySourceFile[testFile]
	if len(suiteKeys) == 0 {
		return testFileWeightEstimate{
			weight: constants.DefaultTestFileWeight,
			source: testFileDurationSourceDefault,
		}, true
	}

	var duration float64
	var hasRunnableSuite bool
	var source testFileDurationSource
	for _, key := range suiteKeys {
		aggregate := tp.suiteAggregates[key]
		if aggregate.NumTests == aggregate.NumTestsSkipped {
			continue
		}
		hasRunnableSuite = true
		source = mergeDurationSources(source, aggregate.DurationSource)
		duration += aggregate.EstimatedDuration
	}
	if !hasRunnableSuite {
		return testFileWeightEstimate{}, false
	}
	if source == "" {
		source = testFileDurationSourceDefault
	}
	if duration <= 0 {
		return testFileWeightEstimate{
			weight: constants.DefaultTestFileWeight,
			source: source,
		}, true
	}

	weight := int(duration / float64(time.Millisecond))
	if weight < 1 {
		return testFileWeightEstimate{
			weight: 1,
			source: source,
		}, true
	}
	return testFileWeightEstimate{
		weight: weight,
		source: source,
	}, true
}

// mergeDurationSources folds only runnable contributions; the empty accumulator
// is distinct from an unspecified contribution, which uses the default estimate.
func mergeDurationSources(current, next testFileDurationSource) testFileDurationSource {
	if next == "" {
		next = testFileDurationSourceDefault
	}
	if current == "" {
		return next
	}
	if current != next {
		return testFileDurationSourceMixed
	}
	return current
}
