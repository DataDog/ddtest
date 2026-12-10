package planner

import (
	"slices"
	"time"

	"github.com/DataDog/ddtest/internal/constants"
	"github.com/DataDog/ddtest/internal/runmetadata"
	"github.com/DataDog/ddtest/internal/settings"
	"github.com/DataDog/ddtest/internal/testoptimization/api"
)

type datadogSettingsReport struct {
	Available            bool
	FetchDuration        time.Duration
	TestImpactAnalysis   bool
	TestSkipping         bool
	TestImpactCollection bool
	KnownTests           bool
	EarlyFlakeDetection  bool
	AutoTestRetries      bool
	FlakyTestManagement  bool
}

func addBackendDataReports(report PlanReportData, client testOptimizationClient, file *durationsFile) PlanReportData {
	timings := client.BackendRequestTimings()

	report.DatadogSettings = reportDatadogSettings(client.GetSettings(), timings.Settings)
	report.KnownTests = reportKnownTests(client.GetKnownTests(), timings.KnownTests)
	report.Skippables = reportSkippables(
		client.GetSkippables(),
		settings.TestSkippingLevel(report.PlanMetadata.TestSkippingLevel),
		timings.Skippables,
	)
	report.ManagedFlakyTests = reportManagedFlakyTests(
		client.GetTestManagementTestsData(),
		timings.TestManagementTests,
	)
	if durations := file.suiteDurations(); durations != nil {
		report.TestSuiteDurations = reportTestSuiteDurations(durations, 0)
		report.TestSuiteDurations.FromFile = true
	} else {
		report.TestSuiteDurations = reportTestSuiteDurations(
			client.GetTestSuiteDurations(),
			timings.TestSuiteDurations,
		)
	}

	return report
}

func reportDatadogSettings(settings *api.SettingsResponseData, fetchDuration time.Duration) datadogSettingsReport {
	if settings == nil {
		return datadogSettingsReport{FetchDuration: fetchDuration}
	}
	return datadogSettingsReport{
		Available:            true,
		FetchDuration:        fetchDuration,
		TestImpactAnalysis:   settings.ItrEnabled,
		TestSkipping:         settings.TestsSkipping,
		TestImpactCollection: settings.CodeCoverage,
		KnownTests:           settings.KnownTestsEnabled,
		EarlyFlakeDetection:  settings.EarlyFlakeDetection.Enabled,
		AutoTestRetries:      settings.FlakyTestRetriesEnabled,
		FlakyTestManagement:  settings.TestManagement.Enabled,
	}
}

type knownTestsReport struct {
	Available     bool
	FetchDuration time.Duration
	Modules       int
	Suites        int
	Tests         int
}

func reportKnownTests(knownTests *api.KnownTestsResponseData, fetchDuration time.Duration) knownTestsReport {
	if knownTests == nil {
		return knownTestsReport{FetchDuration: fetchDuration}
	}

	report := knownTestsReport{
		Available:     true,
		FetchDuration: fetchDuration,
		Modules:       len(knownTests.Tests),
	}
	for _, suites := range knownTests.Tests {
		report.Suites += len(suites)
		for _, tests := range suites {
			report.Tests += len(tests)
		}
	}
	return report
}

type managedFlakyTestsReport struct {
	Available     bool
	FetchDuration time.Duration
	Total         int
	Quarantined   int
	Disabled      int
	AttemptToFix  int
}

func reportManagedFlakyTests(
	testManagementTests *api.TestManagementTestsResponseDataModules,
	fetchDuration time.Duration,
) managedFlakyTestsReport {
	if testManagementTests == nil {
		return managedFlakyTestsReport{FetchDuration: fetchDuration}
	}

	report := managedFlakyTestsReport{Available: true, FetchDuration: fetchDuration}
	for _, suites := range testManagementTests.Modules {
		for _, tests := range suites.Suites {
			for _, test := range tests.Tests {
				report.Total++
				if test.Properties.Quarantined {
					report.Quarantined++
				}
				if test.Properties.Disabled {
					report.Disabled++
				}
				if test.Properties.AttemptToFix {
					report.AttemptToFix++
				}
			}
		}
	}
	return report
}

type skippablesReport struct {
	Available         bool
	FetchDuration     time.Duration
	TestSkippingLevel settings.TestSkippingLevel
	TIATests          int
	TIASuites         int
}

func reportSkippables(
	skippables api.Skippables,
	testSkippingLevel settings.TestSkippingLevel,
	fetchDuration time.Duration,
) skippablesReport {
	return skippablesReport{
		Available: skippables.Tests != nil ||
			skippables.Suites != nil ||
			fetchDuration > 0,
		FetchDuration:     fetchDuration,
		TestSkippingLevel: testSkippingLevel,
		TIATests:          len(skippables.Tests),
		TIASuites:         len(skippables.Suites),
	}
}

type testSuiteDurationsReport struct {
	Available     bool
	FetchDuration time.Duration
	Modules       int
	Suites        int
	// FromFile is set when the durations came from the durations file, not
	// from Datadog.
	FromFile bool
}

func reportTestSuiteDurations(
	testSuiteDurations *api.TestSuiteDurationsResponseData,
	fetchDuration time.Duration,
) testSuiteDurationsReport {
	if testSuiteDurations == nil {
		return testSuiteDurationsReport{FetchDuration: fetchDuration}
	}

	report := testSuiteDurationsReport{
		Available:     true,
		FetchDuration: fetchDuration,
		Modules:       len(testSuiteDurations.TestSuites),
	}
	for _, suites := range testSuiteDurations.TestSuites {
		report.Suites += len(suites)
	}
	return report
}

type testSuiteTimingReport struct {
	Runner            int
	Module            string
	Suite             string
	SourceFile        string
	TotalDuration     time.Duration
	EstimatedDuration time.Duration
	DurationSource    testFileDurationSource
}

type discoveryMode string

const (
	discoveryModeFast discoveryMode = "fast"
	discoveryModeFull discoveryMode = "full"
)

type discoveryReport struct {
	Available bool
	Mode      discoveryMode
	// Collected reports that the tests came from collection, so no discovery ran.
	Collected bool
	Cache     discoveryCacheResult
	Duration  time.Duration
	TestFiles int
	Suites    int
	Tests     int
}

type durationApplicationReport struct {
	Available               bool
	BackendDurationsApplied int
	BackendSuitesAdded      int
	SuitesWithoutDurations  int
	FilesWithoutDurations   int
	FilesWithMixedDurations int
	ExpectedFullDuration    time.Duration
}

type skippingApplicationReport struct {
	Available                     bool
	TIATests                      int
	TIASuites                     int
	DisabledTests                 int
	UnskippableMarkerSuitesForced int
	FullySkippedFiles             int
}

type planningReport struct {
	Discovery          discoveryReport
	Durations          durationApplicationReport
	Skipping           skippingApplicationReport
	TestFilesToRun     int
	EstimatedTimeSaved float64
}

type PlanReportData struct {
	RunInfo                  runmetadata.RunInfo
	PlanMetadata             PlanMetadata
	DDTestSettings           *settings.Config
	DatadogSettings          datadogSettingsReport
	KnownTests               knownTestsReport
	Skippables               skippablesReport
	ManagedFlakyTests        managedFlakyTestsReport
	TestSuiteDurations       testSuiteDurationsReport
	Planning                 planningReport
	LongSeparateRunnerSuites []testSuiteTimingReport
	SlowestTestSuitesOverall []testSuiteTimingReport
	Split                    splitScore
	SplitSelection           splitSelection
}

type planningReportStats struct {
	discoveryMode                   discoveryMode
	discoveryCache                  discoveryCacheResult
	discoveryDuration               time.Duration
	tiaSkippableTestsApplied        int
	uniqueTIASkippableSuitesApplied map[testSuiteKey]struct{}
	tiaSkippedTestsByFile           map[string]int
	disabledTestsApplied            int
	unskippableMarkerSuitesForced   int
}

func newPlanningReportStats() planningReportStats {
	return planningReportStats{
		uniqueTIASkippableSuitesApplied: make(map[testSuiteKey]struct{}),
		tiaSkippedTestsByFile:           make(map[string]int),
	}
}

func (tp *TestPlanner) newPlanReportData(split splitScore) PlanReportData {
	report := PlanReportData{
		RunInfo:                  tp.runInfo,
		PlanMetadata:             tp.planMetadata,
		DDTestSettings:           settings.Get(),
		Planning:                 tp.newPlanningReport(),
		LongSeparateRunnerSuites: tp.longSeparateRunnerSuitesReport(split.parallelRunners, split),
		SlowestTestSuitesOverall: tp.slowestTestSuitesOverallReport(slowestTestSuitesReportLimit),
		Split:                    split,
	}
	return addBackendDataReports(report, tp.optimizationClient, tp.durationsFile)
}

func (report PlanReportData) withSplitSelection(selection splitSelection) PlanReportData {
	report.SplitSelection = selection
	return report
}

func (tp *TestPlanner) recordDiscoveryReport(mode discoveryMode, cache discoveryCacheResult, duration time.Duration) {
	tp.reportStats.discoveryMode = mode
	tp.reportStats.discoveryCache = cache
	tp.reportStats.discoveryDuration = duration
}

func (tp *TestPlanner) newPlanningReport() planningReport {
	fullySkippedFiles := tp.fullySkippedTestFiles()
	discoveredSuites := 0
	discoveredTests := 0
	mode := tp.reportStats.discoveryMode
	if mode == discoveryModeFull {
		discoveredSuites = len(tp.suiteAggregates)
		discoveredTests = countSuiteAggregateTests(tp.suiteAggregates)
	}

	return planningReport{
		Discovery: discoveryReport{
			Available: true,
			Mode:      mode,
			Collected: tp.collected != nil,
			Cache:     tp.reportStats.discoveryCache,
			Duration:  tp.reportStats.discoveryDuration,
			TestFiles: len(tp.testFiles),
			Suites:    discoveredSuites,
			Tests:     discoveredTests,
		},
		Durations: durationApplicationReport{
			Available:               true,
			BackendDurationsApplied: tp.backendDurationApplicationsCount(),
			BackendSuitesAdded:      tp.backendSuitesAddedCount(mode),
			SuitesWithoutDurations:  tp.suitesWithoutBackendDurationsCount(),
			FilesWithoutDurations:   tp.filesWithoutBackendDurationsCount(),
			FilesWithMixedDurations: tp.filesWithMixedDurationsCount(),
			ExpectedFullDuration:    tp.expectedFullDuration(),
		},
		Skipping: skippingApplicationReport{
			Available:                     true,
			TIATests:                      tp.reportStats.tiaSkippableTestsApplied,
			TIASuites:                     len(tp.reportStats.uniqueTIASkippableSuitesApplied),
			DisabledTests:                 tp.reportStats.disabledTestsApplied,
			UnskippableMarkerSuitesForced: tp.reportStats.unskippableMarkerSuitesForced,
			FullySkippedFiles:             fullySkippedFiles,
		},
		TestFilesToRun:     countTestFiles(tp.testFileWeights),
		EstimatedTimeSaved: tp.skippablePercentage,
	}
}

func (tp *TestPlanner) backendDurationApplicationsCount() int {
	count := 0
	for _, aggregate := range tp.suiteAggregates {
		if aggregate.DurationSource == testFileDurationSourceKnown {
			count++
		}
	}
	return count
}

func (tp *TestPlanner) backendSuitesAddedCount(mode discoveryMode) int {
	if mode == discoveryModeFull {
		return 0
	}
	return len(tp.suiteAggregates)
}

func (tp *TestPlanner) suitesWithoutBackendDurationsCount() int {
	count := 0
	for _, aggregate := range tp.suiteAggregates {
		if aggregate.DurationSource != testFileDurationSourceKnown {
			count++
		}
	}
	return count
}

func (tp *TestPlanner) filesWithoutBackendDurationsCount() int {
	count := 0
	for _, source := range tp.testFileDurationSources {
		if source == testFileDurationSourceDefault || source == "" {
			count++
		}
	}
	return count
}

func (tp *TestPlanner) expectedFullDuration() time.Duration {
	var total float64
	for testFile := range tp.testFiles {
		suiteKeys := tp.suitesBySourceFile[testFile]
		if len(suiteKeys) == 0 {
			total += float64(time.Duration(constants.DefaultTestFileWeight) * time.Millisecond)
			continue
		}
		for _, key := range suiteKeys {
			total += tp.suiteAggregates[key].TotalDuration
		}
	}
	return durationFromNanoseconds(total)
}

func (tp *TestPlanner) longSeparateRunnerSuitesReport(parallelRunners int, split splitScore) []testSuiteTimingReport {
	longThreshold := averageRunnerRuntimeDuration(split)
	if parallelRunners <= 1 || longThreshold <= 0 {
		return nil
	}

	distribution := tp.DistributeWeightedTestFiles(tp.testFileWeights, parallelRunners)
	suites := make([]testSuiteTimingReport, 0)
	for runnerIndex, runnerFiles := range distribution {
		if len(runnerFiles) != 1 {
			continue
		}

		sourceFile := runnerFiles[0]
		if time.Duration(tp.testFileWeights[sourceFile])*time.Millisecond <= longThreshold {
			continue
		}

		for _, key := range tp.suitesBySourceFile[sourceFile] {
			aggregate := tp.suiteAggregates[key]
			suite := newTestSuiteTimingReport(key, aggregate)
			if suite.EstimatedDuration <= longThreshold {
				continue
			}
			suite.Runner = runnerIndex
			suites = append(suites, suite)
		}
	}

	slices.SortFunc(suites, compareSeparateRunnerSuiteTiming)
	return suites
}

func averageRunnerRuntimeDuration(split splitScore) time.Duration {
	if split.parallelRunners <= 0 || split.totalRuntime <= 0 {
		return 0
	}
	return time.Duration(split.totalRuntime/split.parallelRunners) * time.Millisecond
}

func (tp *TestPlanner) slowestTestSuitesOverallReport(limit int) []testSuiteTimingReport {
	if limit <= 0 {
		return nil
	}

	slowest := make([]testSuiteTimingReport, 0, limit)
	for key, aggregate := range tp.suiteAggregates {
		suite := newTestSuiteTimingReport(key, aggregate)
		if suite.TotalDuration <= 0 && suite.EstimatedDuration <= 0 {
			continue
		}
		slowest = insertSlowestTestSuite(slowest, suite, limit)
	}
	return slowest
}

func insertSlowestTestSuite(slowest []testSuiteTimingReport, suite testSuiteTimingReport, limit int) []testSuiteTimingReport {
	position := len(slowest)
	for position > 0 && compareSuiteTimingByTotalDuration(suite, slowest[position-1]) < 0 {
		position--
	}

	if len(slowest) < limit {
		slowest = append(slowest, testSuiteTimingReport{})
		copy(slowest[position+1:], slowest[position:])
		slowest[position] = suite
		return slowest
	}

	if position == len(slowest) {
		return slowest
	}

	copy(slowest[position+1:], slowest[position:len(slowest)-1])
	slowest[position] = suite
	return slowest
}

func newTestSuiteTimingReport(key testSuiteKey, aggregate testSuiteAggregate) testSuiteTimingReport {
	module := aggregate.Module
	if module == "" {
		module = key.Module
	}
	suite := aggregate.Suite
	if suite == "" {
		suite = key.Suite
	}

	return testSuiteTimingReport{
		Runner:            -1,
		Module:            module,
		Suite:             suite,
		SourceFile:        aggregate.SourceFile,
		TotalDuration:     durationFromNanoseconds(aggregate.TotalDuration),
		EstimatedDuration: durationFromNanoseconds(aggregate.EstimatedDuration),
		DurationSource:    aggregate.DurationSource,
	}
}

func durationFromNanoseconds(value float64) time.Duration {
	if value <= 0 {
		return 0
	}
	return time.Duration(value)
}

func compareSeparateRunnerSuiteTiming(a, b testSuiteTimingReport) int {
	if a.Runner != b.Runner {
		if a.Runner < b.Runner {
			return -1
		}
		return 1
	}
	if result := compareDurationDesc(a.EstimatedDuration, b.EstimatedDuration); result != 0 {
		return result
	}
	if result := compareDurationDesc(a.TotalDuration, b.TotalDuration); result != 0 {
		return result
	}
	return compareSuiteIdentity(a, b)
}

func compareSuiteTimingByTotalDuration(a, b testSuiteTimingReport) int {
	if result := compareDurationDesc(a.TotalDuration, b.TotalDuration); result != 0 {
		return result
	}
	if result := compareDurationDesc(a.EstimatedDuration, b.EstimatedDuration); result != 0 {
		return result
	}
	return compareSuiteIdentity(a, b)
}

func compareDurationDesc(a, b time.Duration) int {
	if a > b {
		return -1
	}
	if a < b {
		return 1
	}
	return 0
}

func compareSuiteIdentity(a, b testSuiteTimingReport) int {
	if a.SourceFile < b.SourceFile {
		return -1
	}
	if a.SourceFile > b.SourceFile {
		return 1
	}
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
}

func (tp *TestPlanner) filesWithMixedDurationsCount() int {
	count := 0
	for _, source := range tp.testFileDurationSources {
		if source == testFileDurationSourceMixed {
			count++
		}
	}
	return count
}

// countTestFiles counts the test files of units, the parts of a split file
// as one.
func countTestFiles(units map[string]int) int {
	files := make(map[string]struct{}, len(units))
	for unit := range units {
		files[splitPartFile(unit)] = struct{}{}
	}
	return len(files)
}

// fullySkippedTestFiles counts the discovered test files that have nothing to
// run.
func (tp *TestPlanner) fullySkippedTestFiles() int {
	return max(len(tp.testFiles)-countTestFiles(tp.testFileWeights), 0)
}
