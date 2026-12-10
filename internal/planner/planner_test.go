package planner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DataDog/ddtest/internal/constants"
	"github.com/DataDog/ddtest/internal/discovery"
	"github.com/DataDog/ddtest/internal/environment"
	"github.com/DataDog/ddtest/internal/errcode"
	"github.com/DataDog/ddtest/internal/framework"
	"github.com/DataDog/ddtest/internal/platform"
	"github.com/DataDog/ddtest/internal/settings"
	"github.com/DataDog/ddtest/internal/telemetry"
	"github.com/DataDog/ddtest/internal/testoptimization"
	"github.com/DataDog/ddtest/internal/testoptimization/api"
	ciUtils "github.com/DataDog/ddtest/internal/utils"
)

// Mock implementations for testing

type plannerTelemetryClient struct {
	mu      sync.Mutex
	metrics map[string]float64
}

type plannerTelemetryMetric struct {
	client *plannerTelemetryClient
	key    string
}

func newPlannerTelemetryClient() *plannerTelemetryClient {
	return &plannerTelemetryClient{metrics: make(map[string]float64)}
}

func (c *plannerTelemetryClient) Count(name string, tags []string) telemetry.Metric {
	return &plannerTelemetryMetric{client: c, key: name + "|" + strings.Join(tags, ",")}
}

func (c *plannerTelemetryClient) Distribution(name string, tags []string) telemetry.Metric {
	return &plannerTelemetryMetric{client: c, key: name + "|" + strings.Join(tags, ",")}
}

func (c *plannerTelemetryClient) Flush(context.Context) error { return nil }

func (m *plannerTelemetryMetric) Submit(value float64) {
	m.client.mu.Lock()
	defer m.client.mu.Unlock()
	m.client.metrics[m.key] += value
}

func (c *plannerTelemetryClient) value(name string, tags ...string) float64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.metrics[name+"|"+strings.Join(tags, ",")]
}

func (c *plannerTelemetryClient) has(name string, tags ...string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.metrics[name+"|"+strings.Join(tags, ",")]
	return ok
}

// MockPlatform mocks a platform
type MockPlatform struct {
	platform.Platform
	PlatformName string
	Tags         map[string]string
	TagsErr      error
	Framework    framework.Framework
	TestLevel    settings.TestSkippingLevel
}

func (m *MockPlatform) Name() string {
	return m.PlatformName
}

func (m *MockPlatform) Detect(string) (bool, error) {
	return true, nil
}

func (m *MockPlatform) CreateTagsMap(context.Context) (map[string]string, error) {
	return m.Tags, m.TagsErr
}

func (m *MockPlatform) DetectFramework() (framework.Framework, error) {
	panic("framework must be selected before planning or execution")
}

func (m *MockPlatform) SanityCheck(ctx context.Context, env map[string]string) error {
	panic("planning must delegate discovery prerequisites to the framework")
}

func (m *MockPlatform) TestSkippingLevel() settings.TestSkippingLevel {
	if m.TestLevel == "" {
		return settings.TestSkippingLevelTest
	}
	return m.TestLevel
}

// MockFramework mocks a testing framework
type MockFramework struct {
	FrameworkName            string
	TestPatternValue         string
	Tests                    []testoptimization.Test
	TestFiles                []string
	Err                      error
	DiscoverTestsErr         error // If set, overrides Err for DiscoverTests
	OnDiscoverTests          func()
	RunTestsCalls            []RunTestsCall
	DiscoverTestsFiles       []discovery.TestFileSet
	FullDiscoveryUnsupported bool
	// TestFilterUnsupported and TestFilterErr are what SupportsTestFilter
	// reports for the environment the framework runs tests in.
	TestFilterUnsupported bool
	TestFilterErr         error
	SuiteSourceFiles      map[string]string
	UnskippableFiles      map[string]bool
	// ReportedUnskippableFiles are the files full discovery reports as unskippable, as an SDK's report does.
	ReportedUnskippableFiles []string
	mu                       sync.Mutex
}

type RunTestsCall struct {
	TestFiles []string
	EnvMap    map[string]string
}

func setPlannerTestsExcludePattern(t *testing.T, pattern string) {
	t.Helper()
	previous := os.Getenv("DD_TEST_OPTIMIZATION_RUNNER_TESTS_EXCLUDE_PATTERN")
	if err := os.Setenv("DD_TEST_OPTIMIZATION_RUNNER_TESTS_EXCLUDE_PATTERN", pattern); err != nil {
		t.Fatalf("failed to set tests_exclude_pattern env: %v", err)
	}
	settings.Init()

	t.Cleanup(func() {
		if previous == "" {
			if err := os.Unsetenv("DD_TEST_OPTIMIZATION_RUNNER_TESTS_EXCLUDE_PATTERN"); err != nil {
				t.Errorf("failed to unset tests_exclude_pattern env: %v", err)
			}
		} else {
			if err := os.Setenv("DD_TEST_OPTIMIZATION_RUNNER_TESTS_EXCLUDE_PATTERN", previous); err != nil {
				t.Errorf("failed to restore tests_exclude_pattern env: %v", err)
			}
		}
		settings.Init()
	})
}

func setPlannerTestsLocation(t *testing.T, pattern string) {
	t.Helper()
	previous := os.Getenv("DD_TEST_OPTIMIZATION_RUNNER_TESTS_LOCATION")
	if err := os.Setenv("DD_TEST_OPTIMIZATION_RUNNER_TESTS_LOCATION", pattern); err != nil {
		t.Fatalf("failed to set tests_location env: %v", err)
	}
	settings.Init()

	t.Cleanup(func() {
		if previous == "" {
			if err := os.Unsetenv("DD_TEST_OPTIMIZATION_RUNNER_TESTS_LOCATION"); err != nil {
				t.Errorf("failed to unset tests_location env: %v", err)
			}
		} else {
			if err := os.Setenv("DD_TEST_OPTIMIZATION_RUNNER_TESTS_LOCATION", previous); err != nil {
				t.Errorf("failed to restore tests_location env: %v", err)
			}
		}
		settings.Init()
	})
}

func setPlannerRuntimeTags(t *testing.T, tags string) {
	t.Helper()
	t.Cleanup(settings.Init)
	t.Setenv("DD_TEST_OPTIMIZATION_RUNNER_RUNTIME_TAGS", tags)
	settings.Init()
}

func setPlannerForceFullTestDiscovery(t *testing.T, enabled bool) {
	t.Helper()
	t.Cleanup(settings.Init)
	t.Setenv("DD_TEST_OPTIMIZATION_RUNNER_FORCE_FULL_TEST_DISCOVERY", strconv.FormatBool(enabled))
	settings.Init()
}

func setPlannerStrictDiscovery(t *testing.T, enabled bool) {
	t.Helper()
	t.Cleanup(settings.Init)
	t.Setenv("DD_TEST_OPTIMIZATION_RUNNER_STRICT_DISCOVERY", strconv.FormatBool(enabled))
	settings.Init()
}

func (m *MockFramework) Name() string {
	return m.FrameworkName
}

func (m *MockFramework) SupportsTestFilter(ctx context.Context) (bool, error) {
	return !m.TestFilterUnsupported, m.TestFilterErr
}

func (m *MockFramework) Detect(string) (bool, error) {
	return true, nil
}

func (m *MockFramework) TestPattern() string {
	if m.TestPatternValue != "" {
		return m.TestPatternValue
	}
	if m.Err != nil && len(m.TestFiles) == 0 {
		return "["
	}
	ensureMockTestFiles(m.TestFiles)
	return mockTestFilesPattern(m.TestFiles)
}

var (
	mockTestFilesMu      sync.Mutex
	mockTestFilesCreated []string
	mockTestDirsCreated  []string
)

func ensureMockTestFiles(files []string) {
	mockTestFilesMu.Lock()
	defer mockTestFilesMu.Unlock()

	cleanupMockTestFilesLocked()
	for _, file := range files {
		if file == "" {
			continue
		}

		absFile, err := filepath.Abs(file)
		if err != nil {
			panic(err)
		}
		if _, err := os.Stat(absFile); err == nil {
			continue
		} else if !os.IsNotExist(err) {
			panic(err)
		}

		dir := filepath.Dir(absFile)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			panic(err)
		}
		mockTestDirsCreated = append(mockTestDirsCreated, dir)
		if err := os.WriteFile(absFile, []byte("# mock test\n"), 0o644); err != nil {
			panic(err)
		}
		mockTestFilesCreated = append(mockTestFilesCreated, absFile)
	}
}

func cleanupMockTestFilesLocked() {
	for _, file := range mockTestFilesCreated {
		_ = os.Remove(file)
	}
	for i := len(mockTestDirsCreated) - 1; i >= 0; i-- {
		_ = os.Remove(mockTestDirsCreated[i])
	}
	mockTestFilesCreated = nil
	mockTestDirsCreated = nil
}

func TestMain(m *testing.M) {
	discoveryCacheGitOutput = func(args ...string) ([]byte, error) {
		return nil, errors.New("test discovery cache disabled by default")
	}
	_ = os.RemoveAll(filepath.Dir(filepath.Dir(discovery.TestsFilePath)))
	code := m.Run()
	mockTestFilesMu.Lock()
	cleanupMockTestFilesLocked()
	mockTestFilesMu.Unlock()
	_ = os.RemoveAll(filepath.Dir(filepath.Dir(discovery.TestsFilePath)))
	os.Exit(code)
}

func mockTestFilesPattern(files []string) string {
	if len(files) == 0 {
		return ""
	}

	normalized := make([]string, 0, len(files))
	for _, file := range files {
		normalized = append(normalized, filepath.ToSlash(filepath.Clean(file)))
	}
	if len(normalized) == 1 {
		return normalized[0]
	}
	return "{" + strings.Join(normalized, ",") + "}"
}

func (m *MockFramework) DiscoverTestFiles(ctx context.Context, testFiles discovery.TestFileSet) ([]string, error) {
	if testFiles.Empty() {
		return []string{}, nil
	}
	if testFiles.UseExplicitFiles() {
		return testFiles.ExplicitFiles, nil
	}
	return discovery.DiscoverTestFiles(testFiles.Pattern, settings.GetTestsExcludePattern())
}

func (m *MockFramework) DiscoverTests(ctx context.Context, testFiles discovery.TestFileSet) (discovery.CommandReport, error) {
	m.mu.Lock()
	m.DiscoverTestsFiles = append(m.DiscoverTestsFiles, testFiles)
	m.mu.Unlock()
	if m.FullDiscoveryUnsupported {
		return discovery.CommandReport{}, framework.ErrFullTestDiscoveryUnsupported
	}
	if m.OnDiscoverTests != nil {
		m.OnDiscoverTests()
	}
	if m.DiscoverTestsErr != nil {
		return discovery.CommandReport{}, m.DiscoverTestsErr
	}
	if m.Err != nil {
		return discovery.CommandReport{}, m.Err
	}
	return discovery.CommandReport{Tests: m.Tests, UnskippableFiles: m.ReportedUnskippableFiles}, writeDiscoveryTests(m.Tests)
}

func writeDiscoveryTests(tests []testoptimization.Test) error {
	if err := os.MkdirAll(filepath.Dir(discovery.TestsFilePath), 0755); err != nil {
		return err
	}
	file, err := os.Create(discovery.TestsFilePath)
	if err != nil {
		return err
	}
	defer func() {
		_ = file.Close()
	}()
	encoder := json.NewEncoder(file)
	for _, test := range tests {
		if err := encoder.Encode(test); err != nil {
			return err
		}
	}
	return nil
}

func (m *MockFramework) RunTests(ctx context.Context, testFiles []string, envMap map[string]string) error {
	// Record the call
	m.mu.Lock()
	m.RunTestsCalls = append(m.RunTestsCalls, RunTestsCall{
		TestFiles: slices.Clone(testFiles),
		EnvMap:    maps.Clone(envMap),
	})
	m.mu.Unlock()
	return m.Err
}

func (m *MockFramework) Platform() framework.PlatformEnvironment { return nil }

func (m *MockFramework) SupportsFullTestDiscovery() bool {
	return !m.FullDiscoveryUnsupported
}

func (m *MockFramework) SourceFileForSuite(suite string) (string, bool) {
	if m.SuiteSourceFiles != nil {
		sourceFile, ok := m.SuiteSourceFiles[suite]
		return sourceFile, ok
	}
	if suite == "" {
		return "", false
	}
	return suite, true
}

func (m *MockFramework) HasUnskippableMarker(testFile string) bool {
	return m.UnskippableFiles[testFile]
}

func (m *MockFramework) GetRunTestsCallsCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.RunTestsCalls)
}

func (m *MockFramework) GetRunTestsCalls() []RunTestsCall {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.RunTestsCalls)
}

type longRunningDiscoveryFramework struct {
	MockFramework
}

func (m *longRunningDiscoveryFramework) DiscoverTests(ctx context.Context, testFiles discovery.TestFileSet) (discovery.CommandReport, error) {
	<-ctx.Done()
	return discovery.CommandReport{}, ctx.Err()
}

// MockTestOptimizationClient mocks the test optimization client
type MockTestOptimizationClient struct {
	InitializeCalled           bool
	InitializeErr              error
	Settings                   *api.SettingsResponseData
	Skippables                 api.Skippables
	GetSkippablesCalled        bool
	KnownTests                 *api.KnownTestsResponseData
	TestManagementTests        *api.TestManagementTestsResponseDataModules
	DisabledTests              map[string]bool
	Durations                  map[string]map[string]api.TestSuiteDurationInfo
	BackendRequestTimingValues testoptimization.BackendRequestTimings
	DurationsCalled            bool
	ShutdownCalled             bool
	Tags                       map[string]string
}

func testSkippables(tests map[string]bool) api.Skippables {
	skippables := api.NewSkippables()
	if tests != nil {
		skippables.Tests = api.SkippableTests(tests)
	}
	return skippables
}

func (m *MockTestOptimizationClient) Initialize(tags map[string]string) error {
	m.InitializeCalled = true
	if m.Tags == nil {
		m.Tags = make(map[string]string)
	}
	maps.Copy(m.Tags, tags)
	return m.InitializeErr
}

func (m *MockTestOptimizationClient) GetSettings() *api.SettingsResponseData {
	return m.Settings
}

func (m *MockTestOptimizationClient) GetSkippables() api.Skippables {
	m.GetSkippablesCalled = true
	if m.Settings != nil && !m.Settings.TestsSkipping {
		return api.NewSkippables()
	}
	skippables := m.Skippables
	if skippables.Tests == nil {
		skippables.Tests = api.SkippableTests{}
	}
	if skippables.Suites == nil {
		skippables.Suites = api.SkippableSuites{}
	}
	m.Skippables = skippables
	return skippables
}

func (m *MockTestOptimizationClient) GetKnownTests() *api.KnownTestsResponseData {
	return m.KnownTests
}

func (m *MockTestOptimizationClient) GetTestManagementTestsData() *api.TestManagementTestsResponseDataModules {
	return m.TestManagementTests
}

func (m *MockTestOptimizationClient) GetDisabledTests() map[string]bool {
	if m.DisabledTests != nil {
		return m.DisabledTests
	}

	disabledTests := make(map[string]bool)
	if m.TestManagementTests == nil {
		return disabledTests
	}

	for module, suites := range m.TestManagementTests.Modules {
		for suite, tests := range suites.Suites {
			for name, test := range tests.Tests {
				if !test.Properties.Disabled || test.Properties.AttemptToFix {
					continue
				}
				disabledTest := testoptimization.Test{
					Module: module,
					Suite:  suite,
					Name:   name,
				}
				disabledTests[disabledTest.FQN()] = true
			}
		}
	}

	return disabledTests
}

func (m *MockTestOptimizationClient) GetTestSuiteDurations() *api.TestSuiteDurationsResponseData {
	m.DurationsCalled = true
	if m.Durations == nil {
		return &api.TestSuiteDurationsResponseData{
			TestSuites: map[string]map[string]api.TestSuiteDurationInfo{},
		}
	}
	return &api.TestSuiteDurationsResponseData{TestSuites: m.Durations}
}

func (m *MockTestOptimizationClient) BackendRequestTimings() testoptimization.BackendRequestTimings {
	return m.BackendRequestTimingValues
}

func (m *MockTestOptimizationClient) StoreCacheAndExit() {
	m.ShutdownCalled = true
}

type waitForDiscoveryOptimizationClient struct {
	MockTestOptimizationClient
	discoveryStarted <-chan struct{}
	mu               sync.Mutex
	timedOut         bool
}

func (m *waitForDiscoveryOptimizationClient) GetSettings() *api.SettingsResponseData {
	select {
	case <-m.discoveryStarted:
	case <-time.After(500 * time.Millisecond):
		m.mu.Lock()
		m.timedOut = true
		m.mu.Unlock()
	}
	return m.Settings
}

func (m *waitForDiscoveryOptimizationClient) TimedOut() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.timedOut
}

// settingsCheckedDiscoveryFramework blocks full discovery until the backend
// settings goroutine has made its cancellation decision, so tests can
// deterministically observe whether discovery was cancelled or kept running.
type settingsCheckedDiscoveryFramework struct {
	MockFramework
	settingsChecked <-chan struct{}
}

func (m *settingsCheckedDiscoveryFramework) DiscoverTests(ctx context.Context, testFiles discovery.TestFileSet) (discovery.CommandReport, error) {
	select {
	case <-m.settingsChecked:
	case <-ctx.Done():
	}
	if err := ctx.Err(); err != nil {
		return discovery.CommandReport{}, err
	}
	return m.MockFramework.DiscoverTests(ctx, testFiles)
}

// settingsCheckingOptimizationClient signals settingsChecked from the backend
// settings goroutine after its full discovery cancellation decision has been
// made, coordinating with settingsCheckedDiscoveryFramework.
type settingsCheckingOptimizationClient struct {
	MockTestOptimizationClient
	settingsChecked chan struct{}
	once            sync.Once
}

func (m *settingsCheckingOptimizationClient) GetDisabledTests() map[string]bool {
	m.once.Do(func() { close(m.settingsChecked) })
	return m.MockTestOptimizationClient.GetDisabledTests()
}

// MockCIProvider mocks a CI provider
type MockCIProvider struct {
	ProviderName    string
	ConfigureCalled bool
	ConfigureErr    error
	ParallelRunners int
}

func (m *MockCIProvider) Name() string {
	return m.ProviderName
}

func (m *MockCIProvider) Configure(plan environment.CIPlan) error {
	m.ConfigureCalled = true
	m.ParallelRunners = plan.ParallelRunners
	return m.ConfigureErr
}

// MockCIProviderDetector mocks CI provider detection
type MockCIProviderDetector struct {
	CIProvider environment.CIProvider
	Err        error
}

func (m *MockCIProviderDetector) DetectCIProvider() (environment.CIProvider, error) {
	return m.CIProvider, m.Err
}

// Helper function to create a default mock CI provider detector that returns no provider
func newDefaultMockCIProviderDetector() *MockCIProviderDetector {
	return &MockCIProviderDetector{
		Err: errors.New("no CI provider detected"),
	}
}

func assertFileContent(t *testing.T, path string, expected string) {
	t.Helper()

	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("failed to read %s: %v", path, err)
	}
	if string(content) != expected {
		t.Fatalf("expected %s content %q, got %q", path, expected, string(content))
	}
}

func gitTestEnv() []string {
	return append(os.Environ(),
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
	)
}

func testOptimizationSettings(tiaEnabled, testsSkipping, testManagementEnabled bool) *api.SettingsResponseData {
	settings := &api.SettingsResponseData{
		ItrEnabled:    tiaEnabled,
		TestsSkipping: testsSkipping,
	}
	settings.TestManagement.Enabled = testManagementEnabled
	return settings
}

func testOptimizationClientRequiringFullDiscovery() *MockTestOptimizationClient {
	unmatchedSkippableTest := testoptimization.Test{
		Module: "rspec",
		Suite:  "UnmatchedSuite",
		Name:   "unmatched",
	}
	return &MockTestOptimizationClient{
		Settings: testOptimizationSettings(true, true, false),
		Skippables: testSkippables(map[string]bool{
			unmatchedSkippableTest.DatadogTestId(): true,
		}),
	}
}

func TestNew(t *testing.T) {
	runner := New(&MockPlatform{}, &MockFramework{})

	if runner == nil {
		t.Error("New() should return non-nil TestPlanner")
		return
	}

	if len(runner.testFiles) != 0 {
		t.Error("New() should initialize testFiles to empty map")
	}

	if len(runner.suiteAggregates) != 0 {
		t.Error("New() should initialize suiteAggregates to empty map")
	}

	if len(runner.suitesBySourceFile) != 0 {
		t.Error("New() should initialize suitesBySourceFile to empty map")
	}

	if runner.skippablePercentage != 0.0 {
		t.Errorf("New() should initialize skippablePercentage to 0.0, got %f", runner.skippablePercentage)
	}

	if runner.platform == nil || runner.framework == nil {
		t.Error("New() should retain platform and framework")
	}

	if runner.newOptimizationClient == nil {
		t.Error("New() should initialize optimization client factory")
	}
}

func TestNewWithTelemetry(t *testing.T) {
	telemetryClient := telemetry.NoopClient()
	p, fw := &MockPlatform{}, &MockFramework{}
	planner := NewWithTelemetry(p, fw, telemetryClient)
	if planner.platform != p || planner.framework != fw {
		t.Fatal("constructor did not retain the selected platform and framework")
	}

	if planner.telemetryClient != telemetryClient {
		t.Fatal("NewWithTelemetry() did not retain the injected client")
	}
}

func TestNewWithDependencies(t *testing.T) {
	mockPlatform := &MockPlatform{Framework: &MockFramework{}}
	mockOptimizationClient := &MockTestOptimizationClient{}
	mockCIProviderDetector := newDefaultMockCIProviderDetector()

	runner := NewWithDependencies(mockPlatform, mockPlatform.Framework, mockOptimizationClient, mockCIProviderDetector)

	if runner == nil {
		t.Error("NewWithDependencies() should return non-nil TestPlanner")
		return
	}

	if runner.platform != mockPlatform || runner.framework != mockPlatform.Framework {
		t.Error("NewWithDependencies() should retain injected platform and framework")
	}

	if runner.optimizationClient != mockOptimizationClient {
		t.Error("NewWithDependencies() should use injected optimizationClient")
	}

	if len(runner.testFiles) != 0 {
		t.Error("NewWithDependencies() should initialize testFiles to empty map")
	}

	if len(runner.suiteAggregates) != 0 {
		t.Error("NewWithDependencies() should initialize suiteAggregates to empty map")
	}

	if len(runner.suitesBySourceFile) != 0 {
		t.Error("NewWithDependencies() should initialize suitesBySourceFile to empty map")
	}
}

func TestTestPlanner_PreparePlanningData_CreatesOptimizationClientWithDetectedTestSkippingLevel(t *testing.T) {
	tempDir := t.TempDir()
	oldWd, _ := os.Getwd()
	defer func() { _ = os.Chdir(oldWd) }()
	if err := os.Chdir(tempDir); err != nil {
		t.Fatalf("failed to chdir: %v", err)
	}
	if err := os.MkdirAll("src", 0o755); err != nil {
		t.Fatalf("failed to create test directory: %v", err)
	}
	if err := os.WriteFile("src/a.test.js", []byte("test('a', () => {})"), 0o644); err != nil {
		t.Fatalf("failed to write test file: %v", err)
	}

	mockOptimizationClient := &MockTestOptimizationClient{
		Settings: testOptimizationSettings(false, false, false),
	}
	var capturedLevel settings.TestSkippingLevel
	runner := newTestPlannerWithDefaults()
	mockPlatform := &MockPlatform{
		PlatformName: "javascript",
		Tags:         map[string]string{},
		Framework: &MockFramework{
			FrameworkName:            "jest",
			TestFiles:                []string{"src/a.test.js"},
			FullDiscoveryUnsupported: true,
			SuiteSourceFiles: map[string]string{
				"src/a.test.js": "src/a.test.js",
			},
		},
		TestLevel: settings.TestSkippingLevelSuite,
	}
	runner.platform = mockPlatform
	runner.framework = mockPlatform.Framework
	runner.newOptimizationClient = func(testSkippingLevel settings.TestSkippingLevel) testOptimizationClient {
		capturedLevel = testSkippingLevel
		return mockOptimizationClient
	}
	runner.ciProviderDetector = newDefaultMockCIProviderDetector()

	if err := runner.PreparePlanningData(context.Background()); err != nil {
		t.Fatalf("PreparePlanningData() should not return error, got: %v", err)
	}

	if capturedLevel != settings.TestSkippingLevelSuite {
		t.Fatalf("optimization client test skipping level = %q, want %q", capturedLevel, settings.TestSkippingLevelSuite)
	}
}

func TestTestPlanner_Setup_WithParallelRunners(t *testing.T) {
	// Create a temporary directory for test output
	tempDir := t.TempDir()

	// Save current working directory and change to temp dir
	oldWd, _ := os.Getwd()
	defer func() { _ = os.Chdir(oldWd) }()
	_ = os.Chdir(tempDir)

	// Create .testoptimization directory
	_ = os.MkdirAll(constants.PlanDirectory, 0755)

	// Set parallelism to 1 to test single runner behavior
	_ = os.Setenv("DD_TEST_OPTIMIZATION_RUNNER_MIN_PARALLELISM", "1")
	_ = os.Setenv("DD_TEST_OPTIMIZATION_RUNNER_MAX_PARALLELISM", "1")
	defer func() {
		_ = os.Unsetenv("DD_TEST_OPTIMIZATION_RUNNER_MIN_PARALLELISM")
		_ = os.Unsetenv("DD_TEST_OPTIMIZATION_RUNNER_MAX_PARALLELISM")
	}()
	settings.Init()
	logs := captureLogs(t)

	// Setup mocks for a test with 40% skippable percentage
	mockFramework := &MockFramework{
		FrameworkName: "rspec",
		Tests: []testoptimization.Test{
			{Module: "rspec", Suite: "TestSuite1", Name: "test1", Parameters: "", SuiteSourceFile: "test/file1_test.rb"},
			{Module: "rspec", Suite: "TestSuite1", Name: "test2", Parameters: "", SuiteSourceFile: "test/file1_test.rb"},
			{Module: "rspec", Suite: "TestSuite2", Name: "test3", Parameters: "", SuiteSourceFile: "test/file2_test.rb"},
			{Module: "rspec", Suite: "TestSuite3", Name: "test4", Parameters: "", SuiteSourceFile: "test/file3_test.rb"},
			{Module: "rspec", Suite: "TestSuite4", Name: "test5", Parameters: "", SuiteSourceFile: "test/file4_test.rb"},
		},
	}

	mockPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags:         map[string]string{"platform": "ruby"},
		Framework:    mockFramework,
	}
	mockOptimizationClient := &MockTestOptimizationClient{
		Settings: testOptimizationSettings(true, true, false),
		Skippables: testSkippables(map[string]bool{
			(&testoptimization.Test{Module: "rspec", Suite: "TestSuite1", Name: "test2"}).DatadogTestId(): true, // Skip test2
			(&testoptimization.Test{Module: "rspec", Suite: "TestSuite4", Name: "test5"}).DatadogTestId(): true, // Skip test5
		}),
	}

	runner := NewWithDependencies(mockPlatform, mockPlatform.Framework, mockOptimizationClient, newDefaultMockCIProviderDetector())
	var reportOutput bytes.Buffer
	runner.reportWriter = &reportOutput

	// Run Setup
	err := runner.Plan(context.Background())
	if err != nil {
		t.Fatalf("Setup() should not return error, got: %v", err)
	}

	// Expected: 1 (since max=1)
	content, err := os.ReadFile(constants.ParallelRunnersOutputPath)
	if err != nil {
		t.Fatalf("Failed to read parallel runners file: %v", err)
	}

	expected := "1"
	if string(content) != expected {
		t.Errorf("Expected parallel runners file content '%s', got '%s'", expected, string(content))
	}

	report := reportOutput.String()
	for _, expectedReportLine := range []string{
		"Planning\n",
		"  Split selection\n",
		"    Estimated runtime with TIA:",
		"    Selected: 1 runner",
		"    Expected wall time:",
		"    Imbalance:",
	} {
		if !strings.Contains(report, expectedReportLine) {
			t.Errorf("Expected report to contain %q, got report: %s", expectedReportLine, report)
		}
	}

	logOutput := logs.String()
	if strings.Contains(logOutput, "Test execution planning completed") {
		t.Errorf("Expected selected split information to be reported, not logged, got logs: %s", logOutput)
	}
}

func TestTestPlanner_Plan_WritesManifestAndRunnerLayout(t *testing.T) {
	tempDir := t.TempDir()
	oldWd, _ := os.Getwd()
	defer func() { _ = os.Chdir(oldWd) }()
	_ = os.Chdir(tempDir)

	_ = os.Setenv("DD_TEST_OPTIMIZATION_RUNNER_MIN_PARALLELISM", "1")
	_ = os.Setenv("DD_TEST_OPTIMIZATION_RUNNER_MAX_PARALLELISM", "1")
	defer func() {
		_ = os.Unsetenv("DD_TEST_OPTIMIZATION_RUNNER_MIN_PARALLELISM")
		_ = os.Unsetenv("DD_TEST_OPTIMIZATION_RUNNER_MAX_PARALLELISM")
	}()
	settings.Init()

	mockFramework := &MockFramework{
		FrameworkName: "rspec",
		TestFiles:     []string{"test/file1_test.rb", "test/file2_test.rb"},
		Tests: []testoptimization.Test{
			{Module: "rspec", Suite: "TestSuite1", Name: "test1", Parameters: "", SuiteSourceFile: "test/file1_test.rb"},
			{Module: "rspec", Suite: "TestSuite2", Name: "test2", Parameters: "", SuiteSourceFile: "test/file2_test.rb"},
		},
	}
	mockPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags:         map[string]string{"platform": "ruby"},
		Framework:    mockFramework,
	}

	runner := NewWithDependencies(
		mockPlatform, mockPlatform.Framework,
		&MockTestOptimizationClient{Skippables: testSkippables(map[string]bool{})},
		newDefaultMockCIProviderDetector(),
	)

	if err := runner.Plan(context.Background()); err != nil {
		t.Fatalf("Plan() should not return error, got: %v", err)
	}

	assertFileContent(t, constants.ManifestPath, constants.ManifestVersion+"\n")

	expectedTestFiles := "test/file1_test.rb\ntest/file2_test.rb\n"
	assertFileContent(t, constants.TestFilesOutputPath, expectedTestFiles)

	assertFileContent(t, constants.ParallelRunnersOutputPath, "1")
	assertFileContent(t, constants.SkippablePercentageOutputPath, "0.00")

	assertFileContent(t, filepath.Join(constants.TestsSplitDir, "runner-0"), expectedTestFiles)

	t.Run("metadata write failure fails planning", func(t *testing.T) {
		if err := os.Remove(constants.PlanMetadataPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(constants.PlanMetadataPath, 0755); err != nil {
			t.Fatal(err)
		}
		if err := runner.Plan(context.Background()); errcode.CodeOf(err) != errcode.PlanMetadataWriteFailed {
			t.Fatalf("Plan() = %v, want metadata write error", err)
		}
	})
}

func TestTestPlanner_Plan_JestSuiteSkippingFetchesSkippablesWithoutFullDiscovery(t *testing.T) {
	tempDir := t.TempDir()
	oldWd, _ := os.Getwd()
	defer func() { _ = os.Chdir(oldWd) }()
	if err := os.Chdir(tempDir); err != nil {
		t.Fatalf("failed to chdir: %v", err)
	}

	t.Cleanup(func() { settings.Init() })
	t.Setenv("DD_TEST_OPTIMIZATION_RUNNER_MIN_PARALLELISM", "1")
	t.Setenv("DD_TEST_OPTIMIZATION_RUNNER_MAX_PARALLELISM", "1")
	t.Setenv("DD_TEST_OPTIMIZATION_RUNNER_REPORT_ENABLED", "false")
	t.Setenv("DD_TEST_OPTIMIZATION_RUNNER_TEST_DISCOVERY_CACHE", filepath.Join(tempDir, "test-discovery-cache.json"))
	settings.Init()

	mockFramework := &MockFramework{
		FrameworkName:            "jest",
		TestFiles:                []string{"src/a.test.js", "src/b.test.ts"},
		FullDiscoveryUnsupported: true,
	}
	mockPlatform := &MockPlatform{
		PlatformName: "javascript",
		Tags:         map[string]string{"language": "javascript"},
		Framework:    mockFramework,
		TestLevel:    settings.TestSkippingLevelSuite,
	}
	mockOptimizationClient := &MockTestOptimizationClient{
		Settings: testOptimizationSettings(true, true, false),
		Skippables: api.Skippables{
			Suites: api.SkippableSuites{
				{Module: "jest", Suite: "src/a.test.js"}: true,
			},
		},
		Durations: map[string]map[string]api.TestSuiteDurationInfo{
			"jest": {
				"src/a.test.js": {SourceFile: "src/a.test.js", Duration: api.DurationPercentiles{P50: "1000000000"}},
				"src/b.test.ts": {SourceFile: "src/b.test.ts", Duration: api.DurationPercentiles{P50: "1000000000"}},
			},
		},
	}

	runner := NewWithDependencies(
		mockPlatform, mockPlatform.Framework,
		mockOptimizationClient,
		newDefaultMockCIProviderDetector(),
	)
	telemetryClient := newPlannerTelemetryClient()
	commandAttributeTracker := telemetry.NewCLICommandAttributeTracker(telemetryClient)
	runner.telemetryClient = commandAttributeTracker

	if err := runner.Plan(context.Background()); err != nil {
		t.Fatalf("Plan() should not return error, got: %v", err)
	}
	wantCommandAttributes := telemetry.CLICommandAttributes{
		Platform:         "javascript",
		Framework:        "jest",
		TestSkippingMode: "suite",
	}
	if got := commandAttributeTracker.Attributes(); got != wantCommandAttributes {
		t.Fatalf("CLI command attributes = %#v, want %#v", got, wantCommandAttributes)
	}

	if !mockOptimizationClient.GetSkippablesCalled {
		t.Fatal("expected planner to fetch suite skippables when full test discovery is unsupported")
	}
	report := runner.newPlanReportData(splitScore{})
	if report.Skippables.TestSkippingLevel != settings.TestSkippingLevelSuite ||
		report.Skippables.TIATests != 0 ||
		report.Skippables.TIASuites != 1 {
		t.Errorf("expected suite-level skippables to be reported separately, got %+v", report.Skippables)
	}
	if report.Planning.Discovery.Mode != discoveryModeFast ||
		report.Planning.Discovery.TestFiles != 2 ||
		report.Planning.Discovery.Suites != 0 {
		t.Errorf("expected fast discovery report with files but no local suites, got %+v", report.Planning.Discovery)
	}
	if cacheResult := report.Planning.Discovery.Cache; cacheResult != (discoveryCacheResult{}) {
		t.Errorf("expected cache result to be empty when full discovery is not applicable, got %+v", cacheResult)
	}
	if report.Planning.Durations.BackendDurationsApplied != 2 ||
		report.Planning.Durations.BackendSuitesAdded != 2 ||
		report.Planning.Durations.SuitesWithoutDurations != 0 {
		t.Errorf("expected backend duration application report for fast discovery, got %+v", report.Planning.Durations)
	}
	if report.Planning.Skipping.TIASuites != 1 ||
		report.Planning.Skipping.FullySkippedFiles != 1 ||
		report.Planning.TestFilesToRun != 1 {
		t.Errorf("expected suite skip application report, got planning=%+v", report.Planning)
	}

	expectedTestFiles := "src/b.test.ts\n"
	assertFileContent(t, constants.TestFilesOutputPath, expectedTestFiles)
	assertFileContent(t, constants.SkippablePercentageOutputPath, "50.00")
	assertFileContent(t, filepath.Join(constants.TestsSplitDir, "runner-0"), expectedTestFiles)
	discoveryTags := []string{"discovery_mode:fast", "success:true", "platform:javascript", "framework:jest"}
	if !telemetryClient.has("ddtest.test_discovery.duration_ms", discoveryTags...) {
		t.Fatal("expected fast discovery duration telemetry")
	}
	if got := telemetryClient.value("ddtest.test_discovery.test_files", discoveryTags...); got != 2 {
		t.Fatalf("fast discovery test files = %v, want 2", got)
	}
	planningTags := []string{
		"platform:javascript",
		"framework:jest",
		"test_skipping_mode:suite",
		"discovery_mode:fast",
		"tia_enabled:true",
	}
	if !telemetryClient.has("ddtest.planning.decision", append(slices.Clone(planningTags),
		"reason:single_runner_only", "target_status:disabled")...) {
		t.Fatal("expected planning decision telemetry")
	}
	if got := telemetryClient.value("ddtest.planning.test_files", append(slices.Clone(planningTags), "state:discovered")...); got != 2 {
		t.Fatalf("planning discovered test files = %v, want 2", got)
	}
	if got := telemetryClient.value("ddtest.planning.test_files", append(slices.Clone(planningTags), "state:runnable")...); got != 1 {
		t.Fatalf("planning runnable test files = %v, want 1", got)
	}
	if got := telemetryClient.value("ddtest.planning.test_files", append(slices.Clone(planningTags), "state:fully_skipped")...); got != 1 {
		t.Fatalf("planning fully skipped test files = %v, want 1", got)
	}
	if got := telemetryClient.value("ddtest.planning.test_file_durations", append(slices.Clone(planningTags), "source:backend")...); got != 1 {
		t.Fatalf("planning backend duration test files = %v, want 1", got)
	}
	if got := telemetryClient.value("ddtest.planning.test_file_durations", append(slices.Clone(planningTags), "source:default")...); got != 0 {
		t.Fatalf("planning default duration test files = %v, want 0", got)
	}
	if got := telemetryClient.value("ddtest.planning.estimated_time_saved_pct", planningTags...); got != 50 {
		t.Fatalf("planning estimated time saved = %v, want 50", got)
	}
	if got := telemetryClient.value("ddtest.planning.parallel_runners", planningTags...); got != 1 {
		t.Fatalf("planning parallel runners = %v, want 1", got)
	}
	if got := telemetryClient.value("ddtest.planning.expected_full_runtime_ms", planningTags...); got != 2000 {
		t.Fatalf("planning expected full runtime = %v, want 2000", got)
	}
	if got := telemetryClient.value("ddtest.planning.expected_runnable_runtime_ms", planningTags...); got != 1000 {
		t.Fatalf("planning expected runnable runtime = %v, want 1000", got)
	}
	if got := telemetryClient.value("ddtest.planning.expected_wall_time_ms", planningTags...); got != 1000 {
		t.Fatalf("planning expected wall time = %v, want 1000", got)
	}
	if got := telemetryClient.value("ddtest.planning.split_imbalance_pct", planningTags...); got != 0 {
		t.Fatalf("planning split imbalance = %v, want 0", got)
	}
	if got := telemetryClient.value("ddtest.planning.disabled_tests", planningTags...); got != 0 {
		t.Fatalf("planning disabled tests = %v, want 0", got)
	}
	if got := telemetryClient.value("ddtest.planning.forced_run_suites", planningTags...); got != 0 {
		t.Fatalf("planning forced run suites = %v, want 0", got)
	}
}

func TestPlanningDecisionReason(t *testing.T) {
	tests := []struct {
		name              string
		selection         splitSelection
		runnableTestFiles int
		wantReason        telemetry.PlanningDecisionReason
		wantTargetStatus  telemetry.PlanningTargetStatus
	}{
		{
			name:              "no runnable tests",
			selection:         splitSelection{selected: splitScore{parallelRunners: 2}},
			runnableTestFiles: 0,
			wantReason:        telemetry.PlanningDecisionNoRunnableTests,
			wantTargetStatus:  telemetry.PlanningTargetDisabled,
		},
		{
			name: "single runner only",
			selection: splitSelection{
				selected:   splitScore{parallelRunners: 1, wallTime: 1000},
				candidates: []splitScore{{parallelRunners: 1, wallTime: 1000}},
			},
			runnableTestFiles: 1,
			wantReason:        telemetry.PlanningDecisionSingleRunnerOnly,
			wantTargetStatus:  telemetry.PlanningTargetDisabled,
		},
		{
			name: "lowest score without target",
			selection: splitSelection{
				selected:   splitScore{parallelRunners: 2, wallTime: 1000},
				candidates: []splitScore{{parallelRunners: 1, wallTime: 2000}, {parallelRunners: 2, wallTime: 1000}},
			},
			runnableTestFiles: 2,
			wantReason:        telemetry.PlanningDecisionLowestScore,
			wantTargetStatus:  telemetry.PlanningTargetDisabled,
		},
		{
			name: "target met by lowest score",
			selection: splitSelection{
				selected:          splitScore{parallelRunners: 2, wallTime: 1000},
				bestWithoutTarget: splitScore{parallelRunners: 2, wallTime: 1000},
				targetTime:        1500 * time.Millisecond,
			},
			runnableTestFiles: 2,
			wantReason:        telemetry.PlanningDecisionTargetMetLowestScore,
			wantTargetStatus:  telemetry.PlanningTargetMet,
		},
		{
			name: "target changes selection",
			selection: splitSelection{
				selected:          splitScore{parallelRunners: 3, wallTime: 900},
				bestWithoutTarget: splitScore{parallelRunners: 2, wallTime: 1100},
				targetTime:        time.Second,
			},
			runnableTestFiles: 3,
			wantReason:        telemetry.PlanningDecisionTargetMetChangedSelection,
			wantTargetStatus:  telemetry.PlanningTargetMet,
		},
		{
			name: "target unreachable",
			selection: splitSelection{
				selected:   splitScore{parallelRunners: 3, wallTime: 1100},
				targetTime: time.Second,
			},
			runnableTestFiles: 3,
			wantReason:        telemetry.PlanningDecisionTargetUnreachableLowestWall,
			wantTargetStatus:  telemetry.PlanningTargetMissed,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := planningDecisionReason(test.selection, test.runnableTestFiles); got != test.wantReason {
				t.Errorf("planningDecisionReason() = %q, want %q", got, test.wantReason)
			}
			if got := planningTargetStatus(test.selection); got != test.wantTargetStatus {
				t.Errorf("planningTargetStatus() = %q, want %q", got, test.wantTargetStatus)
			}
		})
	}
}

func TestSplitImbalancePercent(t *testing.T) {
	if got := splitImbalancePercent(splitScore{wallTime: 1000, imbalance: 250}); got != 25 {
		t.Fatalf("splitImbalancePercent() = %v, want 25", got)
	}
	if got := splitImbalancePercent(splitScore{}); got != 0 {
		t.Fatalf("splitImbalancePercent() for empty split = %v, want 0", got)
	}
}

func TestTestPlanner_PreparePlanningData_RubySuiteModeSkipsFullDiscoveryAndSkipsFile(t *testing.T) {
	tempDir := t.TempDir()
	oldWd, _ := os.Getwd()
	defer func() { _ = os.Chdir(oldWd) }()
	if err := os.Chdir(tempDir); err != nil {
		t.Fatalf("failed to chdir: %v", err)
	}

	t.Cleanup(func() { settings.Init() })
	t.Setenv("DD_TEST_OPTIMIZATION_RUNNER_REPORT_ENABLED", "false")
	settings.Init()

	skippedSuite := "Order at spec/models/order_spec.rb"
	runnableSuite := "Payment at spec/models/payment_spec.rb"
	mockFramework := &MockFramework{
		FrameworkName: "rspec",
		TestFiles:     []string{"spec/models/order_spec.rb", "spec/models/payment_spec.rb"},
		SuiteSourceFiles: map[string]string{
			skippedSuite:  "spec/models/order_spec.rb",
			runnableSuite: "spec/models/payment_spec.rb",
		},
		OnDiscoverTests: func() {
			t.Fatal("full discovery should not run in suite skipping mode")
		},
	}
	mockPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags:         map[string]string{"language": "ruby"},
		Framework:    mockFramework,
		TestLevel:    settings.TestSkippingLevelSuite,
	}
	mockOptimizationClient := &MockTestOptimizationClient{
		Settings: testOptimizationSettings(true, true, false),
		Skippables: api.Skippables{
			Suites: api.SkippableSuites{
				{Module: "rspec", Suite: skippedSuite}: true,
			},
		},
		Durations: map[string]map[string]api.TestSuiteDurationInfo{
			"rspec": {
				skippedSuite:  {SourceFile: "spec/models/order_spec.rb", Duration: api.DurationPercentiles{P50: "1000000000"}},
				runnableSuite: {SourceFile: "spec/models/payment_spec.rb", Duration: api.DurationPercentiles{P50: "1000000000"}},
			},
		},
	}

	runner := NewWithDependencies(
		mockPlatform, mockPlatform.Framework,
		mockOptimizationClient,
		newDefaultMockCIProviderDetector(),
	)

	if err := runner.PreparePlanningData(context.Background()); err != nil {
		t.Fatalf("PreparePlanningData() should not return error, got: %v", err)
	}

	if len(mockFramework.DiscoverTestsFiles) != 0 {
		t.Fatalf("expected full discovery not to run, got calls: %+v", mockFramework.DiscoverTestsFiles)
	}
	if _, ok := runner.testFileWeights["spec/models/order_spec.rb"]; ok {
		t.Fatalf("expected skipped suite file to be omitted, got weights: %+v", runner.testFileWeights)
	}
	if _, ok := runner.testFileWeights["spec/models/payment_spec.rb"]; !ok {
		t.Fatalf("expected runnable suite file to remain, got weights: %+v", runner.testFileWeights)
	}
	if runner.planMetadata.TestSkippingLevel != settings.TestSkippingLevelSuite.String() {
		t.Fatalf("plan test skipping level = %q, want suite", runner.planMetadata.TestSkippingLevel)
	}
}

func TestTestPlanner_PreparePlanningData_RubySuiteModeForceFullDiscovery(t *testing.T) {
	t.Chdir(t.TempDir())
	setPlannerForceFullTestDiscovery(t, true)

	skippedSuite := "FullySkipped at spec/models/skipped_spec.rb"
	guardedSuite := "Guarded at spec/models/guarded_spec.rb"
	mixedSkippedSuite := "MixedSkipped at spec/models/mixed_spec.rb"
	mixedRunnableSuite := "MixedRunnable at spec/models/mixed_spec.rb"
	mockFramework := &MockFramework{
		FrameworkName: "rspec",
		TestFiles: []string{
			"spec/models/skipped_spec.rb",
			"spec/models/guarded_spec.rb",
			"spec/models/mixed_spec.rb",
			"spec/models/fast_only_spec.rb",
		},
		Tests: []testoptimization.Test{
			{Module: "rspec", Suite: skippedSuite, Name: "first", SuiteSourceFile: "spec/models/skipped_spec.rb"},
			{Module: "rspec", Suite: skippedSuite, Name: "second", SuiteSourceFile: "spec/models/skipped_spec.rb"},
			{Module: "rspec", Suite: guardedSuite, Name: "guarded", SuiteSourceFile: "spec/models/guarded_spec.rb"},
			{Module: "rspec", Suite: mixedSkippedSuite, Name: "skipped", SuiteSourceFile: "spec/models/mixed_spec.rb"},
			{Module: "rspec", Suite: mixedRunnableSuite, Name: "runnable", SuiteSourceFile: "spec/models/mixed_spec.rb"},
		},
		SuiteSourceFiles: map[string]string{
			skippedSuite:      "spec/models/skipped_spec.rb",
			guardedSuite:      "spec/models/guarded_spec.rb",
			mixedSkippedSuite: "spec/models/mixed_spec.rb",
		},
		UnskippableFiles: map[string]bool{
			"spec/models/guarded_spec.rb": true,
		},
	}
	mockPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags:         map[string]string{"language": "ruby"},
		Framework:    mockFramework,
		TestLevel:    settings.TestSkippingLevelSuite,
	}
	mockOptimizationClient := &MockTestOptimizationClient{
		Settings: testOptimizationSettings(true, true, false),
		Skippables: api.Skippables{
			Suites: api.SkippableSuites{
				{Module: "rspec", Suite: skippedSuite}:      true,
				{Module: "rspec", Suite: guardedSuite}:      true,
				{Module: "rspec", Suite: mixedSkippedSuite}: true,
			},
		},
	}

	runner := NewWithDependencies(
		mockPlatform, mockPlatform.Framework,
		mockOptimizationClient,
		newDefaultMockCIProviderDetector(),
	)
	telemetryClient := newPlannerTelemetryClient()
	runner.telemetryClient = telemetryClient

	if err := runner.PreparePlanningData(context.Background()); err != nil {
		t.Fatalf("PreparePlanningData() should not return error, got: %v", err)
	}

	if len(mockFramework.DiscoverTestsFiles) != 1 {
		t.Fatalf("expected full discovery to run once, got %d calls", len(mockFramework.DiscoverTestsFiles))
	}
	if _, ok := runner.testFileWeights["spec/models/skipped_spec.rb"]; ok {
		t.Fatalf("expected fully skipped discovered file to be omitted, got weights: %+v", runner.testFileWeights)
	}
	if _, ok := runner.testFileWeights["spec/models/guarded_spec.rb"]; !ok {
		t.Fatalf("expected unskippable marker file to remain runnable, got weights: %+v", runner.testFileWeights)
	}
	if _, ok := runner.testFileWeights["spec/models/mixed_spec.rb"]; !ok {
		t.Fatalf("expected mixed file with a runnable discovered suite to remain, got weights: %+v", runner.testFileWeights)
	}
	if _, ok := runner.testFileWeights["spec/models/fast_only_spec.rb"]; ok {
		t.Fatalf("expected fast-only file to be ignored after full discovery, got weights: %+v", runner.testFileWeights)
	}

	fullySkipped := runner.suiteAggregates[testSuiteKey{Module: "rspec", Suite: skippedSuite}]
	if fullySkipped.NumTests != 2 || fullySkipped.NumTestsSkipped != 2 {
		t.Fatalf("expected fully skipped suite aggregate, got %+v", fullySkipped)
	}
	guarded := runner.suiteAggregates[testSuiteKey{Module: "rspec", Suite: guardedSuite}]
	if guarded.NumTests != 1 || guarded.NumTestsSkipped != 0 {
		t.Fatalf("expected guarded suite to remain runnable, got %+v", guarded)
	}
	report := runner.newPlanReportData(splitScore{})
	if report.Planning.Discovery.Mode != discoveryModeFull ||
		report.Planning.Discovery.Suites != 4 ||
		report.Planning.Discovery.Tests != 5 {
		t.Errorf("expected full discovery suite/test report, got %+v", report.Planning.Discovery)
	}
	if report.Planning.Skipping.TIASuites != 3 ||
		report.Planning.Skipping.UnskippableMarkerSuitesForced != 1 ||
		report.Planning.Skipping.FullySkippedFiles != 1 {
		t.Errorf("expected full discovery skipping application report, got %+v", report.Planning.Skipping)
	}
	if got := telemetryClient.value("itr_skipped", "event_type:suite"); got != 1 {
		// Only the fully skipped suite's file is omitted; the guarded suite and
		// the mixed file remain runnable, so the plan skipped one suite.
		t.Errorf("itr_skipped suite count = %v, want 1", got)
	}
	if got := telemetryClient.value("itr_unskippable", "event_type:suite"); got != 0 {
		t.Errorf("itr_unskippable suite count = %v, want 0", got)
	}
	if got := telemetryClient.value("itr_forced_run", "event_type:suite"); got != 0 {
		t.Errorf("itr_forced_run suite count = %v, want 0", got)
	}
	discoveryTags := []string{"discovery_mode:full", "success:true", "platform:ruby", "framework:rspec"}
	if !telemetryClient.has("ddtest.test_discovery.duration_ms", discoveryTags...) {
		t.Fatal("expected full discovery duration telemetry")
	}
	if got := telemetryClient.value("ddtest.test_discovery.tests", discoveryTags...); got != 5 {
		t.Fatalf("full discovery tests = %v, want 5", got)
	}
}

func TestTestPlanner_PreparePlanningData_ForceFullDiscoveryKeepsRunningWithNoTIASkippables(t *testing.T) {
	t.Chdir(t.TempDir())
	setPlannerForceFullTestDiscovery(t, true)

	mockFramework := &MockFramework{
		FrameworkName:    "rspec",
		TestPatternValue: "spec/**/*_spec.rb",
		TestFiles:        []string{"spec/fast_only_spec.rb"},
		Tests: []testoptimization.Test{
			{Module: "rspec", Suite: "Discovered", Name: "test", SuiteSourceFile: "spec/discovered_spec.rb"},
		},
	}
	mockPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags:         map[string]string{"language": "ruby"},
		Framework:    mockFramework,
		TestLevel:    settings.TestSkippingLevelSuite,
	}

	runner := NewWithDependencies(
		mockPlatform, mockPlatform.Framework,
		&MockTestOptimizationClient{
			Settings:   testOptimizationSettings(true, true, false),
			Skippables: api.NewSkippables(),
		},
		newDefaultMockCIProviderDetector(),
	)

	if err := runner.PreparePlanningData(context.Background()); err != nil {
		t.Fatalf("PreparePlanningData() should not return error, got: %v", err)
	}
	if len(mockFramework.DiscoverTestsFiles) != 1 {
		t.Fatalf("expected full discovery to run once, got %d calls", len(mockFramework.DiscoverTestsFiles))
	}
	if _, ok := runner.testFileWeights["spec/discovered_spec.rb"]; !ok {
		t.Fatalf("expected forced full discovery result to be runnable, got weights: %+v", runner.testFileWeights)
	}
}

func TestTestPlanner_PreparePlanningData_ForceFullDiscoveryRunsWhenTIASkippingDisabled(t *testing.T) {
	tests := []struct {
		name          string
		tiaEnabled    bool
		testsSkipping bool
	}{
		{name: "itr disabled", tiaEnabled: false, testsSkipping: true},
		{name: "test skipping disabled", tiaEnabled: true, testsSkipping: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			setPlannerForceFullTestDiscovery(t, true)
			logs := captureLogs(t)

			tiaSkippableTest := testoptimization.Test{
				Module: "rspec", Suite: "Suite1", Name: "tia_skipped", SuiteSourceFile: "spec/file1_spec.rb",
			}
			disabledTest := testoptimization.Test{
				Module: "rspec", Suite: "Suite2", Name: "disabled", SuiteSourceFile: "spec/file2_spec.rb",
			}
			runnableTest := testoptimization.Test{
				Module: "rspec", Suite: "Suite2", Name: "runnable", SuiteSourceFile: "spec/file2_spec.rb",
			}

			settingsChecked := make(chan struct{})
			mockFramework := &settingsCheckedDiscoveryFramework{
				MockFramework: MockFramework{
					FrameworkName: "rspec",
					TestFiles:     []string{"spec/file1_spec.rb", "spec/file2_spec.rb"},
					Tests: []testoptimization.Test{
						tiaSkippableTest,
						disabledTest,
						runnableTest,
					},
				},
				settingsChecked: settingsChecked,
			}
			mockPlatform := &MockPlatform{
				PlatformName: "ruby",
				Tags:         map[string]string{"platform": "ruby"},
				Framework:    mockFramework,
			}
			mockOptimizationClient := &settingsCheckingOptimizationClient{
				MockTestOptimizationClient: MockTestOptimizationClient{
					Settings: testOptimizationSettings(tt.tiaEnabled, tt.testsSkipping, true),
					Skippables: testSkippables(map[string]bool{
						tiaSkippableTest.DatadogTestId(): true,
					}),
					TestManagementTests: &api.TestManagementTestsResponseDataModules{
						Modules: map[string]api.TestManagementTestsResponseDataSuites{
							"rspec": {
								Suites: map[string]api.TestManagementTestsResponseDataTests{
									"Suite2": {
										Tests: map[string]api.TestManagementTestsResponseDataTestProperties{
											"disabled": {Properties: api.TestManagementTestsResponseDataTestPropertiesAttributes{Disabled: true}},
										},
									},
								},
							},
						},
					},
				},
				settingsChecked: settingsChecked,
			}

			runner := NewWithDependencies(
				mockPlatform, mockPlatform.Framework,
				mockOptimizationClient,
				newDefaultMockCIProviderDetector(),
			)

			if err := runner.PreparePlanningData(context.Background()); err != nil {
				t.Fatalf("PreparePlanningData() should not return error, got: %v", err)
			}

			if len(mockFramework.DiscoverTestsFiles) != 1 {
				t.Fatalf("expected forced full discovery to run once, got %d calls", len(mockFramework.DiscoverTestsFiles))
			}
			if runner.tiaSkippingEnabled {
				t.Fatal("expected TIA skipping to remain disabled")
			}
			// TIA skippables must not be applied while test skipping is disabled.
			if _, ok := runner.testFileWeights["spec/file1_spec.rb"]; !ok {
				t.Fatalf("expected TIA-skippable file to remain runnable, got weights: %+v", runner.testFileWeights)
			}
			if aggregate := runner.suiteAggregates[testSuiteKey{Module: "rspec", Suite: "Suite1"}]; aggregate.NumTestsSkipped != 0 {
				t.Fatalf("expected no TIA skips to be applied, got %+v", aggregate)
			}
			// Test management disabled tests keep their usual behavior.
			if aggregate := runner.suiteAggregates[testSuiteKey{Module: "rspec", Suite: "Suite2"}]; aggregate.NumTests != 2 || aggregate.NumTestsSkipped != 1 {
				t.Fatalf("expected disabled test to be skipped within an otherwise runnable suite, got %+v", aggregate)
			}
			if _, ok := runner.testFileWeights["spec/file2_spec.rb"]; !ok {
				t.Fatalf("expected mixed file to remain runnable, got weights: %+v", runner.testFileWeights)
			}
			report := runner.newPlanReportData(splitScore{})
			if report.Planning.Skipping.DisabledTests != 1 {
				t.Fatalf("expected one disabled test in report, got %+v", report.Planning.Skipping)
			}
			if !strings.Contains(logs.String(), "TIA or test skipping disabled; keeping forced full test discovery running") {
				t.Fatalf("expected log about keeping forced discovery running, got: %s", logs.String())
			}
		})
	}
}

func TestTestPlanner_PreparePlanningData_CancelsFullDiscoveryWhenTIASkippingDisabled(t *testing.T) {
	t.Chdir(t.TempDir())
	logs := captureLogs(t)

	settingsChecked := make(chan struct{})
	mockFramework := &settingsCheckedDiscoveryFramework{
		MockFramework: MockFramework{
			FrameworkName: "rspec",
			TestFiles:     []string{"spec/file1_spec.rb", "spec/file2_spec.rb"},
		},
		settingsChecked: settingsChecked,
	}
	mockPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags:         map[string]string{"platform": "ruby"},
		Framework:    mockFramework,
	}
	mockOptimizationClient := &settingsCheckingOptimizationClient{
		MockTestOptimizationClient: MockTestOptimizationClient{
			Settings: testOptimizationSettings(false, true, true),
		},
		settingsChecked: settingsChecked,
	}

	runner := NewWithDependencies(
		mockPlatform, mockPlatform.Framework,
		mockOptimizationClient,
		newDefaultMockCIProviderDetector(),
	)

	if err := runner.PreparePlanningData(context.Background()); err != nil {
		t.Fatalf("PreparePlanningData() should not return error, got: %v", err)
	}

	if len(runner.suiteAggregates) != 0 {
		t.Fatalf("expected cancelled full discovery to leave no suite aggregates, got %+v", runner.suiteAggregates)
	}
	for _, file := range []string{"spec/file1_spec.rb", "spec/file2_spec.rb"} {
		if _, ok := runner.testFileWeights[file]; !ok {
			t.Fatalf("expected fast discovery fallback to keep %s runnable, got %+v", file, runner.testFileWeights)
		}
	}
	if !strings.Contains(logs.String(), "TIA or test skipping disabled, cancelling full test discovery") {
		t.Fatalf("expected cancellation log when full discovery is not forced, got: %s", logs.String())
	}
}

func TestTestPlanner_PreparePlanningData_ForceFullDiscoveryWithSkippingDisabledWritesReusableCache(t *testing.T) {
	t.Chdir(t.TempDir())
	mockDiscoveryCacheGit(t, mockDiscoveryCacheGitRunner{head: "head-sha"})
	setPlannerForceFullTestDiscovery(t, true)

	pattern := "spec/**/*_spec.rb"
	cachedTest := testoptimization.Test{
		Module: "rspec", Suite: "Cart", Name: "adds item", SuiteSourceFile: "spec/cart_spec.rb",
	}

	// Main branch run: test skipping is disabled, but full discovery is forced so
	// the discovery cache is written for PRs.
	settingsChecked := make(chan struct{})
	mainFramework := &settingsCheckedDiscoveryFramework{
		MockFramework: MockFramework{
			FrameworkName:    "rspec",
			TestPatternValue: pattern,
			Tests:            []testoptimization.Test{cachedTest},
		},
		settingsChecked: settingsChecked,
	}
	mainPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags:         map[string]string{"platform": "ruby"},
		Framework:    mainFramework,
	}
	mainRunner := NewWithDependencies(
		mainPlatform, mainPlatform.Framework,
		&settingsCheckingOptimizationClient{
			MockTestOptimizationClient: MockTestOptimizationClient{
				Settings:   testOptimizationSettings(false, true, false),
				Skippables: testSkippables(map[string]bool{cachedTest.DatadogTestId(): true}),
			},
			settingsChecked: settingsChecked,
		},
		newDefaultMockCIProviderDetector(),
	)

	if err := mainRunner.PreparePlanningData(context.Background()); err != nil {
		t.Fatalf("PreparePlanningData() should not return error, got: %v", err)
	}
	if len(mainFramework.DiscoverTestsFiles) != 1 {
		t.Fatalf("expected forced full discovery to run once, got %d calls", len(mainFramework.DiscoverTestsFiles))
	}
	metadata, err := readDiscoveryCacheMetadata(discovery.TestsFilePath)
	if err != nil {
		t.Fatalf("expected forced full discovery to write reusable cache metadata, got: %v", err)
	}
	if metadata.SourceCommit != "head-sha" || metadata.TestsLocation != pattern {
		t.Fatalf("unexpected cache metadata: %+v", metadata)
	}

	// PR run: test skipping is enabled and full discovery is not forced; the
	// cache written on main must be reused instead of collecting tests again.
	setPlannerForceFullTestDiscovery(t, false)
	prFramework := &MockFramework{
		FrameworkName:    "rspec",
		TestPatternValue: pattern,
		Tests:            []testoptimization.Test{{Module: "rspec", Suite: "Live", Name: "test", SuiteSourceFile: "spec/live_spec.rb"}},
		OnDiscoverTests: func() {
			t.Fatal("PR run should reuse the discovery cache instead of running full discovery")
		},
	}
	prPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags:         map[string]string{"platform": "ruby"},
		Framework:    prFramework,
	}
	prRunner := NewWithDependencies(
		prPlatform, prPlatform.Framework,
		&MockTestOptimizationClient{
			Settings:   testOptimizationSettings(true, true, false),
			Skippables: testSkippables(map[string]bool{cachedTest.DatadogTestId(): true}),
		},
		newDefaultMockCIProviderDetector(),
	)

	if err := prRunner.PreparePlanningData(context.Background()); err != nil {
		t.Fatalf("PreparePlanningData() should not return error, got: %v", err)
	}
	if len(prFramework.DiscoverTestsFiles) != 0 {
		t.Fatalf("expected PR run to reuse cached discovery, got calls: %+v", prFramework.DiscoverTestsFiles)
	}
	report := prRunner.newPlanReportData(splitScore{})
	if !report.Planning.Discovery.Cache.Used {
		t.Fatalf("expected PR run to report cache usage, got %+v", report.Planning.Discovery.Cache)
	}
	aggregate := prRunner.suiteAggregates[testSuiteKey{Module: "rspec", Suite: "Cart"}]
	if aggregate.NumTests != 1 || aggregate.NumTestsSkipped != 1 {
		t.Fatalf("cached aggregate = %+v, want one skipped test", aggregate)
	}
}

func TestTestPlanner_Plan_ForceFullDiscoveryFiltersPlanArtifactsToTestsLocation(t *testing.T) {
	t.Chdir(t.TempDir())
	setPlannerForceFullTestDiscovery(t, true)
	testsLocation := "spec/engines/billing/**/*_spec.rb"
	setPlannerTestsLocation(t, testsLocation)
	t.Setenv("DD_TEST_OPTIMIZATION_RUNNER_MIN_PARALLELISM", "2")
	t.Setenv("DD_TEST_OPTIMIZATION_RUNNER_MAX_PARALLELISM", "2")
	t.Setenv("DD_TEST_OPTIMIZATION_RUNNER_REPORT_ENABLED", "false")
	settings.Init()

	insideRunnableFile := "spec/engines/billing/payment_spec.rb"
	insideSkippedFile := "spec/engines/billing/skipped_spec.rb"
	outsideRunnableFile := "gems/lint_rules/spec/rule_spec.rb"
	for _, file := range []string{insideRunnableFile, insideSkippedFile, outsideRunnableFile} {
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatalf("failed to create directory for %s: %v", file, err)
		}
		if err := os.WriteFile(file, []byte("# spec\n"), 0o644); err != nil {
			t.Fatalf("failed to write %s: %v", file, err)
		}
	}

	skippedSuite := "Billing::Skipped"
	mockFramework := &MockFramework{
		FrameworkName:    "rspec",
		TestPatternValue: testsLocation,
		TestFiles:        []string{insideRunnableFile, insideSkippedFile, outsideRunnableFile},
		SuiteSourceFiles: map[string]string{skippedSuite: insideSkippedFile},
		Tests: []testoptimization.Test{
			{Module: "rspec", Suite: "Billing::Payment", Name: "runs", SuiteSourceFile: insideRunnableFile},
			{Module: "rspec", Suite: skippedSuite, Name: "skips", SuiteSourceFile: insideSkippedFile},
			{Module: "rspec", Suite: "LintRules::Rule", Name: "runs", SuiteSourceFile: outsideRunnableFile},
		},
	}
	mockPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags:         map[string]string{"language": "ruby"},
		Framework:    mockFramework,
		TestLevel:    settings.TestSkippingLevelSuite,
	}
	mockOptimizationClient := &MockTestOptimizationClient{
		Settings: testOptimizationSettings(true, true, false),
		Skippables: api.Skippables{
			Suites: api.SkippableSuites{
				{Module: "rspec", Suite: skippedSuite}: true,
			},
		},
	}

	runner := NewWithDependencies(
		mockPlatform, mockPlatform.Framework,
		mockOptimizationClient,
		newDefaultMockCIProviderDetector(),
	)

	if err := runner.Plan(context.Background()); err != nil {
		t.Fatalf("Plan() should not return error, got: %v", err)
	}

	if len(mockFramework.DiscoverTestsFiles) != 1 {
		t.Fatalf("expected full discovery to run once, got %d calls", len(mockFramework.DiscoverTestsFiles))
	}
	if mockFramework.DiscoverTestsFiles[0].Pattern != testsLocation {
		t.Fatalf("expected full discovery pattern %q, got %q", testsLocation, mockFramework.DiscoverTestsFiles[0].Pattern)
	}
	if _, ok := runner.testFileWeights[insideRunnableFile]; !ok {
		t.Fatalf("expected in-location runnable file in weights, got %+v", runner.testFileWeights)
	}
	if _, ok := runner.testFileWeights[insideSkippedFile]; ok {
		t.Fatalf("expected fully skipped in-location file to be omitted, got %+v", runner.testFileWeights)
	}
	if _, ok := runner.testFileWeights[outsideRunnableFile]; ok {
		t.Fatalf("expected out-of-location runnable file to be omitted, got %+v", runner.testFileWeights)
	}

	expectedTestFiles := insideRunnableFile + "\n"
	assertFileContent(t, constants.TestFilesOutputPath, expectedTestFiles)

	entries, err := os.ReadDir(constants.TestsSplitDir)
	if err != nil {
		t.Fatalf("failed to read tests split dir: %v", err)
	}
	foundInsideRunnableFile := false
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		content, err := os.ReadFile(filepath.Join(constants.TestsSplitDir, entry.Name()))
		if err != nil {
			t.Fatalf("failed to read split file %s: %v", entry.Name(), err)
		}
		text := string(content)
		if strings.Contains(text, insideRunnableFile) {
			foundInsideRunnableFile = true
		}
		if strings.Contains(text, insideSkippedFile) || strings.Contains(text, outsideRunnableFile) {
			t.Fatalf("expected split file %s to only contain files under TESTS_LOCATION after suite skips, got %q", entry.Name(), text)
		}
	}
	if !foundInsideRunnableFile {
		t.Fatalf("expected tests split artifacts to contain %s", insideRunnableFile)
	}
}

func TestTestPlanner_PreparePlanningData_ForceFullDiscoveryUnsupportedFrameworkUsesSuiteFallback(t *testing.T) {
	t.Chdir(t.TempDir())
	setPlannerForceFullTestDiscovery(t, true)
	logs := captureLogs(t)

	mockFramework := &MockFramework{
		FrameworkName:            "jest",
		TestFiles:                []string{"src/a.test.js", "src/b.test.js"},
		FullDiscoveryUnsupported: true,
	}
	mockPlatform := &MockPlatform{
		PlatformName: "javascript",
		Tags:         map[string]string{"language": "javascript"},
		Framework:    mockFramework,
		TestLevel:    settings.TestSkippingLevelSuite,
	}
	mockOptimizationClient := &MockTestOptimizationClient{
		Settings: testOptimizationSettings(true, true, false),
		Skippables: api.Skippables{
			Suites: api.SkippableSuites{
				{Module: "jest", Suite: "src/a.test.js"}: true,
			},
		},
	}

	runner := NewWithDependencies(
		mockPlatform, mockPlatform.Framework,
		mockOptimizationClient,
		newDefaultMockCIProviderDetector(),
	)

	if err := runner.PreparePlanningData(context.Background()); err != nil {
		t.Fatalf("PreparePlanningData() should not return error, got: %v", err)
	}

	if len(mockFramework.DiscoverTestsFiles) != 0 {
		t.Fatalf("expected unsupported framework not to run full discovery, got calls: %+v", mockFramework.DiscoverTestsFiles)
	}
	if _, ok := runner.testFileWeights["src/a.test.js"]; ok {
		t.Fatalf("expected suite fallback to omit skippable file, got weights: %+v", runner.testFileWeights)
	}
	if _, ok := runner.testFileWeights["src/b.test.js"]; !ok {
		t.Fatalf("expected suite fallback to keep runnable file, got weights: %+v", runner.testFileWeights)
	}
	if !strings.Contains(logs.String(), "level=WARN") ||
		!strings.Contains(logs.String(), "Full test discovery was forced but is not supported by framework") {
		t.Fatalf("expected warning when forced full discovery is unsupported, got logs: %s", logs.String())
	}
}

func TestTestPlanner_PreparePlanningData_TestLevelFullDiscoveryKeepsUnskippableMarkerFile(t *testing.T) {
	t.Chdir(t.TempDir())

	guardedTest := testoptimization.Test{
		Module:          "rspec",
		Suite:           "Guarded at spec/models/guarded_spec.rb",
		Name:            "guarded",
		SuiteSourceFile: "spec/models/guarded_spec.rb",
	}
	unguardedTest := testoptimization.Test{
		Module:          "rspec",
		Suite:           "Unguarded at spec/models/unguarded_spec.rb",
		Name:            "unguarded",
		SuiteSourceFile: "spec/models/unguarded_spec.rb",
	}
	mixedSkippedTest := testoptimization.Test{
		Module: "rspec", Suite: "Mixed", Name: "skipped", SuiteSourceFile: "spec/models/mixed_spec.rb",
	}
	mixedRunnableTest := mixedSkippedTest
	mixedRunnableTest.Name = "runnable"

	mockFramework := &MockFramework{
		FrameworkName: "rspec",
		TestFiles:     []string{"spec/models/guarded_spec.rb", "spec/models/unguarded_spec.rb", "spec/models/mixed_spec.rb"},
		Tests:         []testoptimization.Test{guardedTest, unguardedTest, mixedSkippedTest, mixedRunnableTest},
		UnskippableFiles: map[string]bool{
			"spec/models/guarded_spec.rb": true,
		},
	}
	mockPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags:         map[string]string{"language": "ruby"},
		Framework:    mockFramework,
	}
	mockOptimizationClient := &MockTestOptimizationClient{
		Settings: testOptimizationSettings(true, true, false),
		Skippables: testSkippables(map[string]bool{
			guardedTest.DatadogTestId():      true,
			unguardedTest.DatadogTestId():    true,
			mixedSkippedTest.DatadogTestId(): true,
		}),
	}

	runner := NewWithDependencies(
		mockPlatform, mockPlatform.Framework,
		mockOptimizationClient,
		newDefaultMockCIProviderDetector(),
	)
	telemetryClient := newPlannerTelemetryClient()
	runner.telemetryClient = telemetryClient

	if err := runner.PreparePlanningData(context.Background()); err != nil {
		t.Fatalf("PreparePlanningData() should not return error, got: %v", err)
	}

	if _, ok := runner.testFileWeights["spec/models/guarded_spec.rb"]; !ok {
		t.Fatalf("expected unskippable marker file to remain runnable, got weights: %+v", runner.testFileWeights)
	}
	if _, ok := runner.testFileWeights["spec/models/unguarded_spec.rb"]; ok {
		t.Fatalf("expected unguarded TIA-skippable file to be omitted, got weights: %+v", runner.testFileWeights)
	}

	if _, ok := runner.testFileWeights["spec/models/mixed_spec.rb"]; !ok {
		t.Fatal("partially skippable file must remain runnable")
	}

	guardedAggregate := runner.suiteAggregates[testSuiteKey{Module: "rspec", Suite: guardedTest.Suite}]
	if guardedAggregate.NumTests != 1 || guardedAggregate.NumTestsSkipped != 0 {
		t.Fatalf("expected guarded test to remain runnable, got %+v", guardedAggregate)
	}
	unguardedAggregate := runner.suiteAggregates[testSuiteKey{Module: "rspec", Suite: unguardedTest.Suite}]
	if unguardedAggregate.NumTests != 1 || unguardedAggregate.NumTestsSkipped != 1 {
		t.Fatalf("expected unguarded test to remain skipped, got %+v", unguardedAggregate)
	}
	if got := telemetryClient.value("itr_skipped", "event_type:test"); got != 1 {
		// The plan omits only the unguarded (fully skippable) file's test. The
		// guarded and partially skippable files are retained and must not
		// contribute to the plan's skipped-test count.
		t.Errorf("itr_skipped test count = %v, want 1", got)
	}
	if got := telemetryClient.value("itr_unskippable", "event_type:test"); got != 0 {
		t.Errorf("itr_unskippable test count = %v, want 0", got)
	}
	if got := telemetryClient.value("itr_forced_run", "event_type:test"); got != 0 {
		t.Errorf("itr_forced_run test count = %v, want 0", got)
	}
}

func TestTestPlanner_PreparePlanningData_FullDiscoveryUsesReportedUnskippableFiles(t *testing.T) {
	hooked := testoptimization.Test{Module: "tests", Suite: "test_hooked.py", Name: "test_hooked", SuiteSourceFile: "tests/test_hooked.py"}
	named := testoptimization.Test{Module: "tests", Suite: "test_named.py", Name: "test_named", SuiteSourceFile: "tests/test_named.py"}
	for name, scenario := range map[string]struct {
		reported []string
		runnable string
	}{
		// The SDK marked the test a collection hook flagged; the file that only names the reason can skip.
		"the SDK reports unskippable tests": {reported: []string{"tests/test_hooked.py"}, runnable: "tests/test_hooked.py"},
		// An SDK that doesn't say for every test, as the Ruby libraries don't yet, leaves it to the source checks.
		"the SDK doesn't report them": {runnable: "tests/test_named.py"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			mockFramework := &MockFramework{
				FrameworkName: "pytest",
				TestFiles:     []string{"tests/test_hooked.py", "tests/test_named.py"},
				Tests:         []testoptimization.Test{hooked, named},
				// The source checks find the reason only in the file that names it.
				UnskippableFiles:         map[string]bool{"tests/test_named.py": true},
				ReportedUnskippableFiles: scenario.reported,
			}
			mockPlatform := &MockPlatform{PlatformName: "python", Tags: map[string]string{"language": "python"}, Framework: mockFramework}
			client := &MockTestOptimizationClient{
				Settings:   testOptimizationSettings(true, true, false),
				Skippables: testSkippables(map[string]bool{hooked.DatadogTestId(): true, named.DatadogTestId(): true}),
			}
			planner := NewWithDependencies(mockPlatform, mockFramework, client, newDefaultMockCIProviderDetector())

			if err := planner.PreparePlanningData(context.Background()); err != nil {
				t.Fatalf("PreparePlanningData() should not return error, got: %v", err)
			}

			if got := slices.Sorted(maps.Keys(planner.testFileWeights)); !slices.Equal(got, []string{scenario.runnable}) {
				t.Fatalf("runnable files = %v, want [%s]", got, scenario.runnable)
			}
		})
	}
}

func TestTestPlanner_PreparePlanningData_ReportedUnskippableFilesFromASubdirectory(t *testing.T) {
	repoRoot := t.TempDir()
	initGitRepo(t, repoRoot)
	// The working directory has a directory of its own name, so stripping its prefix twice changes the path.
	backendDir := filepath.Join(repoRoot, "backend")
	if err := os.MkdirAll(filepath.Join(backendDir, "backend", "tests"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(backendDir)
	ciUtils.ResetCwdSubdirPrefixForTesting()
	t.Cleanup(ciUtils.ResetCwdSubdirPrefixForTesting)

	marked := testoptimization.Test{Module: "backend.tests", Suite: "test_marked.py", Name: "test_marked", SuiteSourceFile: "backend/backend/tests/test_marked.py"}
	plain := testoptimization.Test{Module: "backend.tests", Suite: "test_plain.py", Name: "test_plain", SuiteSourceFile: "backend/backend/tests/test_plain.py"}
	mockFramework := &MockFramework{
		FrameworkName:            "pytest",
		TestFiles:                []string{"backend/tests/test_marked.py", "backend/tests/test_plain.py"},
		Tests:                    []testoptimization.Test{marked, plain},
		UnskippableFiles:         map[string]bool{},
		ReportedUnskippableFiles: []string{"backend/backend/tests/test_marked.py"},
	}
	mockPlatform := &MockPlatform{PlatformName: "python", Tags: map[string]string{"language": "python"}, Framework: mockFramework}
	client := &MockTestOptimizationClient{
		Settings:   testOptimizationSettings(true, true, false),
		Skippables: testSkippables(map[string]bool{marked.DatadogTestId(): true, plain.DatadogTestId(): true}),
	}
	planner := NewWithDependencies(mockPlatform, mockFramework, client, newDefaultMockCIProviderDetector())

	if err := planner.PreparePlanningData(context.Background()); err != nil {
		t.Fatalf("PreparePlanningData() should not return error, got: %v", err)
	}

	if got := slices.Sorted(maps.Keys(planner.testFileWeights)); !slices.Equal(got, []string{"backend/tests/test_marked.py"}) {
		t.Fatalf("runnable files = %v, want [backend/tests/test_marked.py]", got)
	}
}

func TestTestPlanner_RecordFullDiscoveryResults_SuiteSkippablesSkipDiscoveredTests(t *testing.T) {
	runner := newTestPlannerWithDefaults()
	tests := []testoptimization.Test{
		{Module: "rspec", Suite: "Order", Name: "first", SuiteSourceFile: "spec/models/order_spec.rb"},
		{Module: "rspec", Suite: "Order", Name: "second", SuiteSourceFile: "spec/models/order_spec.rb"},
	}
	skippables := api.Skippables{
		Suites: api.SkippableSuites{
			{Module: "rspec", Suite: "Order"}: true,
		},
	}

	mockFramework := &MockFramework{
		FrameworkName: "rspec",
		SuiteSourceFiles: map[string]string{
			"Order": "spec/models/order_spec.rb",
		},
	}
	if err := runner.recordFullDiscoveryResults(tests, discovery.TestFileSet{Pattern: "**/*"}, newSkippableMatcher(skippables, nil), mockFramework); err != nil {
		t.Fatalf("recordFullDiscoveryResults() should not fail, got: %v", err)
	}

	aggregate := runner.suiteAggregates[testSuiteKey{Module: "rspec", Suite: "Order"}]
	if aggregate.NumTests != 2 || aggregate.NumTestsSkipped != 2 {
		t.Fatalf("expected whole suite to be skipped, got %+v", aggregate)
	}
}

func TestTestPlanner_RecordFullDiscoveryResults_SuiteSkippableWithoutMappingStaysRunnable(t *testing.T) {
	runner := newTestPlannerWithDefaults()
	tests := []testoptimization.Test{
		{Module: "rspec", Suite: "Order", Name: "first", SuiteSourceFile: "spec/models/order_spec.rb"},
		{Module: "rspec", Suite: "Order", Name: "second", SuiteSourceFile: "spec/models/order_spec.rb"},
	}
	skippables := api.Skippables{
		Suites: api.SkippableSuites{
			{Module: "rspec", Suite: "Order"}: true,
		},
	}
	// No suite durations and no framework mapping: the backend metadata does
	// not map the suite to a source file, so the suite must stay runnable in
	// full discovery exactly as it does in fast suite-mode planning.
	unmappedFramework := &MockFramework{FrameworkName: "rspec", SuiteSourceFiles: map[string]string{}}
	if err := runner.recordFullDiscoveryResults(tests, discovery.TestFileSet{Pattern: "**/*"}, newSkippableMatcher(skippables, nil), unmappedFramework); err != nil {
		t.Fatalf("recordFullDiscoveryResults() should not fail, got: %v", err)
	}

	aggregate := runner.suiteAggregates[testSuiteKey{Module: "rspec", Suite: "Order"}]
	if aggregate.NumTests != 2 || aggregate.NumTestsSkipped != 0 {
		t.Fatalf("expected unmapped skippable suite to stay runnable, got %+v", aggregate)
	}
}

func TestTestPlanner_RecordSuiteLevelSkippables_SafetyGuardsKeepFilesRunnable(t *testing.T) {
	tests := []struct {
		name                                      string
		testFiles                                 map[string]struct{}
		durations                                 map[string]map[string]api.TestSuiteDurationInfo
		framework                                 *MockFramework
		expectedFile                              string
		expectedForceRunnableSuiteAggregatesCount int
	}{
		{
			name:      "unskippable marker",
			testFiles: map[string]struct{}{"spec/models/order_spec.rb": {}},
			durations: map[string]map[string]api.TestSuiteDurationInfo{
				"rspec": {
					"Order at spec/models/order_spec.rb": {SourceFile: "spec/models/order_spec.rb", Duration: api.DurationPercentiles{P50: "1000000000"}},
				},
			},
			framework: &MockFramework{
				UnskippableFiles: map[string]bool{"spec/models/order_spec.rb": true},
			},
			expectedFile: "spec/models/order_spec.rb",
			expectedForceRunnableSuiteAggregatesCount: 1,
		},
		{
			name:      "unresolved suite source",
			testFiles: map[string]struct{}{"spec/models/order_spec.rb": {}},
			framework: &MockFramework{
				SuiteSourceFiles: map[string]string{},
			},
			expectedFile: "spec/models/order_spec.rb",
			expectedForceRunnableSuiteAggregatesCount: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs := captureLogs(t)
			runner := newTestPlannerWithDefaults()
			runner.testFiles = tt.testFiles
			runner.testSuiteDurations = tt.durations
			runner.addDurationDataForFastDiscoveryFallback()
			skippables := api.Skippables{
				Suites: api.SkippableSuites{
					{Module: "rspec", Suite: "Order at spec/models/order_spec.rb"}:   true,
					{Module: "rspec", Suite: "Skipped at spec/models/order_spec.rb"}: true,
				},
			}

			runner.recordSuiteLevelSkippables(newSkippableMatcher(skippables, nil), tt.framework)
			runner.keepUnskippableMarkerSuitesRunnable(tt.framework)
			runner.suitesBySourceFile = indexSuitesBySourceFile(runner.suiteAggregates)
			weights := runner.calculateFileWeights()

			if _, ok := weights[tt.expectedFile]; !ok {
				t.Fatalf("expected %s to remain runnable, got weights %+v and aggregates %+v", tt.expectedFile, weights, runner.suiteAggregates)
			}
			if !strings.Contains(logs.String(), "Checked unskippable marker suites") {
				t.Fatalf("expected unskippable marker suite guard log, got logs: %s", logs.String())
			}
			expectedCountLog := fmt.Sprintf("forceRunnableSuiteAggregatesCount=%d", tt.expectedForceRunnableSuiteAggregatesCount)
			if !strings.Contains(logs.String(), expectedCountLog) {
				t.Fatalf("expected unskippable marker suite guard log to include %s, got logs: %s", expectedCountLog, logs.String())
			}
		})
	}
}

func TestTestPlanner_RecordSuiteLevelSkippables_IgnoresExcludedOrUndiscoveredFile(t *testing.T) {
	runner := newTestPlannerWithDefaults()
	runner.testFiles = map[string]struct{}{"spec/models/payment_spec.rb": {}}
	skippables := api.Skippables{
		Suites: api.SkippableSuites{
			{Module: "rspec", Suite: "Order at spec/models/order_spec.rb"}: true,
		},
	}
	framework := &MockFramework{
		SuiteSourceFiles: map[string]string{
			"Order at spec/models/order_spec.rb": "spec/models/order_spec.rb",
		},
	}

	runner.recordSuiteLevelSkippables(newSkippableMatcher(skippables, nil), framework)

	if len(runner.suiteAggregates) != 0 {
		t.Fatalf("expected suite for undiscovered file to be ignored, got %+v", runner.suiteAggregates)
	}
}

func TestTestPlanner_Plan_DoesNotPrintReportWhenDisabled(t *testing.T) {
	tempDir := t.TempDir()
	oldWd, _ := os.Getwd()
	defer func() { _ = os.Chdir(oldWd) }()
	_ = os.Chdir(tempDir)

	_ = os.Setenv("DD_TEST_OPTIMIZATION_RUNNER_MIN_PARALLELISM", "1")
	_ = os.Setenv("DD_TEST_OPTIMIZATION_RUNNER_MAX_PARALLELISM", "1")
	_ = os.Setenv("DD_TEST_OPTIMIZATION_RUNNER_REPORT_ENABLED", "false")
	defer func() {
		_ = os.Unsetenv("DD_TEST_OPTIMIZATION_RUNNER_MIN_PARALLELISM")
		_ = os.Unsetenv("DD_TEST_OPTIMIZATION_RUNNER_MAX_PARALLELISM")
		_ = os.Unsetenv("DD_TEST_OPTIMIZATION_RUNNER_REPORT_ENABLED")
		settings.Init()
	}()
	settings.Init()

	mockFramework := &MockFramework{
		FrameworkName: "rspec",
		Tests: []testoptimization.Test{
			{Suite: "TestSuite1", Name: "test1", Parameters: "", SuiteSourceFile: "test/file1_test.rb"},
		},
	}
	mockPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags:         map[string]string{"platform": "ruby"},
		Framework:    mockFramework,
	}

	runner := NewWithDependencies(
		mockPlatform, mockPlatform.Framework,
		&MockTestOptimizationClient{Skippables: testSkippables(map[string]bool{})},
		newDefaultMockCIProviderDetector(),
	)
	var output strings.Builder
	runner.reportWriter = &output

	if err := runner.Plan(context.Background()); err != nil {
		t.Fatalf("Plan() should not return error, got: %v", err)
	}
	if output.Len() != 0 {
		t.Errorf("Expected no report output when report is disabled, got: %s", output.String())
	}
}

func TestTestPlanner_Plan_ChoosesParallelismFromFanoutAdjustedSplit(t *testing.T) {
	tempDir := t.TempDir()
	oldWd, _ := os.Getwd()
	defer func() { _ = os.Chdir(oldWd) }()
	_ = os.Chdir(tempDir)

	_ = os.Setenv("DD_TEST_OPTIMIZATION_RUNNER_MIN_PARALLELISM", "2")
	_ = os.Setenv("DD_TEST_OPTIMIZATION_RUNNER_MAX_PARALLELISM", "4")
	defer func() {
		_ = os.Unsetenv("DD_TEST_OPTIMIZATION_RUNNER_MIN_PARALLELISM")
		_ = os.Unsetenv("DD_TEST_OPTIMIZATION_RUNNER_MAX_PARALLELISM")
	}()
	settings.Init()

	var tests []testoptimization.Test
	skippableTests := map[string]bool{}
	for suiteIndex := range 4 {
		suite := fmt.Sprintf("TestSuite%d", suiteIndex)
		sourceFile := fmt.Sprintf("test/file%d_test.rb", suiteIndex)
		for testIndex := range 10 {
			name := fmt.Sprintf("test%d", testIndex)
			test := testoptimization.Test{
				Module:          "rspec",
				Suite:           suite,
				Name:            name,
				Parameters:      "",
				SuiteSourceFile: sourceFile,
			}
			tests = append(tests, test)
			if testIndex > 0 {
				skippableTests[test.DatadogTestId()] = true
			}
		}
	}

	mockFramework := &MockFramework{
		FrameworkName: "rspec",
		Tests:         tests,
	}
	mockPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags:         map[string]string{"platform": "ruby"},
		Framework:    mockFramework,
	}

	runner := NewWithDependencies(
		mockPlatform, mockPlatform.Framework,
		&MockTestOptimizationClient{
			Settings:   testOptimizationSettings(true, true, false),
			Skippables: testSkippables(skippableTests),
		},
		newDefaultMockCIProviderDetector(),
	)

	if err := runner.Plan(context.Background()); err != nil {
		t.Fatalf("Plan() should not return error, got: %v", err)
	}

	assertFileContent(t, constants.SkippablePercentageOutputPath, "90.00")
	assertFileContent(t, constants.ParallelRunnersOutputPath, "2")
}

func TestTestPlanner_Setup_WithCIProvider(t *testing.T) {
	tempDir := t.TempDir()

	// Save current working directory and change to temp dir
	oldWd, _ := os.Getwd()
	defer func() { _ = os.Chdir(oldWd) }()
	_ = os.Chdir(tempDir)

	// Create .testoptimization directory
	_ = os.MkdirAll(constants.PlanDirectory, 0755)

	// Set parallelism to 1 to test single runner behavior
	_ = os.Setenv("DD_TEST_OPTIMIZATION_RUNNER_MIN_PARALLELISM", "1")
	_ = os.Setenv("DD_TEST_OPTIMIZATION_RUNNER_MAX_PARALLELISM", "1")
	defer func() {
		_ = os.Unsetenv("DD_TEST_OPTIMIZATION_RUNNER_MIN_PARALLELISM")
		_ = os.Unsetenv("DD_TEST_OPTIMIZATION_RUNNER_MAX_PARALLELISM")
	}()
	settings.Init()

	// Setup mocks for test with CI provider
	mockFramework := &MockFramework{
		FrameworkName: "rspec",
		Tests: []testoptimization.Test{
			{Suite: "TestSuite1", Name: "test1", Parameters: "", SuiteSourceFile: "test/file1_test.rb"},
			{Suite: "TestSuite2", Name: "test2", Parameters: "", SuiteSourceFile: "test/file2_test.rb"},
		},
	}

	mockPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags:         map[string]string{"platform": "ruby"},
		Framework:    mockFramework,
	}
	mockOptimizationClient := &MockTestOptimizationClient{
		Settings: testOptimizationSettings(true, true, false),
		Skippables: testSkippables(map[string]bool{
			(&testoptimization.Test{Module: "rspec", Suite: "TestSuite1", Name: "test1"}).DatadogTestId(): true, // Skip test1 = 50% skippable
		}),
	}

	// Mock CI provider that should be called
	mockCIProvider := &MockCIProvider{
		ProviderName: "github",
	}
	mockCIProviderDetector := &MockCIProviderDetector{
		CIProvider: mockCIProvider,
	}

	runner := NewWithDependencies(mockPlatform, mockPlatform.Framework, mockOptimizationClient, mockCIProviderDetector)

	// Run Setup
	err := runner.Plan(context.Background())
	if err != nil {
		t.Fatalf("Setup() should not return error, got: %v", err)
	}

	// Verify CI provider Configure was called
	if !mockCIProvider.ConfigureCalled {
		t.Error("Expected CI provider Configure to be called")
	}

	// Verify Configure was called with the correct parallel runners count (1, since max=1)
	expectedRunners := 1
	if mockCIProvider.ParallelRunners != expectedRunners {
		t.Errorf("Expected CI provider Configure called with %d parallel runners, got %d",
			expectedRunners, mockCIProvider.ParallelRunners)
	}
}

func TestTestPlanner_Setup_CIProviderDetectionFailure(t *testing.T) {
	tempDir := t.TempDir()

	// Save current working directory and change to temp dir
	oldWd, _ := os.Getwd()
	defer func() { _ = os.Chdir(oldWd) }()
	_ = os.Chdir(tempDir)

	// Create .testoptimization directory
	_ = os.MkdirAll(constants.PlanDirectory, 0755)

	// Setup mocks for test without CI provider
	mockFramework := &MockFramework{
		FrameworkName: "rspec",
		Tests: []testoptimization.Test{
			{Suite: "TestSuite1", Name: "test1", Parameters: "", SuiteSourceFile: "test/file1_test.rb"},
		},
	}

	mockPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags:         map[string]string{"platform": "ruby"},
		Framework:    mockFramework,
	}
	mockOptimizationClient := &MockTestOptimizationClient{Skippables: testSkippables(map[string]bool{})}

	// Mock CI provider detector that fails
	mockCIProviderDetector := &MockCIProviderDetector{
		Err: errors.New("no CI provider detected"),
	}

	runner := NewWithDependencies(mockPlatform, mockPlatform.Framework, mockOptimizationClient, mockCIProviderDetector)

	// Run Setup - should succeed even if CI provider detection fails
	err := runner.Plan(context.Background())
	if err != nil {
		t.Fatalf("Setup() should not fail when CI provider detection fails, got: %v", err)
	}
}

func TestTestPlanner_Setup_CIProviderConfigureFailure(t *testing.T) {
	tempDir := t.TempDir()

	// Save current working directory and change to temp dir
	oldWd, _ := os.Getwd()
	defer func() { _ = os.Chdir(oldWd) }()
	_ = os.Chdir(tempDir)

	_ = os.MkdirAll(constants.PlanDirectory, 0755)

	// Setup mocks for test with failing CI provider
	mockFramework := &MockFramework{
		FrameworkName: "rspec",
		Tests: []testoptimization.Test{
			{Suite: "TestSuite1", Name: "test1", Parameters: "", SuiteSourceFile: "test/file1_test.rb"},
		},
	}

	mockPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags:         map[string]string{"platform": "ruby"},
		Framework:    mockFramework,
	}
	mockOptimizationClient := &MockTestOptimizationClient{Skippables: testSkippables(map[string]bool{})}

	// Mock CI provider that fails during configuration
	mockCIProvider := &MockCIProvider{
		ProviderName: "github",
		ConfigureErr: errors.New("configuration failed"),
	}
	mockCIProviderDetector := &MockCIProviderDetector{
		CIProvider: mockCIProvider,
	}

	runner := NewWithDependencies(mockPlatform, mockPlatform.Framework, mockOptimizationClient, mockCIProviderDetector)

	// Output failures must not let a missing has_tests gate silently skip runnable tests.
	err := runner.Plan(context.Background())
	assertPlannerErrorCode(t, err, errcode.PlanMetadataWriteFailed)
	if !errors.Is(err, mockCIProvider.ConfigureErr) {
		t.Fatalf("Plan() = %v, want wrapped CI configuration failure", err)
	}

	// Verify CI provider Configure was attempted
	if !mockCIProvider.ConfigureCalled {
		t.Error("Expected CI provider Configure to be called even if it fails")
	}
}

func TestTestPlanner_Setup_WithTestSplit(t *testing.T) {
	t.Run("single runner - copy test-files.txt to runner-0", func(t *testing.T) {
		// Create a temporary directory for test output
		tempDir := t.TempDir()

		// Save current working directory and change to temp dir
		oldWd, _ := os.Getwd()
		defer func() { _ = os.Chdir(oldWd) }()
		_ = os.Chdir(tempDir)

		// Create .testoptimization directory
		_ = os.MkdirAll(constants.PlanDirectory, 0755)

		// Set parallelism to 1 to test single runner behavior
		_ = os.Setenv("DD_TEST_OPTIMIZATION_RUNNER_MIN_PARALLELISM", "1")
		_ = os.Setenv("DD_TEST_OPTIMIZATION_RUNNER_MAX_PARALLELISM", "1")
		defer func() {
			_ = os.Unsetenv("DD_TEST_OPTIMIZATION_RUNNER_MIN_PARALLELISM")
			_ = os.Unsetenv("DD_TEST_OPTIMIZATION_RUNNER_MAX_PARALLELISM")
		}()
		settings.Init()

		// Setup mocks for single runner scenario
		mockFramework := &MockFramework{
			FrameworkName: "rspec",
			TestFiles:     []string{"test/file1_test.rb", "test/file2_test.rb"},
			Tests: []testoptimization.Test{
				{Suite: "TestSuite1", Name: "test1", Parameters: "", SuiteSourceFile: "test/file1_test.rb"},
				{Suite: "TestSuite2", Name: "test2", Parameters: "", SuiteSourceFile: "test/file2_test.rb"},
			},
		}

		mockPlatform := &MockPlatform{
			PlatformName: "ruby",
			Tags:         map[string]string{"platform": "ruby"},
			Framework:    mockFramework,
		}

		mockOptimizationClient := &MockTestOptimizationClient{
			Skippables: testSkippables(map[string]bool{}), // No tests skipped
		}

		runner := NewWithDependencies(mockPlatform, mockPlatform.Framework, mockOptimizationClient, newDefaultMockCIProviderDetector())

		// Run Setup
		err := runner.Plan(context.Background())
		if err != nil {
			t.Fatalf("Setup() should not return error, got: %v", err)
		}

		// Verify that tests-split directory was created
		if _, err := os.Stat(constants.TestsSplitDir); os.IsNotExist(err) {
			t.Error("Expected tests-split directory to be created when parallelRunners = 1")
		}

		// Verify that runner-0 file was created
		runnerFilePath := filepath.Join(constants.TestsSplitDir, "runner-0")
		if _, err := os.Stat(runnerFilePath); os.IsNotExist(err) {
			t.Error("Expected runner-0 file to be created when parallelRunners = 1")
		}

		// Verify that runner-0 contains the same content as test-files.txt
		testFilesContent, err := os.ReadFile(constants.TestFilesOutputPath)
		if err != nil {
			t.Fatalf("Failed to read test-files.txt: %v", err)
		}

		runnerContent, err := os.ReadFile(runnerFilePath)
		if err != nil {
			t.Fatalf("Failed to read runner-0 file: %v", err)
		}

		if string(testFilesContent) != string(runnerContent) {
			t.Errorf("Expected runner-0 content to match test-files.txt content.\ntest-files.txt: %q\nrunner-0: %q",
				string(testFilesContent), string(runnerContent))
		}

		// Verify the content contains the expected test files
		expectedContent := "test/file1_test.rb\ntest/file2_test.rb\n"
		if string(runnerContent) != expectedContent {
			t.Errorf("Expected runner-0 content %q, got %q", expectedContent, string(runnerContent))
		}
	})

	t.Run("multiple runners - split files created", func(t *testing.T) {
		// Create a temporary directory for test output
		tempDir := t.TempDir()

		// Save current working directory and change to temp dir
		oldWd, _ := os.Getwd()
		defer func() { _ = os.Chdir(oldWd) }()
		_ = os.Chdir(tempDir)

		// Create .testoptimization directory
		_ = os.MkdirAll(constants.PlanDirectory, 0755)

		// Setup mocks with test files that will create a predictable distribution
		mockFramework := &MockFramework{
			FrameworkName: "rspec",
			TestFiles:     []string{"test/file1_test.rb", "test/file2_test.rb", "test/file3_test.rb"},
			Tests: []testoptimization.Test{
				{Suite: "TestSuite1", Name: "test1", Parameters: "", SuiteSourceFile: "test/file1_test.rb"},
				{Suite: "TestSuite1", Name: "test2", Parameters: "", SuiteSourceFile: "test/file1_test.rb"}, // 2 tests in file1
				{Suite: "TestSuite2", Name: "test3", Parameters: "", SuiteSourceFile: "test/file2_test.rb"}, // 1 test in file2
				{Suite: "TestSuite3", Name: "test4", Parameters: "", SuiteSourceFile: "test/file3_test.rb"}, // 1 test in file3
			},
		}

		mockPlatform := &MockPlatform{
			PlatformName: "ruby",
			Tags:         map[string]string{"platform": "ruby"},
			Framework:    mockFramework,
		}

		mockOptimizationClient := &MockTestOptimizationClient{
			Skippables: testSkippables(map[string]bool{}), // No tests skipped
		}

		expectedParallelRunnersCount := 2
		maxParallelism := 4
		// Set environment variables to force multiple parallel runners
		_ = os.Setenv("DD_TEST_OPTIMIZATION_RUNNER_MIN_PARALLELISM", "2")
		_ = os.Setenv("DD_TEST_OPTIMIZATION_RUNNER_MAX_PARALLELISM", strconv.Itoa(maxParallelism))
		defer func() {
			_ = os.Unsetenv("DD_TEST_OPTIMIZATION_RUNNER_MIN_PARALLELISM")
			_ = os.Unsetenv("DD_TEST_OPTIMIZATION_RUNNER_MAX_PARALLELISM")
		}()

		// Reinitialize settings to pick up environment variables
		settings.Init()

		runner := NewWithDependencies(mockPlatform, mockPlatform.Framework, mockOptimizationClient, newDefaultMockCIProviderDetector())

		// Run Setup
		err := runner.Plan(context.Background())
		if err != nil {
			t.Fatalf("Setup() should not return error, got: %v", err)
		}

		// Verify that tests-split directory was created
		if _, err := os.Stat(constants.TestsSplitDir); os.IsNotExist(err) {
			t.Error("Expected tests-split directory to be created")
		}

		// With this split, 2 runners are as fast as 3 and more balanced.
		// Verify runner files exist
		for i := range expectedParallelRunnersCount {
			runnerPath := filepath.Join(constants.TestsSplitDir, fmt.Sprintf("runner-%d", i))
			if _, err := os.Stat(runnerPath); os.IsNotExist(err) {
				t.Errorf("Expected runner-%d file to exist", i)
			}
		}

		// Verify content of runner files
		// With the test distribution (file1: 2 tests, file2: 1 test, file3: 1 test),
		// expected: runner 0 gets file1 (2 tests), runner 1 gets file2+file3 (2 tests).
		runner0Content, err := os.ReadFile(filepath.Join(constants.TestsSplitDir, "runner-0"))
		if err != nil {
			t.Fatalf("Failed to read runner-0 file: %v", err)
		}

		// Verify runner-0 has the largest file (file1 with 2 tests)
		runner0Files := strings.Fields(strings.TrimSpace(string(runner0Content)))
		if !slices.Contains(runner0Files, "test/file1_test.rb") {
			t.Error("Expected runner-0 to contain test/file1_test.rb (largest file)")
		}

		// Count total files across all runners
		totalFiles := 0
		for i := range expectedParallelRunnersCount {
			runnerPath := filepath.Join(constants.TestsSplitDir, fmt.Sprintf("runner-%d", i))
			content, err := os.ReadFile(runnerPath)
			if err != nil {
				continue
			}
			files := strings.Fields(strings.TrimSpace(string(content)))
			totalFiles += len(files)
		}

		// Should have all 3 test files distributed
		if totalFiles != 3 {
			t.Errorf("Expected 3 total files distributed across runners, got %d", totalFiles)
		}
	})
}

// TestTestPlanner_Plan_SubdirRootRelativeDiscovery_WritesNormalizedPaths
// reproduces the end-to-end bug from issue #33: Plan writes repo-root-relative paths
// that become invalid for workers running from a monorepo subdirectory.
func TestTestPlanner_Plan_SubdirRootRelativeDiscovery_WritesNormalizedPaths(t *testing.T) {
	// Create a temp monorepo: repoRoot/core/spec/...
	repoRoot := t.TempDir()

	// Initialize git repo at the root
	cmd := exec.Command("git", "init")
	cmd.Dir = repoRoot
	cmd.Env = gitTestEnv()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("failed to init git repo: %v\n%s", err, string(out))
	}
	cmd = exec.Command("git", "commit", "--allow-empty", "-m", "init")
	cmd.Dir = repoRoot
	cmd.Env = append(gitTestEnv(),
		"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@test.com",
		"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@test.com",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("failed to create initial commit: %v\n%s", err, string(out))
	}

	coreDir := filepath.Join(repoRoot, "core")
	_ = os.MkdirAll(filepath.Join(coreDir, "spec", "models"), 0755)
	_ = os.WriteFile(filepath.Join(coreDir, "spec", "models", "order_spec.rb"), []byte("# spec"), 0644)
	_ = os.WriteFile(filepath.Join(coreDir, "spec", "models", "payment_spec.rb"), []byte("# spec"), 0644)

	// chdir into subdirectory
	oldWd, _ := os.Getwd()
	defer func() { _ = os.Chdir(oldWd) }()
	_ = os.Chdir(coreDir)
	ciUtils.ResetCwdSubdirPrefixForTesting()
	t.Cleanup(ciUtils.ResetCwdSubdirPrefixForTesting)

	// Set parallelism to 1
	_ = os.Setenv("DD_TEST_OPTIMIZATION_RUNNER_MIN_PARALLELISM", "1")
	_ = os.Setenv("DD_TEST_OPTIMIZATION_RUNNER_MAX_PARALLELISM", "1")
	defer func() {
		_ = os.Unsetenv("DD_TEST_OPTIMIZATION_RUNNER_MIN_PARALLELISM")
		_ = os.Unsetenv("DD_TEST_OPTIMIZATION_RUNNER_MAX_PARALLELISM")
	}()
	settings.Init()

	// Full discovery returns repo-root-relative paths (the bug)
	mockFramework := &MockFramework{
		FrameworkName: "rspec",
		Tests: []testoptimization.Test{
			{Suite: "Order", Name: "should be valid", Parameters: "", SuiteSourceFile: "core/spec/models/order_spec.rb"},
			{Suite: "Payment", Name: "should process", Parameters: "", SuiteSourceFile: "core/spec/models/payment_spec.rb"},
		},
	}

	mockPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags:         map[string]string{"platform": "ruby"},
		Framework:    mockFramework,
	}
	mockOptimizationClient := testOptimizationClientRequiringFullDiscovery()

	runner := NewWithDependencies(mockPlatform, mockPlatform.Framework, mockOptimizationClient, newDefaultMockCIProviderDetector())

	err := runner.Plan(context.Background())
	if err != nil {
		t.Fatalf("Plan() should not return error, got: %v", err)
	}

	// Verify test-files.txt contains CWD-relative paths
	testFilesContent, err := os.ReadFile(constants.TestFilesOutputPath)
	if err != nil {
		t.Fatalf("Failed to read test-files.txt: %v", err)
	}

	testFilesStr := string(testFilesContent)
	if strings.Contains(testFilesStr, "core/") {
		t.Errorf("test-files.txt should not contain repo-root prefix 'core/', got:\n%s", testFilesStr)
	}

	expectedContent := "spec/models/order_spec.rb\nspec/models/payment_spec.rb\n"
	if testFilesStr != expectedContent {
		t.Errorf("Expected test-files.txt content:\n%s\nGot:\n%s", expectedContent, testFilesStr)
	}

	// Verify runner-0 split file also contains CWD-relative paths
	runnerContent, err := os.ReadFile(filepath.Join(constants.TestsSplitDir, "runner-0"))
	if err != nil {
		t.Fatalf("Failed to read runner-0: %v", err)
	}

	runnerStr := string(runnerContent)
	if strings.Contains(runnerStr, "core/") {
		t.Errorf("runner-0 should not contain repo-root prefix 'core/', got:\n%s", runnerStr)
	}
}
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	originalLogger := slog.Default()
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	slog.SetDefault(logger)
	t.Cleanup(func() {
		slog.SetDefault(originalLogger)
	})
	return &buf
}

func TestTestPlanner_PreparePlanningData_Success(t *testing.T) {
	ctx := context.Background()
	environment.ResetCITags()
	t.Cleanup(environment.ResetCITags)

	// Setup mocks
	mockFramework := &MockFramework{
		FrameworkName:    "rspec",
		TestPatternValue: "test/**/*_test.rb",
		TestFiles: []string{
			"test/file1_test.rb",
			"test/file2_test.rb",
			"test/fast_only_test.rb",
		},
		Tests: []testoptimization.Test{
			{Module: "rspec", Suite: "TestSuite1", Name: "test1", Parameters: "", SuiteSourceFile: "test/file1_test.rb"},
			{Module: "rspec", Suite: "TestSuite1", Name: "test2", Parameters: "", SuiteSourceFile: "test/file1_test.rb"},
			{Module: "rspec", Suite: "TestSuite2", Name: "test3", Parameters: "", SuiteSourceFile: "test/file2_test.rb"},
			{Module: "rspec", Suite: "TestSuite3", Name: "test4", Parameters: "", SuiteSourceFile: "test/file3_test.rb"},
		},
	}

	mockPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags: map[string]string{
			"platform": "ruby",
			"version":  "3.0",
		},
		Framework: mockFramework,
	}

	mockOptimizationClient := &MockTestOptimizationClient{
		Settings: testOptimizationSettings(true, true, false),
		Skippables: testSkippables(map[string]bool{
			(&testoptimization.Test{Module: "rspec", Suite: "TestSuite1", Name: "test2"}).DatadogTestId(): true, // Skip test2
			(&testoptimization.Test{Module: "rspec", Suite: "TestSuite3", Name: "test4"}).DatadogTestId(): true, // Skip test4
		}),
		Durations: map[string]map[string]api.TestSuiteDurationInfo{
			"rspec": {
				"TestSuite1": {
					SourceFile: "test/file1_test.rb",
					Duration:   api.DurationPercentiles{P50: "7000000", P90: "2000000"},
				},
			},
		},
	}

	runner := NewWithDependencies(mockPlatform, mockPlatform.Framework, mockOptimizationClient, newDefaultMockCIProviderDetector())

	err := runner.PreparePlanningData(ctx)

	if err != nil {
		t.Errorf("PreparePlanningData() should not return error, got: %v", err)
	}

	// Verify optimization client was initialized
	if !mockOptimizationClient.InitializeCalled {
		t.Error("PreparePlanningData() should initialize optimization client")
	}

	// Verify tags were passed to optimization client
	if mockOptimizationClient.Tags["platform"] != "ruby" {
		t.Error("PreparePlanningData() should pass platform tags to optimization client")
	}

	// Verify optimization client was shut down
	if !mockOptimizationClient.ShutdownCalled {
		t.Error("PreparePlanningData() should shutdown optimization client")
	}

	expectedFiles := map[string]bool{
		"test/file1_test.rb": true, // test1 is not skipped
		"test/file2_test.rb": true, // test3 is not skipped
		"test/file3_test.rb": true, // test4 is skipped but the source file is discovered
	}

	if len(runner.testFiles) != len(expectedFiles) {
		t.Errorf("PreparePlanningData() should result in %d test files, got %d", len(expectedFiles), len(runner.testFiles))
	}

	if weightedFiles := runner.calculateFileWeights(); len(weightedFiles) != 2 {
		t.Errorf("Expected weighted files to omit fully skipped and fast-only files, got %v", weightedFiles)
	}
	expectedTestFileWeights := map[string]int{
		"test/file1_test.rb": 3,
		"test/file2_test.rb": constants.DefaultTestFileWeight,
	}
	if len(runner.testFileWeights) != len(expectedTestFileWeights) {
		t.Errorf("Expected precomputed test file weights to have %d entries, got %v", len(expectedTestFileWeights), runner.testFileWeights)
	}
	for testFile, expectedWeight := range expectedTestFileWeights {
		if runner.testFileWeights[testFile] != expectedWeight {
			t.Errorf("Expected precomputed weight for %s to be %d, got %d", testFile, expectedWeight, runner.testFileWeights[testFile])
		}
	}

	for file := range runner.testFiles {
		if !expectedFiles[file] {
			t.Errorf("Unexpected test file: %s", file)
		}
	}

	suite1 := runner.suiteAggregates[testSuiteKey{Module: "rspec", Suite: "TestSuite1"}]
	if suite1.NumTests != 2 {
		t.Errorf("Expected Suite1 total test count 2, got %d", suite1.NumTests)
	}
	if suite1.NumTestsSkipped != 1 {
		t.Errorf("Expected Suite1 skipped test count 1, got %d", suite1.NumTestsSkipped)
	}

	if weight, ok := runner.testFileWeight("test/file1_test.rb"); !ok || weight != 3 {
		t.Errorf("Expected file1 weight to use backend p50 adjusted for skipped tests and converted to 3ms, got weight=%d ok=%t", weight, ok)
	}

	expectedFile2Weight := int(time.Second / time.Millisecond)
	if weight, ok := runner.testFileWeight("test/file2_test.rb"); !ok || weight != expectedFile2Weight {
		t.Errorf("Expected file2 weight to use count fallback %d, got weight=%d ok=%t", expectedFile2Weight, weight, ok)
	}

	// Verify skippable percentage was calculated correctly (2 out of 4 tests skipped = 50%)
	expectedPercentage := 50.0
	if runner.skippablePercentage != expectedPercentage {
		t.Errorf("PreparePlanningData() should calculate skippable percentage as %.2f, got %.2f",
			expectedPercentage, runner.skippablePercentage)
	}

	if !mockOptimizationClient.DurationsCalled {
		t.Error("PreparePlanningData() should fetch test suite durations")
	}
	report := runner.newPlanReportData(splitScore{})
	if !report.TestSuiteDurations.Available ||
		report.TestSuiteDurations.Modules != 1 ||
		report.TestSuiteDurations.Suites != 1 {
		t.Errorf("Expected plan report to summarize fetched durations, got %+v", report.TestSuiteDurations)
	}
}

func TestTestPlanner_PreparePlanningData_AttemptToFixTakesPriorityOverTIA(t *testing.T) {
	for _, scenario := range []struct {
		name            string
		managed         bool
		wantSkippedFile bool
	}{
		{name: "attempt to fix data", managed: true, wantSkippedFile: true},
		{name: "test management data unavailable", managed: false, wantSkippedFile: false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			environment.ResetCITags()
			t.Cleanup(environment.ResetCITags)
			mockFramework := &MockFramework{
				FrameworkName: "rspec",
				Tests: []testoptimization.Test{
					{Module: "rspec", Suite: "Suite1", Name: "fixing", SuiteSourceFile: "spec/file1_spec.rb"},
					{Module: "rspec", Suite: "Suite2", Name: "fixing", SuiteSourceFile: "spec/file2_spec.rb"},
					{Module: "rspec", Suite: "Suite3", Name: "ordinary", SuiteSourceFile: "spec/file3_spec.rb"},
				},
			}
			mockPlatform := &MockPlatform{PlatformName: "ruby", Tags: map[string]string{"platform": "ruby"}, Framework: mockFramework}
			client := &MockTestOptimizationClient{
				Settings: testOptimizationSettings(true, true, true),
				Skippables: api.Skippables{
					Tests: api.SkippableTests{
						(&testoptimization.Test{Module: "rspec", Suite: "Suite1", Name: "fixing"}).DatadogTestId():   true,
						(&testoptimization.Test{Module: "rspec", Suite: "Suite3", Name: "ordinary"}).DatadogTestId(): true,
					},
					Suites: api.SkippableSuites{{Module: "rspec", Suite: "Suite2"}: true},
				},
			}
			if scenario.managed {
				attemptToFix := api.TestManagementTestsResponseDataTestProperties{Properties: api.TestManagementTestsResponseDataTestPropertiesAttributes{AttemptToFix: true}}
				client.TestManagementTests = &api.TestManagementTestsResponseDataModules{Modules: map[string]api.TestManagementTestsResponseDataSuites{
					"rspec": {Suites: map[string]api.TestManagementTestsResponseDataTests{
						"Suite1": {Tests: map[string]api.TestManagementTestsResponseDataTestProperties{"fixing": attemptToFix}},
						"Suite2": {Tests: map[string]api.TestManagementTestsResponseDataTestProperties{"fixing": attemptToFix}},
					}},
				}}
			}
			planner := NewWithDependencies(mockPlatform, mockPlatform.Framework, client, newDefaultMockCIProviderDetector())
			if err := planner.PreparePlanningData(context.Background()); err != nil {
				t.Fatalf("PreparePlanningData() should not return error, got: %v", err)
			}
			for _, file := range []string{"spec/file1_spec.rb", "spec/file2_spec.rb"} {
				if _, ok := planner.testFileWeights[file]; !ok {
					t.Errorf("Expected attempt-to-fix file %s to be scheduled, got %v", file, planner.testFileWeights)
				}
			}
			if _, ok := planner.testFileWeights["spec/file3_spec.rb"]; ok == scenario.wantSkippedFile {
				t.Errorf("Expected spec/file3_spec.rb scheduled=%v, got %v", !scenario.wantSkippedFile, planner.testFileWeights)
			}
		})
	}
}

func TestTestPlanner_PreparePlanningData_SkippingControlsDisableTIA(t *testing.T) {
	for _, control := range []struct{ key, value string }{
		{"DD_CIVISIBILITY_ITR_ENABLED", "false"},
		{"_DD_CIVISIBILITY_ITR_PREVENT_TEST_SKIPPING", "true"},
	} {
		t.Run(control.key, func(t *testing.T) {
			environment.ResetCITags()
			t.Cleanup(environment.ResetCITags)
			t.Setenv(control.key, control.value)
			mockFramework := &MockFramework{
				FrameworkName: "rspec",
				Tests:         []testoptimization.Test{{Module: "rspec", Suite: "Suite1", Name: "test1", SuiteSourceFile: "spec/file1_spec.rb"}},
			}
			mockPlatform := &MockPlatform{PlatformName: "ruby", Tags: map[string]string{"platform": "ruby"}, Framework: mockFramework}
			client := &MockTestOptimizationClient{
				Settings: testOptimizationSettings(true, true, false),
				Skippables: testSkippables(map[string]bool{
					(&testoptimization.Test{Module: "rspec", Suite: "Suite1", Name: "test1"}).DatadogTestId(): true,
				}),
			}
			planner := NewWithDependencies(mockPlatform, mockPlatform.Framework, client, newDefaultMockCIProviderDetector())
			if err := planner.PreparePlanningData(context.Background()); err != nil {
				t.Fatalf("PreparePlanningData() should not return error, got: %v", err)
			}
			if _, ok := planner.testFileWeights["spec/file1_spec.rb"]; !ok {
				t.Errorf("Expected %s=%s to keep the skippable file scheduled, got %v", control.key, control.value, planner.testFileWeights)
			}
		})
	}
}

func TestTestPlanner_PreparePlanningData_DisabledTestManagementTestsAreSkipped(t *testing.T) {
	ctx := context.Background()
	environment.ResetCITags()
	t.Cleanup(environment.ResetCITags)

	mockFramework := &MockFramework{
		FrameworkName: "rspec",
		Tests: []testoptimization.Test{
			{Module: "rspec", Suite: "Suite1", Name: "test1", Parameters: "", SuiteSourceFile: "spec/file1_spec.rb"},
			{Module: "rspec", Suite: "Suite1", Name: "test2", Parameters: "", SuiteSourceFile: "spec/file1_spec.rb"},
			{Module: "rspec", Suite: "Suite2", Name: "test3", Parameters: `{"arguments":{},"metadata":{"scoped_id":"1:2"}}`, SuiteSourceFile: "spec/file2_spec.rb"},
			{Module: "rspec", Suite: "Suite3", Name: "test4", Parameters: "", SuiteSourceFile: "spec/file3_spec.rb"},
			{Module: "rspec", Suite: "Suite4", Name: "test5", Parameters: "", SuiteSourceFile: "spec/file4_spec.rb"},
		},
	}
	mockPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags:         map[string]string{"platform": "ruby"},
		Framework:    mockFramework,
	}
	mockOptimizationClient := &MockTestOptimizationClient{
		Settings: testOptimizationSettings(true, true, true),
		Skippables: testSkippables(map[string]bool{
			(&testoptimization.Test{Module: "rspec", Suite: "Suite1", Name: "test2"}).DatadogTestId(): true,
		}),
		TestManagementTests: &api.TestManagementTestsResponseDataModules{
			Modules: map[string]api.TestManagementTestsResponseDataSuites{
				"rspec": {
					Suites: map[string]api.TestManagementTestsResponseDataTests{
						"Suite2": {
							Tests: map[string]api.TestManagementTestsResponseDataTestProperties{
								"test3": {Properties: api.TestManagementTestsResponseDataTestPropertiesAttributes{Disabled: true}},
							},
						},
						"Suite3": {
							Tests: map[string]api.TestManagementTestsResponseDataTestProperties{
								"test4": {Properties: api.TestManagementTestsResponseDataTestPropertiesAttributes{Quarantined: true}},
							},
						},
						"Suite4": {
							Tests: map[string]api.TestManagementTestsResponseDataTestProperties{
								"test5": {Properties: api.TestManagementTestsResponseDataTestPropertiesAttributes{Disabled: true, AttemptToFix: true}},
							},
						},
					},
				},
			},
		},
	}

	runner := NewWithDependencies(
		mockPlatform, mockPlatform.Framework,
		mockOptimizationClient,
		newDefaultMockCIProviderDetector(),
	)

	if err := runner.PreparePlanningData(ctx); err != nil {
		t.Fatalf("PreparePlanningData() should not return error, got: %v", err)
	}

	suite1 := runner.suiteAggregates[testSuiteKey{Module: "rspec", Suite: "Suite1"}]
	if suite1.NumTests != 2 || suite1.NumTestsSkipped != 1 {
		t.Errorf("Expected Suite1 to skip only the TIA-skippable test, got %+v", suite1)
	}

	suite2 := runner.suiteAggregates[testSuiteKey{Module: "rspec", Suite: "Suite2"}]
	if suite2.NumTests != 1 || suite2.NumTestsSkipped != 1 {
		t.Errorf("Expected Suite2 disabled test to be skipped, got %+v", suite2)
	}

	suite3 := runner.suiteAggregates[testSuiteKey{Module: "rspec", Suite: "Suite3"}]
	if suite3.NumTests != 1 || suite3.NumTestsSkipped != 0 {
		t.Errorf("Expected Suite3 quarantined test to remain runnable, got %+v", suite3)
	}

	suite4 := runner.suiteAggregates[testSuiteKey{Module: "rspec", Suite: "Suite4"}]
	if suite4.NumTests != 1 || suite4.NumTestsSkipped != 0 {
		t.Errorf("Expected Suite4 attempt-to-fix test to remain runnable, got %+v", suite4)
	}

	if _, ok := runner.testFileWeights["spec/file4_spec.rb"]; !ok {
		t.Errorf("Expected attempt-to-fix file to be scheduled, got %v", runner.testFileWeights)
	}

	report := runner.newPlanReportData(splitScore{})
	if report.Skippables.TIATests != 1 || report.Skippables.TIASuites != 0 || report.Planning.Skipping.DisabledTests != 1 {
		t.Errorf("Expected planner report to split TIA skippables and disabled tests, got skippables=%+v planning=%+v",
			report.Skippables, report.Planning.Skipping)
	}
}

func TestTestPlanner_PreparePlanningData_TIASkipsRequireParametersMatch(t *testing.T) {
	ctx := context.Background()
	environment.ResetCITags()
	t.Cleanup(environment.ResetCITags)

	parameterizedRunnableTest := testoptimization.Test{
		Module:          "rspec",
		Suite:           "Suite1",
		Name:            "same name",
		Parameters:      `{"arguments":{},"metadata":{"scoped_id":"1:1"}}`,
		SuiteSourceFile: "spec/file1_spec.rb",
	}
	parameterizedSkippedTest := testoptimization.Test{
		Module:          "rspec",
		Suite:           "Suite1",
		Name:            "same name",
		Parameters:      `{"arguments":{},"metadata":{"scoped_id":"1:2"}}`,
		SuiteSourceFile: "spec/file1_spec.rb",
	}
	mockFramework := &MockFramework{
		FrameworkName: "rspec",
		Tests: []testoptimization.Test{
			parameterizedRunnableTest,
			parameterizedSkippedTest,
		},
	}
	mockPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags:         map[string]string{"platform": "ruby"},
		Framework:    mockFramework,
	}
	mockOptimizationClient := &MockTestOptimizationClient{
		Settings: testOptimizationSettings(true, true, false),
		Skippables: testSkippables(map[string]bool{
			(&testoptimization.Test{Module: "rspec", Suite: "Suite1", Name: "same name"}).DatadogTestId(): true,
			parameterizedSkippedTest.DatadogTestId():                                                      true,
		}),
	}

	runner := NewWithDependencies(
		mockPlatform, mockPlatform.Framework,
		mockOptimizationClient,
		newDefaultMockCIProviderDetector(),
	)

	if err := runner.PreparePlanningData(ctx); err != nil {
		t.Fatalf("PreparePlanningData() should not return error, got: %v", err)
	}

	aggregate := runner.suiteAggregates[testSuiteKey{Module: "rspec", Suite: "Suite1"}]
	if aggregate.NumTests != 2 || aggregate.NumTestsSkipped != 1 {
		t.Errorf("Expected only the exact TIA parameter match to be skipped, got %+v", aggregate)
	}
}

func TestTestPlanner_PreparePlanningData_ModuleQualifiedSkipsDoNotCrossModules(t *testing.T) {
	ctx := context.Background()
	environment.ResetCITags()
	t.Cleanup(environment.ResetCITags)

	mockFramework := &MockFramework{
		FrameworkName: "rspec",
		Tests: []testoptimization.Test{
			{Module: "module-a", Suite: "SharedSuite", Name: "same name", Parameters: "", SuiteSourceFile: "spec/module_a_spec.rb"},
			{Module: "module-b", Suite: "SharedSuite", Name: "same name", Parameters: "", SuiteSourceFile: "spec/module_b_spec.rb"},
			{Module: "module-c", Suite: "ManagedSuite", Name: "same name", Parameters: "", SuiteSourceFile: "spec/module_c_spec.rb"},
			{Module: "module-d", Suite: "ManagedSuite", Name: "same name", Parameters: "", SuiteSourceFile: "spec/module_d_spec.rb"},
		},
	}
	mockPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags:         map[string]string{"platform": "ruby"},
		Framework:    mockFramework,
	}
	mockOptimizationClient := &MockTestOptimizationClient{
		Settings: testOptimizationSettings(true, true, true),
		Skippables: testSkippables(map[string]bool{
			(&testoptimization.Test{Module: "module-a", Suite: "SharedSuite", Name: "same name"}).DatadogTestId(): true,
		}),
		TestManagementTests: &api.TestManagementTestsResponseDataModules{
			Modules: map[string]api.TestManagementTestsResponseDataSuites{
				"module-c": {
					Suites: map[string]api.TestManagementTestsResponseDataTests{
						"ManagedSuite": {
							Tests: map[string]api.TestManagementTestsResponseDataTestProperties{
								"same name": {Properties: api.TestManagementTestsResponseDataTestPropertiesAttributes{Disabled: true}},
							},
						},
					},
				},
			},
		},
	}

	runner := NewWithDependencies(
		mockPlatform, mockPlatform.Framework,
		mockOptimizationClient,
		newDefaultMockCIProviderDetector(),
	)

	if err := runner.PreparePlanningData(ctx); err != nil {
		t.Fatalf("PreparePlanningData() should not return error, got: %v", err)
	}

	expectSkipped := func(module, suite string, skipped int) {
		t.Helper()
		aggregate := runner.suiteAggregates[testSuiteKey{Module: module, Suite: suite}]
		if aggregate.NumTests != 1 || aggregate.NumTestsSkipped != skipped {
			t.Errorf("Expected %s/%s to skip %d tests, got %+v", module, suite, skipped, aggregate)
		}
	}

	expectSkipped("module-a", "SharedSuite", 1)
	expectSkipped("module-b", "SharedSuite", 0)
	expectSkipped("module-c", "ManagedSuite", 1)
	expectSkipped("module-d", "ManagedSuite", 0)
}

func TestTestPlanner_PreparePlanningData_TestManagementDoesNotKeepFullDiscoveryWhenTIASkippingDisabled(t *testing.T) {
	t.Chdir(t.TempDir())
	ctx := context.Background()
	environment.ResetCITags()
	t.Cleanup(environment.ResetCITags)

	mockFramework := &MockFramework{
		FrameworkName:    "rspec",
		TestFiles:        []string{"spec/file1_spec.rb", "spec/file2_spec.rb", "spec/file3_spec.rb"},
		DiscoverTestsErr: errors.New("full discovery cancelled because TIA skipping is disabled"),
		Tests: []testoptimization.Test{
			{Module: "rspec", Suite: "Suite1", Name: "runnable", Parameters: "", SuiteSourceFile: "spec/file1_spec.rb"},
			{Module: "rspec", Suite: "Suite1", Name: "disabled", Parameters: "", SuiteSourceFile: "spec/file1_spec.rb"},
			{Module: "rspec", Suite: "Suite2", Name: "not_applied", Parameters: "", SuiteSourceFile: "spec/file2_spec.rb"},
			{Module: "rspec", Suite: "Suite3", Name: "disabled", Parameters: "", SuiteSourceFile: "spec/file3_spec.rb"},
		},
	}
	mockPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags:         map[string]string{"platform": "ruby"},
		Framework:    mockFramework,
	}
	mockOptimizationClient := &MockTestOptimizationClient{
		Settings: testOptimizationSettings(false, false, true),
		Skippables: testSkippables(map[string]bool{
			(&testoptimization.Test{Module: "rspec", Suite: "Suite2", Name: "not_applied"}).DatadogTestId(): true,
		}),
		TestManagementTests: &api.TestManagementTestsResponseDataModules{
			Modules: map[string]api.TestManagementTestsResponseDataSuites{
				"rspec": {
					Suites: map[string]api.TestManagementTestsResponseDataTests{
						"Suite1": {
							Tests: map[string]api.TestManagementTestsResponseDataTestProperties{
								"disabled": {Properties: api.TestManagementTestsResponseDataTestPropertiesAttributes{Disabled: true}},
							},
						},
						"Suite3": {
							Tests: map[string]api.TestManagementTestsResponseDataTestProperties{
								"disabled": {Properties: api.TestManagementTestsResponseDataTestPropertiesAttributes{Disabled: true}},
							},
						},
					},
				},
			},
		},
	}

	runner := NewWithDependencies(
		mockPlatform, mockPlatform.Framework,
		mockOptimizationClient,
		newDefaultMockCIProviderDetector(),
	)

	if err := runner.PreparePlanningData(ctx); err != nil {
		t.Fatalf("PreparePlanningData() should not return error, got: %v", err)
	}

	if len(runner.suiteAggregates) != 0 {
		t.Errorf("Expected fast discovery fallback without full-discovery suite aggregates, got %+v", runner.suiteAggregates)
	}

	if _, ok := runner.testFileWeights["spec/file3_spec.rb"]; !ok {
		t.Errorf("Expected disabled test management file to remain runnable in fast discovery fallback, got %v", runner.testFileWeights)
	}

	if len(runner.testFileWeights) != len(mockFramework.TestFiles) {
		t.Errorf("Expected fast discovery fallback to keep all discovered files, got %v", runner.testFileWeights)
	}

	report := runner.newPlanReportData(splitScore{})
	if report.Skippables.TIATests != 0 || report.Skippables.TIASuites != 0 || report.Planning.Skipping.DisabledTests != 0 {
		t.Errorf("Expected planner report to split TIA skippables and disabled tests, got skippables=%+v planning=%+v",
			report.Skippables, report.Planning.Skipping)
	}
}

func TestTestPlanner_PreparePlanningData_CancelsFullDiscoveryWhenNoTIASkippableTests(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	environment.ResetCITags()
	t.Cleanup(environment.ResetCITags)
	logs := captureLogs(t)

	mockFramework := &longRunningDiscoveryFramework{
		MockFramework: MockFramework{
			FrameworkName: "rspec",
			TestFiles:     []string{"spec/local_spec.rb"},
		},
	}
	mockPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags:         map[string]string{"platform": "ruby"},
		Framework:    mockFramework,
	}
	mockOptimizationClient := &MockTestOptimizationClient{
		Settings:   testOptimizationSettings(true, true, false),
		Skippables: testSkippables(map[string]bool{}),
	}

	runner := NewWithDependencies(
		mockPlatform, mockPlatform.Framework,
		mockOptimizationClient,
		newDefaultMockCIProviderDetector(),
	)

	if err := runner.PreparePlanningData(ctx); err != nil {
		t.Fatalf("PreparePlanningData() should not return error, got: %v", err)
	}

	if _, ok := runner.testFiles["spec/local_spec.rb"]; !ok {
		t.Errorf("Expected fast-discovered file after empty TIA skip set, got %v", runner.testFiles)
	}
	if len(runner.suiteAggregates) != 0 {
		t.Errorf("Expected cancelled full discovery to leave no suite aggregates, got %+v", runner.suiteAggregates)
	}
	if runner.skippablePercentage != 0 {
		t.Errorf("Expected zero skippable percentage without full discovery data, got %.2f", runner.skippablePercentage)
	}
	if !strings.Contains(logs.String(), "No TIA-skippable tests or suites found for this run, cancelling full test discovery") {
		t.Errorf("Expected log about skipping full discovery when no TIA-skippable tests exist, got: %s", logs.String())
	}
}

func TestTestPlanner_PreparePlanningData_ReturnsParentContextCancellation(t *testing.T) {
	t.Chdir(t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	mockFramework := &longRunningDiscoveryFramework{
		MockFramework: MockFramework{
			FrameworkName: "rspec",
			TestFiles:     []string{"spec/local_spec.rb"},
		},
	}
	mockPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags:         map[string]string{"platform": "ruby"},
		Framework:    mockFramework,
	}
	runner := NewWithDependencies(
		mockPlatform, mockPlatform.Framework,
		testOptimizationClientRequiringFullDiscovery(),
		newDefaultMockCIProviderDetector(),
	)

	if err := runner.PreparePlanningData(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("PreparePlanningData() error = %v, want context cancellation", err)
	}
}

func TestTestPlanner_PreparePlanningData_RunsFullDiscoveryInParallelWithBackend(t *testing.T) {
	t.Chdir(t.TempDir())
	ctx := context.Background()
	environment.ResetCITags()
	t.Cleanup(environment.ResetCITags)

	discoveredTest := testoptimization.Test{
		Module:          "rspec",
		Suite:           "ParallelSuite",
		Name:            "test1",
		SuiteSourceFile: "spec/parallel_spec.rb",
	}
	discoveryStarted := make(chan struct{})
	var closeDiscoveryStarted sync.Once
	mockFramework := &MockFramework{
		FrameworkName:    "rspec",
		TestPatternValue: filepath.Join("spec", "**", "*_spec.rb"),
		Tests:            []testoptimization.Test{discoveredTest},
		OnDiscoverTests: func() {
			closeDiscoveryStarted.Do(func() {
				close(discoveryStarted)
			})
		},
	}
	mockPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags:         map[string]string{"platform": "ruby"},
		Framework:    mockFramework,
	}
	mockOptimizationClient := &waitForDiscoveryOptimizationClient{
		MockTestOptimizationClient: MockTestOptimizationClient{
			Settings: testOptimizationSettings(true, true, false),
			Skippables: testSkippables(map[string]bool{
				discoveredTest.DatadogTestId(): true,
			}),
		},
		discoveryStarted: discoveryStarted,
	}

	runner := NewWithDependencies(
		mockPlatform, mockPlatform.Framework,
		mockOptimizationClient,
		newDefaultMockCIProviderDetector(),
	)

	if err := runner.PreparePlanningData(ctx); err != nil {
		t.Fatalf("PreparePlanningData() should not return error, got: %v", err)
	}
	if mockOptimizationClient.TimedOut() {
		t.Fatal("backend settings finished before full discovery started; expected full discovery to run in parallel")
	}
	if len(mockFramework.DiscoverTestsFiles) != 1 {
		t.Fatalf("expected full discovery to run once, got %d calls", len(mockFramework.DiscoverTestsFiles))
	}
	aggregate := runner.suiteAggregates[testSuiteKey{Module: "rspec", Suite: "ParallelSuite"}]
	if aggregate.NumTests != 1 || aggregate.NumTestsSkipped != 1 {
		t.Fatalf("aggregate = %+v, want one skipped test from full discovery", aggregate)
	}
}

func TestTestPlanner_PreparePlanningData_UsesCompletedFullDiscoveryWhenNoTIASkippableTests(t *testing.T) {
	ctx := context.Background()
	environment.ResetCITags()
	t.Cleanup(environment.ResetCITags)

	mockFramework := &MockFramework{
		FrameworkName:    "rspec",
		TestPatternValue: "spec/**/*_spec.rb",
		TestFiles:        []string{"spec/fast_discovery_spec.rb"},
		Tests: []testoptimization.Test{
			{Module: "rspec", Suite: "FullDiscoverySuite", Name: "test1", SuiteSourceFile: "spec/full_discovery_spec.rb"},
		},
	}
	mockPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags:         map[string]string{"platform": "ruby"},
		Framework:    mockFramework,
	}
	mockOptimizationClient := &MockTestOptimizationClient{
		Settings:   testOptimizationSettings(true, true, false),
		Skippables: testSkippables(map[string]bool{}),
	}

	runner := NewWithDependencies(
		mockPlatform, mockPlatform.Framework,
		mockOptimizationClient,
		newDefaultMockCIProviderDetector(),
	)

	if err := runner.PreparePlanningData(ctx); err != nil {
		t.Fatalf("PreparePlanningData() should not return error, got: %v", err)
	}

	if _, ok := runner.testFiles["spec/full_discovery_spec.rb"]; !ok {
		t.Errorf("Expected completed full discovery result to be planned when no tests are skippable, got %v", runner.testFiles)
	}
	if _, ok := runner.testFiles["spec/fast_discovery_spec.rb"]; ok {
		t.Errorf("Expected completed full discovery to ignore fast-discovered-only files, got %v", runner.testFiles)
	}
	if aggregate := runner.suiteAggregates[testSuiteKey{Module: "rspec", Suite: "FullDiscoverySuite"}]; aggregate.NumTests != 1 {
		t.Errorf("Expected completed full discovery suite aggregate, got %+v", runner.suiteAggregates)
	}
}

func TestTestPlanner_PreparePlanningData_EmptyDurationsContinues(t *testing.T) {
	ctx := context.Background()
	environment.ResetCITags()
	t.Cleanup(environment.ResetCITags)

	mockFramework := &MockFramework{
		FrameworkName: "rspec",
		Tests: []testoptimization.Test{
			{Suite: "Suite", Name: "test1", Parameters: "", SuiteSourceFile: "spec/file1_test.rb"},
		},
	}
	mockPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags: map[string]string{
			constants.GitRepositoryURL: "github.com/DataDog/ddtest",
		},
		Framework: mockFramework,
	}
	mockOptimizationClient := &MockTestOptimizationClient{}

	runner := NewWithDependencies(mockPlatform, mockPlatform.Framework, mockOptimizationClient, newDefaultMockCIProviderDetector())

	err := runner.PreparePlanningData(ctx)
	if err != nil {
		t.Fatalf("PreparePlanningData() should not fail with empty durations, got: %v", err)
	}

	if !mockOptimizationClient.DurationsCalled {
		t.Error("PreparePlanningData() should fetch test suite durations")
	}

	if len(runner.testSuiteDurations) != 0 {
		t.Errorf("Expected empty in-memory test suite durations on empty response, got %v", runner.testSuiteDurations)
	}
	report := runner.newPlanReportData(splitScore{})
	if !report.TestSuiteDurations.Available ||
		report.TestSuiteDurations.Modules != 0 ||
		report.TestSuiteDurations.Suites != 0 {
		t.Errorf("Expected plan report to summarize empty durations response, got %+v", report.TestSuiteDurations)
	}
}

func TestTestPlanner_PreparePlanningData_NonEmptyDurationsUsesP50ForMatchingSuites(t *testing.T) {
	ctx := context.Background()
	environment.ResetCITags()
	t.Cleanup(environment.ResetCITags)

	mockFramework := &MockFramework{
		FrameworkName: "rspec",
		TestFiles:     []string{"spec/file1_test.rb", "spec/file2_test.rb"},
		Tests: []testoptimization.Test{
			{Module: "rspec", Suite: "Suite1", Name: "test1", Parameters: "", SuiteSourceFile: "spec/file1_test.rb"},
			{Module: "rspec", Suite: "Suite1", Name: "test2", Parameters: "", SuiteSourceFile: "spec/file1_test.rb"},
			{Module: "rspec", Suite: "Suite2", Name: "test3", Parameters: "", SuiteSourceFile: "spec/file2_test.rb"},
		},
	}
	mockPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags: map[string]string{
			constants.GitRepositoryURL: "github.com/DataDog/ddtest",
		},
		Framework: mockFramework,
	}
	mockOptimizationClient := &MockTestOptimizationClient{
		Durations: map[string]map[string]api.TestSuiteDurationInfo{
			"rspec": {
				"Suite1": {
					SourceFile: "spec/file1_test.rb",
					Duration:   api.DurationPercentiles{P50: "10000000", P90: "20000000"},
				},
				"Suite2": {
					SourceFile: "spec/file2_test.rb",
					Duration:   api.DurationPercentiles{P50: "30000000", P90: "40000000"},
				},
			},
		},
	}

	runner := NewWithDependencies(mockPlatform, mockPlatform.Framework, mockOptimizationClient, newDefaultMockCIProviderDetector())

	err := runner.PreparePlanningData(ctx)
	if err != nil {
		t.Fatalf("PreparePlanningData() should not fail with durations data, got: %v", err)
	}

	if len(runner.testSuiteDurations) != 1 {
		t.Fatalf("Expected stored durations data, got %v", runner.testSuiteDurations)
	}
	report := runner.newPlanReportData(splitScore{})
	if !report.TestSuiteDurations.Available ||
		report.TestSuiteDurations.Modules != 1 ||
		report.TestSuiteDurations.Suites != 2 {
		t.Errorf("Expected plan report to summarize fetched durations, got %+v", report.TestSuiteDurations)
	}

	if _, ok := runner.testFiles["spec/file1_test.rb"]; !ok {
		t.Error("Expected file1 in test files")
	}
	if _, ok := runner.testFiles["spec/file2_test.rb"]; !ok {
		t.Error("Expected file2 in test files")
	}

	if weight, ok := runner.testFileWeight("spec/file1_test.rb"); !ok || weight != 10 {
		t.Errorf("Expected file1 weight to use backend p50 converted to 10ms, got weight=%d ok=%t", weight, ok)
	}
	if weight, ok := runner.testFileWeight("spec/file2_test.rb"); !ok || weight != 30 {
		t.Errorf("Expected file2 weight to use backend p50 converted to 30ms, got weight=%d ok=%t", weight, ok)
	}
}

func TestTestPlanner_PreparePlanningData_SkippablePercentageUsesDurations(t *testing.T) {
	ctx := context.Background()
	environment.ResetCITags()
	t.Cleanup(environment.ResetCITags)

	mockFramework := &MockFramework{
		FrameworkName: "rspec",
		TestFiles:     []string{"spec/slow_spec.rb", "spec/fast_spec.rb"},
		Tests: []testoptimization.Test{
			{Module: "rspec", Suite: "SlowSuite", Name: "test1", SuiteSourceFile: "spec/slow_spec.rb"},
			{Module: "rspec", Suite: "SlowSuite", Name: "test2", SuiteSourceFile: "spec/slow_spec.rb"},
			{Module: "rspec", Suite: "FastSuite", Name: "test1", SuiteSourceFile: "spec/fast_spec.rb"},
			{Module: "rspec", Suite: "FastSuite", Name: "test2", SuiteSourceFile: "spec/fast_spec.rb"},
		},
	}
	mockPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags: map[string]string{
			constants.GitRepositoryURL: "github.com/DataDog/ddtest",
		},
		Framework: mockFramework,
	}
	skippedTest := mockFramework.Tests[0]
	mockOptimizationClient := &MockTestOptimizationClient{
		Settings:   testOptimizationSettings(true, true, false),
		Skippables: testSkippables(map[string]bool{skippedTest.DatadogTestId(): true}),
		Durations: map[string]map[string]api.TestSuiteDurationInfo{
			"rspec": {
				"SlowSuite": {
					SourceFile: "spec/slow_spec.rb",
					Duration:   api.DurationPercentiles{P50: "8000000000"},
				},
				"FastSuite": {
					SourceFile: "spec/fast_spec.rb",
					Duration:   api.DurationPercentiles{P50: "2000000000"},
				},
			},
		},
	}

	runner := NewWithDependencies(mockPlatform, mockPlatform.Framework, mockOptimizationClient, newDefaultMockCIProviderDetector())

	err := runner.PreparePlanningData(ctx)
	if err != nil {
		t.Fatalf("PreparePlanningData() should not fail, got: %v", err)
	}

	expectedPercentage := 40.0
	if runner.skippablePercentage != expectedPercentage {
		t.Errorf("Expected skippable percentage to use saved time %.2f, got %.2f", expectedPercentage, runner.skippablePercentage)
	}
}

func TestTestPlanner_TestFileWeight_CountFallbackForMissingSuiteDuration(t *testing.T) {
	runner := NewWithDependencies(nil, nil, &MockTestOptimizationClient{}, newDefaultMockCIProviderDetector())
	runner.testFiles = map[string]struct{}{
		"spec/file1_test.rb":   {},
		"spec/file2_test.rb":   {},
		"spec/unknown_test.rb": {},
	}
	runner.suiteAggregates = map[testSuiteKey]testSuiteAggregate{
		{Module: "rspec", Suite: "Suite1"}: {
			Module:     "rspec",
			Suite:      "Suite1",
			SourceFile: "spec/file1_test.rb",
			NumTests:   2,
		},
		{Module: "rspec", Suite: "Suite2"}: {
			Module:     "rspec",
			Suite:      "Suite2",
			SourceFile: "spec/file2_test.rb",
			NumTests:   3,
		},
	}

	runner.testSuiteDurations = map[string]map[string]api.TestSuiteDurationInfo{
		"rspec": {
			"Suite1": {
				SourceFile: "spec/file1_test.rb",
				Duration:   api.DurationPercentiles{P50: "11000000", P90: "22000000"},
			},
		},
	}

	runner.estimateDiscoveredSuiteDurations()
	runner.suitesBySourceFile = indexSuitesBySourceFile(runner.suiteAggregates)

	if weight, ok := runner.testFileWeight("spec/file1_test.rb"); !ok || weight != 11 {
		t.Errorf("Expected Suite1 file weight to use p50 converted to 11ms, got weight=%d ok=%t", weight, ok)
	}

	expectedSuite2Weight := 3 * int(time.Second/time.Millisecond)
	if weight, ok := runner.testFileWeight("spec/file2_test.rb"); !ok || weight != expectedSuite2Weight {
		t.Errorf("Expected Suite2 file weight to use count fallback %d, got weight=%d ok=%t", expectedSuite2Weight, weight, ok)
	}

	if weight, ok := runner.testFileWeight("spec/unknown_test.rb"); !ok || weight != int(time.Second/time.Millisecond) {
		t.Errorf("Expected unknown file weight to use default 1 second, got weight=%d ok=%t", weight, ok)
	}

	runner.calculateFileWeights()
	if source := runner.testFileDurationSources["spec/file1_test.rb"]; source != testFileDurationSourceKnown {
		t.Errorf("Expected Suite1 file duration source to be known, got %q", source)
	}
	if source := runner.testFileDurationSources["spec/file2_test.rb"]; source != testFileDurationSourceDefault {
		t.Errorf("Expected Suite2 file duration source to be default, got %q", source)
	}
	if source := runner.testFileDurationSources["spec/unknown_test.rb"]; source != testFileDurationSourceDefault {
		t.Errorf("Expected unknown file duration source to be default, got %q", source)
	}
}

func TestTestPlanner_TestFileWeight_InvalidP50FallsBackForFullDiscoveryAggregate(t *testing.T) {
	runner := NewWithDependencies(nil, nil, &MockTestOptimizationClient{}, newDefaultMockCIProviderDetector())
	runner.testFiles = map[string]struct{}{
		"spec/file1_test.rb": {},
	}
	runner.suiteAggregates = map[testSuiteKey]testSuiteAggregate{
		{Module: "rspec", Suite: "Suite1"}: {
			Module:          "rspec",
			Suite:           "Suite1",
			SourceFile:      "spec/file1_test.rb",
			NumTests:        3,
			NumTestsSkipped: 1,
		},
	}

	runner.testSuiteDurations = map[string]map[string]api.TestSuiteDurationInfo{
		"rspec": {
			"Suite1": {
				SourceFile: "spec/file1_test.rb",
				Duration:   api.DurationPercentiles{P50: "not-a-number"},
			},
		},
	}

	runner.estimateDiscoveredSuiteDurations()
	runner.suitesBySourceFile = indexSuitesBySourceFile(runner.suiteAggregates)

	aggregate := runner.suiteAggregates[testSuiteKey{Module: "rspec", Suite: "Suite1"}]
	expectedTotalDuration := 3 * float64(time.Second)
	if aggregate.TotalDuration != expectedTotalDuration {
		t.Errorf("Expected invalid p50 to keep count-based total duration %.0f, got %.0f", expectedTotalDuration, aggregate.TotalDuration)
	}

	expectedEstimatedDuration := 2 * int(time.Second/time.Millisecond)
	if weight, ok := runner.testFileWeight("spec/file1_test.rb"); !ok || weight != expectedEstimatedDuration {
		t.Errorf("Expected invalid p50 to use runnable count fallback %d, got weight=%d ok=%t", expectedEstimatedDuration, weight, ok)
	}
}

func TestTestPlanner_TestFileWeight_ZeroP50FallsBackForFullDiscoveryAggregate(t *testing.T) {
	runner := NewWithDependencies(nil, nil, &MockTestOptimizationClient{}, newDefaultMockCIProviderDetector())
	runner.testFiles = map[string]struct{}{
		"spec/file1_test.rb": {},
	}
	runner.suiteAggregates = map[testSuiteKey]testSuiteAggregate{
		{Module: "rspec", Suite: "Suite1"}: {
			Module:          "rspec",
			Suite:           "Suite1",
			SourceFile:      "spec/file1_test.rb",
			NumTests:        3,
			NumTestsSkipped: 1,
		},
	}

	runner.testSuiteDurations = map[string]map[string]api.TestSuiteDurationInfo{
		"rspec": {
			"Suite1": {
				SourceFile: "spec/file1_test.rb",
				Duration:   api.DurationPercentiles{P50: "0"},
			},
		},
	}

	runner.estimateDiscoveredSuiteDurations()
	runner.suitesBySourceFile = indexSuitesBySourceFile(runner.suiteAggregates)

	aggregate := runner.suiteAggregates[testSuiteKey{Module: "rspec", Suite: "Suite1"}]
	expectedTotalDuration := 3 * float64(time.Second)
	if aggregate.TotalDuration != expectedTotalDuration {
		t.Errorf("Expected zero p50 to keep count-based total duration %.0f, got %.0f", expectedTotalDuration, aggregate.TotalDuration)
	}

	expectedEstimatedDuration := 2 * int(time.Second/time.Millisecond)
	if weight, ok := runner.testFileWeight("spec/file1_test.rb"); !ok || weight != expectedEstimatedDuration {
		t.Errorf("Expected zero p50 to use runnable count fallback %d, got weight=%d ok=%t", expectedEstimatedDuration, weight, ok)
	}
}

func TestTestPlanner_TestFileWeight_SubMillisecondP50MinimumWeight(t *testing.T) {
	runner := NewWithDependencies(nil, nil, &MockTestOptimizationClient{}, newDefaultMockCIProviderDetector())
	runner.testFiles = map[string]struct{}{
		"spec/fast_test.rb": {},
	}
	runner.suiteAggregates = map[testSuiteKey]testSuiteAggregate{
		{Module: "rspec", Suite: "FastSuite"}: {
			Module:     "rspec",
			Suite:      "FastSuite",
			SourceFile: "spec/fast_test.rb",
			NumTests:   1,
		},
	}

	runner.testSuiteDurations = map[string]map[string]api.TestSuiteDurationInfo{
		"rspec": {
			"FastSuite": {
				SourceFile: "spec/fast_test.rb",
				Duration:   api.DurationPercentiles{P50: "500000"},
			},
		},
	}

	runner.estimateDiscoveredSuiteDurations()
	runner.suitesBySourceFile = indexSuitesBySourceFile(runner.suiteAggregates)

	if weight, ok := runner.testFileWeight("spec/fast_test.rb"); !ok || weight != 1 {
		t.Errorf("Expected sub-millisecond p50 to use minimum weight 1, got weight=%d ok=%t", weight, ok)
	}
}

func TestTestPlanner_TestFileWeight_SkipsFullySkippedSuites(t *testing.T) {
	runner := NewWithDependencies(nil, nil, &MockTestOptimizationClient{}, newDefaultMockCIProviderDetector())
	runner.testFiles = map[string]struct{}{
		"spec/skipped_test.rb": {},
	}
	runner.suiteAggregates = map[testSuiteKey]testSuiteAggregate{
		{Module: "rspec", Suite: "SkippedSuite"}: {
			Module:            "rspec",
			Suite:             "SkippedSuite",
			SourceFile:        "spec/skipped_test.rb",
			EstimatedDuration: float64(time.Second),
			NumTests:          2,
			NumTestsSkipped:   2,
		},
	}
	runner.suitesBySourceFile = indexSuitesBySourceFile(runner.suiteAggregates)

	if _, ok := runner.suitesBySourceFile["spec/skipped_test.rb"]; !ok {
		t.Fatal("Expected fully skipped suite to be indexed by source file")
	}

	if weight, ok := runner.testFileWeight("spec/skipped_test.rb"); ok || weight != 0 {
		t.Errorf("Expected fully skipped suite file to have no weight, got weight=%d ok=%t", weight, ok)
	}

	if weightedFiles := runner.calculateFileWeights(); len(weightedFiles) != 0 {
		t.Errorf("Expected fully skipped suite file to be omitted from weighted files, got %v", weightedFiles)
	}
}

func TestCalculateSavedTimePercentage_IgnoresInvalidDurationAggregates(t *testing.T) {
	suiteAggregates := map[testSuiteKey]testSuiteAggregate{
		{Module: "rspec", Suite: "ZeroTests"}: {
			TotalDuration:     10,
			EstimatedDuration: 5,
			NumTests:          0,
		},
		{Module: "rspec", Suite: "ZeroDuration"}: {
			TotalDuration:     0,
			EstimatedDuration: 0,
			NumTests:          1,
		},
		{Module: "rspec", Suite: "NegativeDuration"}: {
			TotalDuration:     -10,
			EstimatedDuration: 0,
			NumTests:          1,
		},
	}

	if percentage := calculateSavedTimePercentage(suiteAggregates); percentage != 0.0 {
		t.Errorf("Expected invalid duration aggregates to produce 0 saved time percentage, got %.2f", percentage)
	}
}

func TestIndexSuitesBySourceFile_IgnoresEmptySourceFile(t *testing.T) {
	suiteAggregates := map[testSuiteKey]testSuiteAggregate{
		{Module: "rspec", Suite: "MissingSource"}: {
			Module: "rspec",
			Suite:  "MissingSource",
		},
		{Module: "rspec", Suite: "WithSource"}: {
			Module:     "rspec",
			Suite:      "WithSource",
			SourceFile: "spec/with_source_spec.rb",
		},
	}

	suitesBySourceFile := indexSuitesBySourceFile(suiteAggregates)

	if _, ok := suitesBySourceFile[""]; ok {
		t.Error("Expected empty source file to be ignored")
	}
	if got := suitesBySourceFile["spec/with_source_spec.rb"]; len(got) != 1 || got[0] != (testSuiteKey{Module: "rspec", Suite: "WithSource"}) {
		t.Errorf("Expected only suite with source file to be indexed, got %v", suitesBySourceFile)
	}
}

func TestTestPlanner_PreparePlanningData_FastDiscoveryUsesBackendDurations(t *testing.T) {
	t.Chdir(t.TempDir())
	ctx := context.Background()
	environment.ResetCITags()
	t.Cleanup(environment.ResetCITags)

	mockFramework := &MockFramework{
		FrameworkName:    "rspec",
		TestFiles:        []string{"spec/backend_only_spec.rb"},
		DiscoverTestsErr: errors.New("full discovery failed"),
	}
	mockPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags: map[string]string{
			constants.GitRepositoryURL: "github.com/DataDog/ddtest",
		},
		Framework: mockFramework,
	}
	mockOptimizationClient := &MockTestOptimizationClient{
		Durations: map[string]map[string]api.TestSuiteDurationInfo{
			"rspec": {
				"BackendOnlySuite": {
					SourceFile: "spec/backend_only_spec.rb",
					Duration:   api.DurationPercentiles{P50: "42000000", P90: "84000000"},
				},
			},
		},
	}

	runner := NewWithDependencies(mockPlatform, mockPlatform.Framework, mockOptimizationClient, newDefaultMockCIProviderDetector())

	err := runner.PreparePlanningData(ctx)
	if err != nil {
		t.Fatalf("PreparePlanningData() should not fail when full discovery fails but fast discovery succeeds, got: %v", err)
	}

	if weight, ok := runner.testFileWeight("spec/backend_only_spec.rb"); !ok || weight != 42 {
		t.Errorf("Expected fast-discovery file to use backend p50 converted to 42ms, got weight=%d ok=%t", weight, ok)
	}
}

func TestTestPlanner_PreparePlanningData_StrictDiscoveryFailsWhenFullDiscoveryFails(t *testing.T) {
	t.Chdir(t.TempDir())
	setPlannerStrictDiscovery(t, true)
	ctx := context.Background()
	environment.ResetCITags()
	t.Cleanup(environment.ResetCITags)

	mockFramework := &MockFramework{
		FrameworkName:    "rspec",
		TestFiles:        []string{"spec/local_spec.rb"},
		DiscoverTestsErr: errors.New("duplicate shared_context name"),
	}
	mockPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags:         map[string]string{"platform": "ruby"},
		Framework:    mockFramework,
	}
	runner := NewWithDependencies(
		mockPlatform, mockPlatform.Framework,
		&MockTestOptimizationClient{},
		newDefaultMockCIProviderDetector(),
	)
	telemetryClient := newPlannerTelemetryClient()
	runner.telemetryClient = telemetryClient

	err := runner.PreparePlanningData(ctx)
	if err == nil {
		t.Fatal("PreparePlanningData() should fail when strict discovery is enabled and full discovery fails")
	}
	if !strings.Contains(err.Error(), "full test discovery failed") {
		t.Fatalf("PreparePlanningData() error = %v, want full discovery failure", err)
	}
	if !strings.Contains(err.Error(), "duplicate shared_context name") {
		t.Fatalf("PreparePlanningData() error = %v, want original discovery error", err)
	}
	assertPlannerErrorCode(t, err, errcode.PlanFullTestDiscoveryFailed)
	discoveryTags := []string{"discovery_mode:full", "success:false", "platform:ruby", "framework:rspec"}
	if !telemetryClient.has("ddtest.test_discovery.duration_ms", discoveryTags...) ||
		!telemetryClient.has("ddtest.test_discovery.tests", discoveryTags...) {
		t.Fatal("expected failed full discovery telemetry")
	}
}

func TestTestPlanner_PreparePlanningData_StrictDiscoveryDoesNotFailWhenFullDiscoveryIsCancelled(t *testing.T) {
	t.Chdir(t.TempDir())
	setPlannerStrictDiscovery(t, true)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	environment.ResetCITags()
	t.Cleanup(environment.ResetCITags)

	mockFramework := &longRunningDiscoveryFramework{
		MockFramework: MockFramework{
			FrameworkName: "rspec",
			TestFiles:     []string{"spec/local_spec.rb"},
		},
	}
	mockPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags:         map[string]string{"platform": "ruby"},
		Framework:    mockFramework,
	}
	mockOptimizationClient := &MockTestOptimizationClient{
		Settings:   testOptimizationSettings(true, true, false),
		Skippables: testSkippables(map[string]bool{}),
	}
	runner := NewWithDependencies(
		mockPlatform, mockPlatform.Framework,
		mockOptimizationClient,
		newDefaultMockCIProviderDetector(),
	)

	if err := runner.PreparePlanningData(ctx); err != nil {
		t.Fatalf("PreparePlanningData() should not fail when strict discovery is enabled and full discovery is cancelled, got: %v", err)
	}
	if _, ok := runner.testFiles["spec/local_spec.rb"]; !ok {
		t.Fatalf("expected fast-discovered file after cancelled full discovery, got %v", runner.testFiles)
	}
}

func TestTestPlanner_PreparePlanningData_FastDiscoverySumsBackendDurationsPerSourceFile(t *testing.T) {
	t.Chdir(t.TempDir())
	ctx := context.Background()
	environment.ResetCITags()
	t.Cleanup(environment.ResetCITags)

	mockFramework := &MockFramework{
		FrameworkName:    "rspec",
		TestFiles:        []string{"spec/backend_only_spec.rb"},
		DiscoverTestsErr: errors.New("full discovery failed"),
	}
	mockPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags: map[string]string{
			constants.GitRepositoryURL: "github.com/DataDog/ddtest",
		},
		Framework: mockFramework,
	}
	mockOptimizationClient := &MockTestOptimizationClient{
		Durations: map[string]map[string]api.TestSuiteDurationInfo{
			"rspec": {
				"BackendOnlySuite": {
					SourceFile: "spec/backend_only_spec.rb",
					Duration:   api.DurationPercentiles{P50: "42000000"},
				},
				"DuplicateBackendOnlySuite": {
					SourceFile: "spec/backend_only_spec.rb",
					Duration:   api.DurationPercentiles{P50: "84000000"},
				},
			},
		},
	}

	runner := NewWithDependencies(mockPlatform, mockPlatform.Framework, mockOptimizationClient, newDefaultMockCIProviderDetector())

	err := runner.PreparePlanningData(ctx)
	if err != nil {
		t.Fatalf("PreparePlanningData() should not fail when full discovery fails but fast discovery succeeds, got: %v", err)
	}

	if len(runner.suiteAggregates) != 2 {
		t.Fatalf("Expected both backend suite aggregates, got %v", runner.suiteAggregates)
	}
	if weight := runner.testFileWeights["spec/backend_only_spec.rb"]; weight != 126 {
		t.Fatalf("Expected summed 126ms file weight, got %d", weight)
	}
}

func TestTestPlanner_PreparePlanningData_PreservesZeroBackendDurationSuiteForFastDiscovery(t *testing.T) {
	t.Chdir(t.TempDir())
	ctx := context.Background()
	environment.ResetCITags()
	t.Cleanup(environment.ResetCITags)

	mockFramework := &MockFramework{
		FrameworkName:    "rspec",
		TestFiles:        []string{"spec/backend_only_spec.rb"},
		DiscoverTestsErr: errors.New("full discovery failed"),
	}
	mockPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags: map[string]string{
			constants.GitRepositoryURL: "github.com/DataDog/ddtest",
		},
		Framework: mockFramework,
	}
	mockOptimizationClient := &MockTestOptimizationClient{
		Durations: map[string]map[string]api.TestSuiteDurationInfo{
			"rspec": {
				"BrokenZeroDurationSuite": {
					SourceFile: "spec/backend_only_spec.rb",
					Duration:   api.DurationPercentiles{P50: "0", P90: "0"},
				},
			},
		},
	}

	runner := NewWithDependencies(mockPlatform, mockPlatform.Framework, mockOptimizationClient, newDefaultMockCIProviderDetector())

	err := runner.PreparePlanningData(ctx)
	if err != nil {
		t.Fatalf("PreparePlanningData() should not fail when full discovery fails but fast discovery succeeds, got: %v", err)
	}

	if len(runner.suiteAggregates) != 1 {
		t.Errorf("Expected zero-duration suite identity to be retained, got aggregates: %v", runner.suiteAggregates)
	}

	if weight, ok := runner.testFileWeight("spec/backend_only_spec.rb"); !ok || weight != constants.DefaultTestFileWeight {
		t.Errorf("Expected fast-discovery file with broken backend duration to use default weight, got weight=%d ok=%t", weight, ok)
	}
}

func TestTestPlanner_PreparePlanningData_BackendDurationSubdirMatchesFastDiscovery(t *testing.T) {
	ctx := context.Background()
	environment.ResetCITags()
	t.Cleanup(environment.ResetCITags)

	repoRoot := t.TempDir()
	initGitRepo(t, repoRoot)
	coreDir := filepath.Join(repoRoot, "core")
	_ = os.MkdirAll(filepath.Join(coreDir, "spec", "models"), 0755)

	oldWd, _ := os.Getwd()
	defer func() { _ = os.Chdir(oldWd) }()
	_ = os.Chdir(coreDir)
	ciUtils.ResetCwdSubdirPrefixForTesting()
	t.Cleanup(ciUtils.ResetCwdSubdirPrefixForTesting)

	mockFramework := &MockFramework{
		FrameworkName:    "rspec",
		TestFiles:        []string{"spec/models/order_spec.rb"},
		DiscoverTestsErr: errors.New("full discovery failed"),
	}
	mockPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags: map[string]string{
			constants.GitRepositoryURL: repoRoot,
		},
		Framework: mockFramework,
	}
	mockOptimizationClient := &MockTestOptimizationClient{
		Durations: map[string]map[string]api.TestSuiteDurationInfo{
			"rspec": {
				"OrderSuite": {
					SourceFile: "core/spec/models/order_spec.rb",
					Duration:   api.DurationPercentiles{P50: "55000000", P90: "110000000"},
				},
			},
		},
	}
	environment.AddCITagsMap(map[string]string{constants.GitRepositoryURL: repoRoot})

	runner := NewWithDependencies(mockPlatform, mockPlatform.Framework, mockOptimizationClient, newDefaultMockCIProviderDetector())

	err := runner.PreparePlanningData(ctx)
	if err != nil {
		t.Fatalf("PreparePlanningData() should not fail, got: %v", err)
	}
	if !mockOptimizationClient.DurationsCalled {
		t.Fatal("Expected optimization client to fetch test suite durations")
	}

	if weight, ok := runner.testFileWeight("spec/models/order_spec.rb"); !ok || weight != 55 {
		t.Errorf("Expected subdir fast-discovery file to use backend p50 converted to 55ms, got weight=%d ok=%t", weight, ok)
	}

	if got := runner.testSuiteDurations["rspec"]["OrderSuite"].SourceFile; got != "core/spec/models/order_spec.rb" {
		t.Errorf("Expected raw backend source file to remain git-root-relative, got %q", got)
	}
}

func TestTestPlanner_PreparePlanningData_IgnoresBackendDurationsForUndiscoveredFiles(t *testing.T) {
	t.Chdir(t.TempDir())
	ctx := context.Background()
	environment.ResetCITags()
	t.Cleanup(environment.ResetCITags)

	mockFramework := &MockFramework{
		FrameworkName:    "rspec",
		TestFiles:        []string{"spec/discovered_spec.rb"},
		DiscoverTestsErr: errors.New("full discovery failed"),
	}
	mockPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags: map[string]string{
			constants.GitRepositoryURL: "github.com/DataDog/ddtest",
		},
		Framework: mockFramework,
	}
	mockOptimizationClient := &MockTestOptimizationClient{
		Durations: map[string]map[string]api.TestSuiteDurationInfo{
			"rspec": {
				"StaleSuite": {
					SourceFile: "spec/stale_spec.rb",
					Duration:   api.DurationPercentiles{P50: "99000000", P90: "198000000"},
				},
			},
		},
	}

	runner := NewWithDependencies(mockPlatform, mockPlatform.Framework, mockOptimizationClient, newDefaultMockCIProviderDetector())

	err := runner.PreparePlanningData(ctx)
	if err != nil {
		t.Fatalf("PreparePlanningData() should not fail, got: %v", err)
	}

	if len(runner.suiteAggregates) != 0 {
		t.Errorf("Expected stale backend suite to be ignored, got aggregates: %v", runner.suiteAggregates)
	}

	if weight, ok := runner.testFileWeight("spec/discovered_spec.rb"); !ok || weight != int(time.Second/time.Millisecond) {
		t.Errorf("Expected discovered file without backend aggregate to use default 1 second, got weight=%d ok=%t", weight, ok)
	}
}

func TestTestPlanner_PreparePlanningData_FullDiscoveryIgnoresFastOnlyFiles(t *testing.T) {
	t.Chdir(t.TempDir())
	ctx := context.Background()
	environment.ResetCITags()
	t.Cleanup(environment.ResetCITags)

	mockFramework := &MockFramework{
		FrameworkName: "rspec",
		TestFiles:     []string{"spec/discovered_spec.rb", "spec/fast_only_spec.rb"},
		Tests: []testoptimization.Test{
			{
				Module:          "rspec",
				Suite:           "DiscoveredSuite",
				Name:            "test1",
				SuiteSourceFile: "spec/discovered_spec.rb",
			},
		},
	}
	mockPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags: map[string]string{
			constants.GitRepositoryURL: "github.com/DataDog/ddtest",
		},
		Framework: mockFramework,
	}

	runner := NewWithDependencies(mockPlatform, mockPlatform.Framework, testOptimizationClientRequiringFullDiscovery(), newDefaultMockCIProviderDetector())

	err := runner.PreparePlanningData(ctx)
	if err != nil {
		t.Fatalf("PreparePlanningData() should not fail, got: %v", err)
	}

	if _, ok := runner.testFiles["spec/discovered_spec.rb"]; !ok {
		t.Fatalf("Expected full-discovered file to be planned, got %v", runner.testFiles)
	}
	if _, ok := runner.testFiles["spec/fast_only_spec.rb"]; ok {
		t.Errorf("Expected fast-only file to be ignored after successful full discovery, got %v", runner.testFiles)
	}
	if _, ok := runner.testFileWeights["spec/fast_only_spec.rb"]; ok {
		t.Errorf("Expected fast-only file not to have a weight, got %v", runner.testFileWeights)
	}
	if _, ok := runner.testFileDurationSources["spec/fast_only_spec.rb"]; ok {
		t.Errorf("Expected fast-only file not to have a duration source, got %v", runner.testFileDurationSources)
	}
}

func TestTestPlanner_PreparePlanningData_FullDiscoveryDoesNotReintroduceFastOnlyBackendSuite(t *testing.T) {
	t.Chdir(t.TempDir())
	ctx := context.Background()
	environment.ResetCITags()
	t.Cleanup(environment.ResetCITags)
	environment.AddCITagsMap(map[string]string{constants.GitRepositoryURL: "github.com/DataDog/ddtest"})

	mockFramework := &MockFramework{
		FrameworkName: "rspec",
		TestFiles:     []string{"spec/discovered_spec.rb", "spec/fast_only_spec.rb"},
		Tests: []testoptimization.Test{
			{
				Module:          "rspec",
				Suite:           "DiscoveredSuite",
				Name:            "test1",
				SuiteSourceFile: "spec/discovered_spec.rb",
			},
		},
	}
	mockPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags: map[string]string{
			constants.GitRepositoryURL: "github.com/DataDog/ddtest",
		},
		Framework: mockFramework,
	}
	mockOptimizationClient := testOptimizationClientRequiringFullDiscovery()
	mockOptimizationClient.Durations = map[string]map[string]api.TestSuiteDurationInfo{
		"rspec": {
			"FastOnlySuite": {
				SourceFile: "spec/fast_only_spec.rb",
				Duration:   api.DurationPercentiles{P50: "42000000", P90: "84000000"},
			},
		},
	}

	runner := NewWithDependencies(mockPlatform, mockPlatform.Framework, mockOptimizationClient, newDefaultMockCIProviderDetector())

	err := runner.PreparePlanningData(ctx)
	if err != nil {
		t.Fatalf("PreparePlanningData() should not fail, got: %v", err)
	}
	if !mockOptimizationClient.DurationsCalled {
		t.Fatal("Expected optimization client to fetch test suite durations")
	}

	if _, ok := runner.suiteAggregates[testSuiteKey{Module: "rspec", Suite: "FastOnlySuite"}]; ok {
		t.Errorf("Expected backend suite for fast-only file not to be added, got aggregates %v", runner.suiteAggregates)
	}
	if _, ok := runner.testFiles["spec/fast_only_spec.rb"]; ok {
		t.Errorf("Expected fast-only file not to be planned despite backend duration, got %v", runner.testFiles)
	}
	if _, ok := runner.testFileWeights["spec/fast_only_spec.rb"]; ok {
		t.Errorf("Expected fast-only file not to be runnable despite backend duration, got %v", runner.testFileWeights)
	}
}

func TestTestPlanner_PreparePlanningData_FastDiscoveryDoesNotRunStaleBackendFilesWhenSkippingDisabled(t *testing.T) {
	t.Chdir(t.TempDir())
	ctx := context.Background()
	environment.ResetCITags()
	t.Cleanup(environment.ResetCITags)

	mockFramework := &MockFramework{
		FrameworkName:    "rspec",
		TestFiles:        []string{"spec/local_spec.rb"},
		DiscoverTestsErr: errors.New("full discovery cancelled because test skipping is disabled"),
	}
	mockPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags: map[string]string{
			constants.GitRepositoryURL: "github.com/DataDog/ddtest",
		},
		Framework: mockFramework,
	}
	mockOptimizationClient := &MockTestOptimizationClient{
		Settings: &api.SettingsResponseData{
			ItrEnabled:    true,
			TestsSkipping: false,
		},
		Durations: map[string]map[string]api.TestSuiteDurationInfo{
			"rspec": {
				"LocalSuite": {
					SourceFile: "spec/local_spec.rb",
					Duration:   api.DurationPercentiles{P50: "11000000"},
				},
				"DeletedSuite": {
					SourceFile: "spec/deleted_spec.rb",
					Duration:   api.DurationPercentiles{P50: "99000000"},
				},
			},
		},
	}

	runner := NewWithDependencies(mockPlatform, mockPlatform.Framework, mockOptimizationClient, newDefaultMockCIProviderDetector())

	err := runner.PreparePlanningData(ctx)
	if err != nil {
		t.Fatalf("PreparePlanningData() should not fail, got: %v", err)
	}

	weightedFiles := runner.calculateFileWeights()
	if len(weightedFiles) != 1 {
		t.Fatalf("Expected only local fast-discovery file to be runnable, got %v", weightedFiles)
	}
	if _, ok := weightedFiles["spec/local_spec.rb"]; !ok {
		t.Errorf("Expected local fast-discovery file to be runnable, got %v", weightedFiles)
	}
	if _, ok := weightedFiles["spec/deleted_spec.rb"]; ok {
		t.Errorf("Expected stale backend file not to be runnable, got %v", weightedFiles)
	}
	if _, ok := runner.suiteAggregates[testSuiteKey{Module: "rspec", Suite: "DeletedSuite"}]; ok {
		t.Errorf("Expected stale backend suite not to be added, got aggregates %v", runner.suiteAggregates)
	}
}

func TestTestPlanner_PreparePlanningData_BackendDoesNotReintroduceFullySkippedSuite(t *testing.T) {
	t.Chdir(t.TempDir())
	ctx := context.Background()
	environment.ResetCITags()
	t.Cleanup(environment.ResetCITags)

	skippedTest := testoptimization.Test{
		Module:          "rspec",
		Suite:           "SkippedSuite",
		Name:            "test1",
		SuiteSourceFile: "spec/skipped_spec.rb",
	}
	mockFramework := &MockFramework{
		FrameworkName: "rspec",
		TestFiles:     []string{"spec/skipped_spec.rb"},
		Tests:         []testoptimization.Test{skippedTest},
	}
	mockPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags: map[string]string{
			constants.GitRepositoryURL: "github.com/DataDog/ddtest",
		},
		Framework: mockFramework,
	}
	mockOptimizationClient := &MockTestOptimizationClient{
		Settings:   testOptimizationSettings(true, true, false),
		Skippables: testSkippables(map[string]bool{skippedTest.DatadogTestId(): true}),
		Durations: map[string]map[string]api.TestSuiteDurationInfo{
			"rspec": {
				"SkippedSuite": {
					SourceFile: "spec/skipped_spec.rb",
					Duration:   api.DurationPercentiles{P50: "99000000", P90: "198000000"},
				},
			},
		},
	}

	runner := NewWithDependencies(mockPlatform, mockPlatform.Framework, mockOptimizationClient, newDefaultMockCIProviderDetector())

	err := runner.PreparePlanningData(ctx)
	if err != nil {
		t.Fatalf("PreparePlanningData() should not fail, got: %v", err)
	}

	aggregate := runner.suiteAggregates[testSuiteKey{Module: "rspec", Suite: "SkippedSuite"}]
	if aggregate.NumTests != 1 || aggregate.NumTestsSkipped != 1 {
		t.Errorf("Expected full-discovery skip metadata to remain intact, got %+v", aggregate)
	}

	if weight, ok := runner.testFileWeight("spec/skipped_spec.rb"); ok || weight != 0 {
		t.Errorf("Expected fully skipped suite to be omitted despite backend duration, got weight=%d ok=%t", weight, ok)
	}
}

func TestTestPlanner_PreparePlanningData_BackendDoesNotDuplicateDiscoveredSourceFile(t *testing.T) {
	t.Chdir(t.TempDir())
	ctx := context.Background()
	environment.ResetCITags()
	t.Cleanup(environment.ResetCITags)

	skippedTest := testoptimization.Test{
		Module:          "rspec",
		Suite:           "DiscoveredSuite",
		Name:            "test1",
		SuiteSourceFile: "spec/skipped_spec.rb",
	}
	mockFramework := &MockFramework{
		FrameworkName: "rspec",
		TestFiles:     []string{"spec/skipped_spec.rb"},
		Tests:         []testoptimization.Test{skippedTest},
	}
	mockPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags: map[string]string{
			constants.GitRepositoryURL: "github.com/DataDog/ddtest",
		},
		Framework: mockFramework,
	}
	mockOptimizationClient := &MockTestOptimizationClient{
		Settings:   testOptimizationSettings(true, true, false),
		Skippables: testSkippables(map[string]bool{skippedTest.DatadogTestId(): true}),
		Durations: map[string]map[string]api.TestSuiteDurationInfo{
			"rspec": {
				"BackendDuplicateSuite": {
					SourceFile: "spec/skipped_spec.rb",
					Duration:   api.DurationPercentiles{P50: "99000000"},
				},
			},
		},
	}

	runner := NewWithDependencies(mockPlatform, mockPlatform.Framework, mockOptimizationClient, newDefaultMockCIProviderDetector())

	err := runner.PreparePlanningData(ctx)
	if err != nil {
		t.Fatalf("PreparePlanningData() should not fail, got: %v", err)
	}

	duplicateKey := testSuiteKey{Module: "rspec", Suite: "BackendDuplicateSuite"}
	if _, ok := runner.suiteAggregates[duplicateKey]; ok {
		t.Errorf("Expected backend suite for already-discovered source file not to be added, got aggregates %v", runner.suiteAggregates)
	}

	if weight, ok := runner.testFileWeight("spec/skipped_spec.rb"); ok || weight != 0 {
		t.Errorf("Expected fully skipped file to remain omitted despite backend duplicate, got weight=%d ok=%t", weight, ok)
	}
}

func TestTestPlanner_RecordFullDiscoveryResults_AppliesExcludeAfterSubdirNormalization(t *testing.T) {
	setPlannerTestsExcludePattern(t, "spec/system/**/*_spec.rb")
	repoRoot := t.TempDir()
	initGitRepo(t, repoRoot)
	coreDir := filepath.Join(repoRoot, "core")
	if err := os.MkdirAll(coreDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(coreDir)
	ciUtils.ResetCwdSubdirPrefixForTesting()
	t.Cleanup(ciUtils.ResetCwdSubdirPrefixForTesting)

	runner := newTestPlannerWithDefaults()
	tests := []testoptimization.Test{
		{
			Module:          "rspec",
			Suite:           "User",
			Name:            "should be valid",
			SuiteSourceFile: "core/spec/models/user_spec.rb",
		},
		{
			Module:          "rspec",
			Suite:           "Checkout",
			Name:            "checks out",
			SuiteSourceFile: "core/spec/system/checkout_spec.rb",
		},
	}

	err := runner.recordFullDiscoveryResults(tests, discovery.TestFileSet{Pattern: "**/*"}, newSkippableMatcher(api.NewSkippables(), nil), nil)
	if err != nil {
		t.Fatalf("recordFullDiscoveryResults() should not fail, got: %v", err)
	}

	if _, ok := runner.testFiles["spec/models/user_spec.rb"]; !ok {
		t.Errorf("expected included normalized file to be recorded, got %v", runner.testFiles)
	}
	if _, ok := runner.testFiles["spec/system/checkout_spec.rb"]; ok {
		t.Errorf("expected excluded normalized file not to be recorded, got %v", runner.testFiles)
	}
	if _, ok := runner.suiteAggregates[testSuiteKey{Module: "rspec", Suite: "User"}]; !ok {
		t.Errorf("expected included suite aggregate to be recorded, got %v", runner.suiteAggregates)
	}
	if _, ok := runner.suiteAggregates[testSuiteKey{Module: "rspec", Suite: "Checkout"}]; ok {
		t.Errorf("expected excluded suite aggregate not to be recorded, got %v", runner.suiteAggregates)
	}
}

func TestTestPlanner_RecordFastDiscoveryFallbackFiles_ExcludedBackendDurationsAreNotReintroduced(t *testing.T) {
	setPlannerTestsExcludePattern(t, "spec/system/**/*_spec.rb")

	runner := newTestPlannerWithDefaults()
	err := runner.recordFastDiscoveryFallbackFiles([]string{
		"spec/models/user_spec.rb",
		"spec/system/checkout_spec.rb",
	})
	if err != nil {
		t.Fatalf("recordFastDiscoveryFallbackFiles() should not fail, got: %v", err)
	}

	runner.testSuiteDurations = map[string]map[string]api.TestSuiteDurationInfo{
		"rspec": {
			"User": {
				SourceFile: "spec/models/user_spec.rb",
				Duration:   api.DurationPercentiles{P50: "100000000"},
			},
			"Checkout": {
				SourceFile: "spec/system/checkout_spec.rb",
				Duration:   api.DurationPercentiles{P50: "200000000"},
			},
		},
	}
	runner.addDurationDataForFastDiscoveryFallback()

	if _, ok := runner.testFiles["spec/models/user_spec.rb"]; !ok {
		t.Errorf("expected included fast-discovered file to be recorded, got %v", runner.testFiles)
	}
	if _, ok := runner.testFiles["spec/system/checkout_spec.rb"]; ok {
		t.Errorf("expected excluded fast-discovered file not to be recorded, got %v", runner.testFiles)
	}
	if _, ok := runner.suiteAggregates[testSuiteKey{Module: "rspec", Suite: "User"}]; !ok {
		t.Errorf("expected included backend duration suite to be recorded, got %v", runner.suiteAggregates)
	}
	if _, ok := runner.suiteAggregates[testSuiteKey{Module: "rspec", Suite: "Checkout"}]; ok {
		t.Errorf("expected excluded backend duration suite not to be reintroduced, got %v", runner.suiteAggregates)
	}
}

func TestTestPlanner_PreparePlanningData_ResolvesFilteredTestFilesOnce(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	t.Chdir(root)
	if err := os.MkdirAll(filepath.Join(root, "spec", "models"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "spec", "system"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "spec", "models", "user_spec.rb"), []byte("# spec\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "spec", "system", "checkout_spec.rb"), []byte("# spec\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	setPlannerTestsExcludePattern(t, filepath.Join("spec", "system", "**", "*_spec.rb"))

	mockFramework := &MockFramework{
		FrameworkName:    "rspec",
		TestPatternValue: filepath.Join("spec", "**", "*_spec.rb"),
		Tests: []testoptimization.Test{
			{Module: "rspec", Suite: "User", Name: "test1", SuiteSourceFile: "spec/models/user_spec.rb"},
		},
	}
	mockPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags:         map[string]string{"platform": "ruby"},
		Framework:    mockFramework,
	}
	mockOptimizationClient := &MockTestOptimizationClient{
		Settings: testOptimizationSettings(true, true, false),
		Skippables: testSkippables(map[string]bool{
			(&testoptimization.Test{Module: "rspec", Suite: "User", Name: "test1"}).DatadogTestId(): true,
		}),
	}
	runner := NewWithDependencies(
		mockPlatform, mockPlatform.Framework,
		mockOptimizationClient,
		newDefaultMockCIProviderDetector(),
	)

	if err := runner.PreparePlanningData(ctx); err != nil {
		t.Fatalf("PreparePlanningData() should not fail, got: %v", err)
	}

	expectedFiles := []string{"spec/models/user_spec.rb"}
	if len(mockFramework.DiscoverTestsFiles) != 1 {
		t.Fatalf("expected full discovery to receive test files once, got %d", len(mockFramework.DiscoverTestsFiles))
	}
	if !slices.Equal(mockFramework.DiscoverTestsFiles[0].ExplicitFiles, expectedFiles) {
		t.Fatalf("full discovery files = %v, expected %v", mockFramework.DiscoverTestsFiles[0].ExplicitFiles, expectedFiles)
	}
	if _, ok := runner.testFiles["spec/models/user_spec.rb"]; !ok {
		t.Fatalf("expected filtered included file to be planned, got %v", runner.testFiles)
	}
	if _, ok := runner.testFiles["spec/system/checkout_spec.rb"]; ok {
		t.Fatalf("expected excluded file not to be planned, got %v", runner.testFiles)
	}
}

func TestTestPlanner_PreparePlanningData_PostFiltersFullDiscoveryWhenExplicitFileListIsTooLarge(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	t.Chdir(root)

	pattern := filepath.Join("spec", "**", "*_spec.rb")
	excludePattern := filepath.Join("spec", "system", "**", "*_spec.rb")
	setPlannerTestsExcludePattern(t, excludePattern)

	discoveredTests := make([]testoptimization.Test, 0, discovery.MaxExplicitTestFiles+2)
	for i := range discovery.MaxExplicitTestFiles + 1 {
		file := filepath.Join("spec", "models", fmt.Sprintf("generated_%04d_spec.rb", i))
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatalf("failed to create directory for %s: %v", file, err)
		}
		if err := os.WriteFile(file, []byte("# spec\n"), 0o644); err != nil {
			t.Fatalf("failed to create file %s: %v", file, err)
		}
		discoveredTests = append(discoveredTests, testoptimization.Test{
			Module:          "rspec",
			Suite:           fmt.Sprintf("GeneratedSuite%d", i),
			Name:            "test1",
			SuiteSourceFile: file,
		})
	}

	excludedFile := filepath.Join("spec", "system", "checkout_spec.rb")
	if err := os.MkdirAll(filepath.Dir(excludedFile), 0o755); err != nil {
		t.Fatalf("failed to create directory for %s: %v", excludedFile, err)
	}
	if err := os.WriteFile(excludedFile, []byte("# spec\n"), 0o644); err != nil {
		t.Fatalf("failed to create file %s: %v", excludedFile, err)
	}
	discoveredTests = append(discoveredTests, testoptimization.Test{
		Module:          "rspec",
		Suite:           "ExcludedSuite",
		Name:            "test1",
		SuiteSourceFile: excludedFile,
	})

	mockFramework := &MockFramework{
		FrameworkName:    "rspec",
		TestPatternValue: pattern,
		Tests:            discoveredTests,
	}
	mockPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags:         map[string]string{"platform": "ruby"},
		Framework:    mockFramework,
	}
	runner := NewWithDependencies(
		mockPlatform, mockPlatform.Framework,
		testOptimizationClientRequiringFullDiscovery(),
		newDefaultMockCIProviderDetector(),
	)

	if err := runner.PreparePlanningData(ctx); err != nil {
		t.Fatalf("PreparePlanningData() should not fail, got: %v", err)
	}

	if len(mockFramework.DiscoverTestsFiles) != 1 {
		t.Fatalf("expected full discovery to receive test file selection once, got %d", len(mockFramework.DiscoverTestsFiles))
	}
	if mockFramework.DiscoverTestsFiles[0].UseExplicitFiles() {
		t.Fatalf("expected full discovery to receive pattern mode when filtered file count exceeds %d, got %d explicit files",
			discovery.MaxExplicitTestFiles, len(mockFramework.DiscoverTestsFiles[0].ExplicitFiles))
	}
	if mockFramework.DiscoverTestsFiles[0].Pattern != pattern {
		t.Fatalf("expected full discovery pattern %q, got %q", pattern, mockFramework.DiscoverTestsFiles[0].Pattern)
	}
	if len(runner.testFiles) != discovery.MaxExplicitTestFiles+1 {
		t.Fatalf("expected %d included files in final plan, got %d", discovery.MaxExplicitTestFiles+1, len(runner.testFiles))
	}
	if _, ok := runner.testFiles[excludedFile]; ok {
		t.Fatalf("expected excluded file %q not to be planned", excludedFile)
	}
	if _, ok := runner.suiteAggregates[testSuiteKey{Module: "rspec", Suite: "ExcludedSuite"}]; ok {
		t.Fatalf("expected excluded full-discovery suite not to be recorded")
	}
}

func TestRecordRunnableAndSkippedTest_CountsTestsPerSuite(t *testing.T) {
	suiteAggregates := make(map[testSuiteKey]testSuiteAggregate)

	recordRunnableTest(suiteAggregates, testoptimization.Test{
		Module:          "rspec",
		Suite:           "Suite1",
		Name:            "test1",
		SuiteSourceFile: "spec/file1_test.rb",
	}, "spec/file1_test.rb")
	recordSkippedTest(suiteAggregates, testoptimization.Test{
		Module:          "rspec",
		Suite:           "Suite1",
		Name:            "test2",
		SuiteSourceFile: "spec/file1_test.rb",
	}, "spec/file1_test.rb")
	recordRunnableTest(suiteAggregates, testoptimization.Test{
		Module:          "rspec",
		Suite:           "Suite2",
		Name:            "test3",
		SuiteSourceFile: "spec/file2_test.rb",
	}, "spec/file2_test.rb")

	suite1 := suiteAggregates[testSuiteKey{Module: "rspec", Suite: "Suite1"}]
	if suite1.NumTests != 2 {
		t.Errorf("Expected Suite1 test count 2, got %d", suite1.NumTests)
	}
	if suite1.NumTestsSkipped != 1 {
		t.Errorf("Expected Suite1 skipped test count 1, got %d", suite1.NumTestsSkipped)
	}
	if suite1.SourceFile != "spec/file1_test.rb" {
		t.Errorf("Expected Suite1 source file spec/file1_test.rb, got %s", suite1.SourceFile)
	}

	suite2 := suiteAggregates[testSuiteKey{Module: "rspec", Suite: "Suite2"}]
	if suite2.NumTests != 1 {
		t.Errorf("Expected Suite2 test count 1, got %d", suite2.NumTests)
	}
	if suite2.NumTestsSkipped != 0 {
		t.Errorf("Expected Suite2 skipped test count 0, got %d", suite2.NumTestsSkipped)
	}
}

func TestTestPlanner_PreparePlanningData_TagsCreationError(t *testing.T) {
	ctx := context.Background()

	mockPlatform := &MockPlatform{
		TagsErr: errors.New("tags creation failed"),
	}

	mockOptimizationClient := &MockTestOptimizationClient{}

	runner := NewWithDependencies(mockPlatform, mockPlatform.Framework, mockOptimizationClient, newDefaultMockCIProviderDetector())

	err := runner.PreparePlanningData(ctx)

	if err == nil {
		t.Error("PreparePlanningData() should return error when tags creation fails")
	}

	expectedMsg := "failed to create platform tags"
	if !strings.Contains(err.Error(), expectedMsg) {
		t.Errorf("PreparePlanningData() error should contain '%s', got: %v", expectedMsg, err)
	}
	assertPlannerErrorCode(t, err, errcode.PlanPlatformTagsCreationFailed)
}

func TestTestPlanner_PreparePlanningData_OptimizationClientInitError(t *testing.T) {
	ctx := context.Background()

	mockFramework := &MockFramework{
		Tests: []testoptimization.Test{
			{Suite: "", Name: "test1", Parameters: "", SuiteSourceFile: "file1.rb"},
		},
	}

	mockPlatform := &MockPlatform{
		Tags:      map[string]string{"platform": "ruby"},
		Framework: mockFramework,
	}

	mockOptimizationClient := &MockTestOptimizationClient{
		InitializeErr: errors.New("client initialization failed"),
	}

	runner := NewWithDependencies(mockPlatform, mockPlatform.Framework, mockOptimizationClient, newDefaultMockCIProviderDetector())

	err := runner.PreparePlanningData(ctx)

	if err == nil {
		t.Error("PreparePlanningData() should return error when optimization client initialization fails")
	}

	expectedMsg := "failed to initialize optimization client"
	if !strings.Contains(err.Error(), expectedMsg) {
		t.Errorf("PreparePlanningData() error should contain '%s', got: %v", expectedMsg, err)
	}
	assertPlannerErrorCode(t, err, errcode.PlanOptimizationClientInitializationFailed)
}

func TestTestPlanner_PreparePlanningData_TestDiscoveryError(t *testing.T) {
	ctx := context.Background()

	mockFramework := &MockFramework{
		FrameworkName: "rspec",
		Err:           errors.New("test discovery failed"),
	}

	mockPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags:         map[string]string{"platform": "ruby"},
		Framework:    mockFramework,
	}

	mockOptimizationClient := &MockTestOptimizationClient{}

	runner := NewWithDependencies(mockPlatform, mockPlatform.Framework, mockOptimizationClient, newDefaultMockCIProviderDetector())
	telemetryClient := newPlannerTelemetryClient()
	runner.telemetryClient = telemetryClient

	err := runner.PreparePlanningData(ctx)

	if err == nil {
		t.Error("PreparePlanningData() should return error when test discovery fails")
	}

	expectedMsg := "test discovery failed"
	if !strings.Contains(err.Error(), expectedMsg) {
		t.Errorf("PreparePlanningData() error should contain '%s', got: %v", expectedMsg, err)
	}
	assertPlannerErrorCode(t, err, errcode.PlanFastTestDiscoveryFailed)
	discoveryTags := []string{"discovery_mode:fast", "success:false", "platform:ruby", "framework:rspec"}
	if !telemetryClient.has("ddtest.test_discovery.duration_ms", discoveryTags...) ||
		!telemetryClient.has("ddtest.test_discovery.test_files", discoveryTags...) {
		t.Fatal("expected failed fast discovery telemetry")
	}
}

func TestTestPlanner_PreparePlanningData_EmptyTests(t *testing.T) {
	ctx := context.Background()
	logs := captureLogs(t)

	mockFramework := &MockFramework{
		TestFiles: []string{"file1.rb"},      // Fast discovery should be used when full discovery returns no tests.
		Tests:     []testoptimization.Test{}, // Empty test list
	}

	mockPlatform := &MockPlatform{
		Tags:      map[string]string{"platform": "ruby"},
		Framework: mockFramework,
	}
	mockOptimizationClient := &MockTestOptimizationClient{
		Settings: testOptimizationSettings(true, true, false),
		Skippables: testSkippables(map[string]bool{
			(&testoptimization.Test{Module: "rspec", Suite: "Suite", Name: "test1"}).DatadogTestId(): true,
		}),
	}

	runner := NewWithDependencies(mockPlatform, mockPlatform.Framework, mockOptimizationClient, newDefaultMockCIProviderDetector())

	err := runner.PreparePlanningData(ctx)

	if err != nil {
		t.Errorf("PreparePlanningData() should handle empty tests, got: %v", err)
	}

	if len(runner.testFiles) != 1 {
		t.Errorf("PreparePlanningData() should use fast discovery fallback for empty full discovery, got %d files", len(runner.testFiles))
	}
	if _, ok := runner.testFiles["file1.rb"]; !ok {
		t.Errorf("PreparePlanningData() should include fast-discovered file after empty full discovery, got %v", runner.testFiles)
	}
	if _, ok := runner.testFileWeights["file1.rb"]; !ok {
		t.Errorf("PreparePlanningData() should schedule fast-discovered file after empty full discovery, got %v", runner.testFileWeights)
	}
	if !strings.Contains(logs.String(), "level=WARN") ||
		!strings.Contains(logs.String(), "Full test discovery results could not be processed") {
		t.Errorf("Expected WARN log for empty full discovery, got logs: %s", logs.String())
	}

	// Division by zero should be handled gracefully
	if runner.skippablePercentage != 0.0 {
		t.Logf("Skippable percentage for empty tests: %f", runner.skippablePercentage)
	}
}

func TestTestPlanner_PreparePlanningData_AllTestsSkipped(t *testing.T) {
	ctx := context.Background()

	mockFramework := &MockFramework{
		Tests: []testoptimization.Test{
			{Module: "rspec", Suite: "Suite1", Name: "test1", Parameters: "", SuiteSourceFile: "file1.rb"},
			{Module: "rspec", Suite: "Suite2", Name: "test2", Parameters: "", SuiteSourceFile: "file2.rb"},
		},
	}

	mockPlatform := &MockPlatform{
		Tags:      map[string]string{"platform": "ruby"},
		Framework: mockFramework,
	}
	mockOptimizationClient := &MockTestOptimizationClient{
		Settings: testOptimizationSettings(true, true, false),
		Skippables: testSkippables(map[string]bool{
			(&testoptimization.Test{Module: "rspec", Suite: "Suite1", Name: "test1"}).DatadogTestId(): true,
			(&testoptimization.Test{Module: "rspec", Suite: "Suite2", Name: "test2"}).DatadogTestId(): true,
		}),
	}

	runner := NewWithDependencies(mockPlatform, mockPlatform.Framework, mockOptimizationClient, newDefaultMockCIProviderDetector())

	err := runner.PreparePlanningData(ctx)

	if err != nil {
		t.Errorf("PreparePlanningData() should handle all tests skipped, got: %v", err)
	}

	if len(runner.testFiles) != 2 {
		t.Errorf("PreparePlanningData() should keep all discovered files even when all tests are skipped, got %d", len(runner.testFiles))
	}

	if weightedFiles := runner.calculateFileWeights(); len(weightedFiles) != 0 {
		t.Errorf("PreparePlanningData() should result in 0 weighted files when all tests are skipped, got %v", weightedFiles)
	}

	if runner.skippablePercentage != 100.0 {
		t.Errorf("PreparePlanningData() should calculate 100%% skippable when all tests are skipped, got %.2f", runner.skippablePercentage)
	}
}

func TestTestPlanner_PreparePlanningData_RuntimeTagsOverride(t *testing.T) {
	ctx := context.Background()

	// Set runtime tags override via environment variable - only override some tags
	setPlannerRuntimeTags(t, `{"os.platform":"linux","runtime.version":"3.2.0"}`)

	mockFramework := &MockFramework{
		FrameworkName: "rspec",
		Tests: []testoptimization.Test{
			{Suite: "TestSuite1", Name: "test1", Parameters: "", SuiteSourceFile: "test/file1_test.rb"},
		},
	}

	// Platform tags should have more tags than the override
	mockPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags: map[string]string{
			"os.platform":     "darwin",
			"os.architecture": "arm64",
			"runtime.name":    "ruby",
			"runtime.version": "3.3.0",
			"language":        "ruby",
		},
		Framework: mockFramework,
	}

	mockOptimizationClient := &MockTestOptimizationClient{
		Skippables: testSkippables(map[string]bool{}),
	}

	runner := NewWithDependencies(mockPlatform, mockPlatform.Framework, mockOptimizationClient, newDefaultMockCIProviderDetector())

	err := runner.PreparePlanningData(ctx)

	if err != nil {
		t.Errorf("PreparePlanningData() should not return error, got: %v", err)
	}

	// Verify optimization client was initialized
	if !mockOptimizationClient.InitializeCalled {
		t.Error("PreparePlanningData() should initialize optimization client")
	}

	// Check that override tags replaced the detected values
	if mockOptimizationClient.Tags["os.platform"] != "linux" {
		t.Errorf("Expected os.platform to be 'linux' from override, got %q", mockOptimizationClient.Tags["os.platform"])
	}

	if mockOptimizationClient.Tags["runtime.version"] != "3.2.0" {
		t.Errorf("Expected runtime.version to be '3.2.0' from override, got %q", mockOptimizationClient.Tags["runtime.version"])
	}

	// Check that detected tags NOT in override were preserved
	if mockOptimizationClient.Tags["os.architecture"] != "arm64" {
		t.Errorf("Expected os.architecture to be 'arm64' from detected tags (not overridden), got %q", mockOptimizationClient.Tags["os.architecture"])
	}

	if mockOptimizationClient.Tags["runtime.name"] != "ruby" {
		t.Errorf("Expected runtime.name to be 'ruby' from detected tags (not overridden), got %q", mockOptimizationClient.Tags["runtime.name"])
	}

	if mockOptimizationClient.Tags["language"] != "ruby" {
		t.Errorf("Expected language to be 'ruby' from detected tags (not overridden), got %q", mockOptimizationClient.Tags["language"])
	}
}

func TestPlanningWithCompleteRuntimeTagsDoesNotProbeRuntime(t *testing.T) {
	setPlannerRuntimeTags(t, `{"os.platform":"linux","os.architecture":"x86_64","os.version":"6.8.0","runtime.name":"ruby","runtime.version":"3.4.1"}`)
	fw := &MockFramework{FrameworkName: "rspec", TestFiles: []string{"spec/example_spec.rb"}, FullDiscoveryUnsupported: true}
	p := &MockPlatform{PlatformName: "ruby", TagsErr: errors.New("runtime is unavailable"), TestLevel: settings.TestSkippingLevelSuite}
	client := &MockTestOptimizationClient{Skippables: testSkippables(map[string]bool{})}
	planner := NewWithDependencies(p, fw, client, newDefaultMockCIProviderDetector())
	if err := planner.PreparePlanningData(t.Context()); err != nil {
		t.Fatalf("complete tags should bypass runtime probing: %v", err)
	}
	for key, value := range map[string]string{"language": "ruby", "os.platform": "linux", "os.architecture": "x86_64", "os.version": "6.8.0", "runtime.name": "ruby", "runtime.version": "3.4.1"} {
		if client.Tags[key] != value {
			t.Errorf("tag %s = %q, want %q", key, client.Tags[key], value)
		}
	}
}

func TestPlanningDelegatesFullDiscoveryWithoutTracerCheck(t *testing.T) {
	for _, name := range []string{"python", "javascript"} {
		t.Run(name, func(t *testing.T) {
			setPlannerForceFullTestDiscovery(t, true)
			setPlannerStrictDiscovery(t, true)
			discoveryCalled := false
			fw := &MockFramework{
				FrameworkName:   name,
				TestFiles:       []string{"test_example"},
				Tests:           []testoptimization.Test{{Name: "test_example", Suite: "example", SuiteSourceFile: "test_example"}},
				OnDiscoverTests: func() { discoveryCalled = true },
			}
			p := &MockPlatform{PlatformName: name, Tags: map[string]string{"language": name}}
			client := &MockTestOptimizationClient{Skippables: testSkippables(map[string]bool{})}
			planner := NewWithDependencies(p, fw, client, newDefaultMockCIProviderDetector())
			if err := planner.PreparePlanningData(t.Context()); err != nil {
				t.Fatalf("planning must allow framework discovery without a tracer check: %v", err)
			}
			if !discoveryCalled {
				t.Fatal("full discovery was not called")
			}
		})
	}
}

func TestPlanningHandlesFrameworkDiscoveryErrors(t *testing.T) {
	for _, strict := range []bool{false, true} {
		t.Run(fmt.Sprintf("strict=%t", strict), func(t *testing.T) {
			setPlannerStrictDiscovery(t, strict)
			setPlannerForceFullTestDiscovery(t, true)
			fw := &MockFramework{
				FrameworkName:    "rspec",
				TestFiles:        []string{"spec/example_spec.rb"},
				DiscoverTestsErr: errors.New("full test discovery requires datadog-ci"),
			}
			p := &MockPlatform{
				PlatformName: "ruby",
				Tags:         map[string]string{"language": "ruby"},
			}
			client := &MockTestOptimizationClient{Skippables: testSkippables(map[string]bool{})}
			planner := NewWithDependencies(p, fw, client, newDefaultMockCIProviderDetector())
			err := planner.PreparePlanningData(t.Context())
			if strict {
				assertPlannerErrorCode(t, err, errcode.PlanFullTestDiscoveryFailed)
			} else if err != nil {
				t.Fatalf("planning should fall back to file discovery: %v", err)
			} else if _, found := planner.testFiles["spec/example_spec.rb"]; !found {
				t.Fatalf("missing planned test file: %v", planner.testFiles)
			}
		})
	}
}

func TestTestPlanner_PreparePlanningData_RuntimeTagsOverrideInvalidJSON(t *testing.T) {
	ctx := context.Background()

	// Set invalid JSON as runtime tags override
	setPlannerRuntimeTags(t, `{invalid json}`)

	mockFramework := &MockFramework{
		FrameworkName: "rspec",
		Tests:         []testoptimization.Test{},
	}

	mockPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags:         map[string]string{"platform": "ruby"},
		Framework:    mockFramework,
	}

	mockOptimizationClient := &MockTestOptimizationClient{}

	runner := NewWithDependencies(mockPlatform, mockPlatform.Framework, mockOptimizationClient, newDefaultMockCIProviderDetector())

	err := runner.PreparePlanningData(ctx)

	if err == nil {
		t.Error("PreparePlanningData() should return error when runtime tags JSON is invalid")
	}

	expectedMsg := "failed to parse runtime tags override"
	if !strings.Contains(err.Error(), expectedMsg) {
		t.Errorf("PreparePlanningData() error should contain '%s', got: %v", expectedMsg, err)
	}
	assertPlannerErrorCode(t, err, errcode.PlanRuntimeTagsInvalid)

	// Optimization client should not be initialized when there's a parse error
	if mockOptimizationClient.InitializeCalled {
		t.Error("PreparePlanningData() should not initialize optimization client when runtime tags JSON is invalid")
	}
}

func TestTestPlanner_PreparePlanningData_NoRuntimeTagsOverride(t *testing.T) {
	ctx := context.Background()

	// Ensure no runtime tags override is set
	setPlannerRuntimeTags(t, "")

	mockFramework := &MockFramework{
		FrameworkName: "rspec",
		Tests: []testoptimization.Test{
			{Suite: "TestSuite1", Name: "test1", Parameters: "", SuiteSourceFile: "test/file1_test.rb"},
		},
	}

	// Platform tags that should be used when no override is provided
	mockPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags: map[string]string{
			"os.platform":     "darwin",
			"runtime.version": "3.3.0",
			"language":        "ruby",
		},
		Framework: mockFramework,
	}

	mockOptimizationClient := &MockTestOptimizationClient{
		Skippables: testSkippables(map[string]bool{}),
	}

	runner := NewWithDependencies(mockPlatform, mockPlatform.Framework, mockOptimizationClient, newDefaultMockCIProviderDetector())

	err := runner.PreparePlanningData(ctx)

	if err != nil {
		t.Errorf("PreparePlanningData() should not return error, got: %v", err)
	}

	// Verify optimization client was initialized with platform tags
	if !mockOptimizationClient.InitializeCalled {
		t.Error("PreparePlanningData() should initialize optimization client")
	}

	// Check that platform tags were used (not override)
	if mockOptimizationClient.Tags["os.platform"] != "darwin" {
		t.Errorf("Expected os.platform to be 'darwin' from platform, got %q", mockOptimizationClient.Tags["os.platform"])
	}

	if mockOptimizationClient.Tags["runtime.version"] != "3.3.0" {
		t.Errorf("Expected runtime.version to be '3.3.0' from platform, got %q", mockOptimizationClient.Tags["runtime.version"])
	}
}

// initGitRepo initializes a bare git repo in the given directory so that
// `git rev-parse --show-toplevel` resolves correctly during tests.
func initGitRepo(t *testing.T, dir string) {
	t.Helper()
	cmd := exec.Command("git", "init")
	cmd.Dir = dir
	cmd.Env = gitTestEnv()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("failed to init git repo in %s: %v\n%s", dir, err, string(out))
	}
	// Need at least one commit for some git operations to work
	cmd = exec.Command("git", "commit", "--allow-empty", "-m", "init")
	cmd.Dir = dir
	cmd.Env = append(gitTestEnv(),
		"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@test.com",
		"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@test.com",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("failed to create initial commit in %s: %v\n%s", dir, err, string(out))
	}
}

// TestPreparePlanningData_ITRFullDiscovery_SubdirRootRelativePath_NormalizesToCwdRelative
// reproduces issue #33: full discovery returns repo-root-relative SuiteSourceFile paths
// (e.g. "core/spec/...") but workers run from subdirectory "core/", causing double-prefix.
func TestPreparePlanningData_ITRFullDiscovery_SubdirRootRelativePath_NormalizesToCwdRelative(t *testing.T) {
	ctx := context.Background()

	// Create a temp monorepo: repoRoot/core/spec/models/order_spec.rb
	repoRoot := t.TempDir()
	initGitRepo(t, repoRoot)

	coreDir := filepath.Join(repoRoot, "core")
	_ = os.MkdirAll(filepath.Join(coreDir, "spec", "models"), 0755)
	_ = os.WriteFile(filepath.Join(coreDir, "spec", "models", "order_spec.rb"), []byte("# spec"), 0644)
	_ = os.MkdirAll(filepath.Join(coreDir, "spec", "finders"), 0755)
	_ = os.WriteFile(filepath.Join(coreDir, "spec", "finders", "find_spec.rb"), []byte("# spec"), 0644)

	// chdir into the subdirectory (simulating: cd core && ddtest plan)
	oldWd, _ := os.Getwd()
	defer func() { _ = os.Chdir(oldWd) }()
	_ = os.Chdir(coreDir)
	ciUtils.ResetCwdSubdirPrefixForTesting()
	t.Cleanup(ciUtils.ResetCwdSubdirPrefixForTesting)

	// Full discovery returns repo-root-relative paths (the bug scenario)
	mockFramework := &MockFramework{
		FrameworkName: "rspec",
		Tests: []testoptimization.Test{
			{Suite: "Order", Name: "should be valid", Parameters: "", SuiteSourceFile: "core/spec/models/order_spec.rb"},
			{Suite: "AddressFinder", Name: "finds addresses", Parameters: "", SuiteSourceFile: "core/spec/finders/find_spec.rb"},
		},
	}

	mockPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags:         map[string]string{"platform": "ruby"},
		Framework:    mockFramework,
	}
	mockOptimizationClient := testOptimizationClientRequiringFullDiscovery()

	runner := NewWithDependencies(mockPlatform, mockPlatform.Framework, mockOptimizationClient, newDefaultMockCIProviderDetector())

	err := runner.PreparePlanningData(ctx)
	if err != nil {
		t.Fatalf("PreparePlanningData() should not return error, got: %v", err)
	}

	// The key assertion: testFiles should contain CWD-relative paths, not repo-root-relative paths
	// i.e. "spec/models/order_spec.rb" not "core/spec/models/order_spec.rb"
	expectedFiles := map[string]bool{
		"spec/models/order_spec.rb": true,
		"spec/finders/find_spec.rb": true,
	}

	if len(runner.testFiles) != 2 {
		t.Fatalf("Expected 2 test files, got %d: %v", len(runner.testFiles), runner.testFiles)
	}

	for file := range runner.testFiles {
		if !expectedFiles[file] {
			t.Errorf("Unexpected test file path %q - should be CWD-relative, not repo-root-relative", file)
		}
		// Explicitly check for the double-prefix bug
		if strings.HasPrefix(file, "core/") {
			t.Errorf("Test file path %q still has repo-root prefix 'core/' - this is the bug from issue #33", file)
		}
	}
}

// TestPreparePlanningData_RepoRootRun_LeavesRepoRelativePathsUnchanged
// ensures that when running from the repo root (not a subdirectory), paths are not modified.
func TestPreparePlanningData_RepoRootRun_LeavesRepoRelativePathsUnchanged(t *testing.T) {
	ctx := context.Background()

	// Create a temp repo root with spec files
	repoRoot := t.TempDir()
	initGitRepo(t, repoRoot)

	_ = os.MkdirAll(filepath.Join(repoRoot, "spec", "models"), 0755)
	_ = os.WriteFile(filepath.Join(repoRoot, "spec", "models", "user_spec.rb"), []byte("# spec"), 0644)

	// chdir to repo root (normal case)
	oldWd, _ := os.Getwd()
	defer func() { _ = os.Chdir(oldWd) }()
	_ = os.Chdir(repoRoot)
	ciUtils.ResetCwdSubdirPrefixForTesting()
	t.Cleanup(ciUtils.ResetCwdSubdirPrefixForTesting)

	mockFramework := &MockFramework{
		FrameworkName: "rspec",
		Tests: []testoptimization.Test{
			{Suite: "User", Name: "should be valid", Parameters: "", SuiteSourceFile: "spec/models/user_spec.rb"},
		},
	}

	mockPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags:         map[string]string{"platform": "ruby"},
		Framework:    mockFramework,
	}
	mockOptimizationClient := testOptimizationClientRequiringFullDiscovery()

	runner := NewWithDependencies(mockPlatform, mockPlatform.Framework, mockOptimizationClient, newDefaultMockCIProviderDetector())

	err := runner.PreparePlanningData(ctx)
	if err != nil {
		t.Fatalf("PreparePlanningData() should not return error, got: %v", err)
	}

	// Paths should remain unchanged when running from repo root
	if _, ok := runner.testFiles["spec/models/user_spec.rb"]; !ok {
		t.Errorf("Expected test file 'spec/models/user_spec.rb' to remain unchanged, got: %v", runner.testFiles)
	}
}

// TestPreparePlanningData_FastDiscovery_PathsRemainUnchanged
// ensures the fast discovery path (ITR disabled) does not modify paths.
func TestPreparePlanningData_FastDiscovery_PathsRemainUnchanged(t *testing.T) {
	ctx := context.Background()

	// Fast discovery returns CWD-relative paths directly from glob
	mockFramework := &MockFramework{
		FrameworkName:    "rspec",
		Tests:            nil,                                                                    // No full discovery results
		TestFiles:        []string{"spec/models/user_spec.rb", "spec/controllers/admin_spec.rb"}, // Fast discovery
		DiscoverTestsErr: errors.New("context canceled"),                                         // Simulate full discovery being cancelled
	}

	mockPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags:         map[string]string{"platform": "ruby"},
		Framework:    mockFramework,
	}
	mockOptimizationClient := &MockTestOptimizationClient{
		Settings: testOptimizationSettings(true, false, false),
	}

	runner := NewWithDependencies(mockPlatform, mockPlatform.Framework, mockOptimizationClient, newDefaultMockCIProviderDetector())

	err := runner.PreparePlanningData(ctx)
	if err != nil {
		t.Fatalf("PreparePlanningData() should not return error, got: %v", err)
	}

	// Fast discovery paths should be used as-is
	expectedFiles := map[string]bool{
		"spec/models/user_spec.rb":       true,
		"spec/controllers/admin_spec.rb": true,
	}

	if len(runner.testFiles) != 2 {
		t.Fatalf("Expected 2 test files, got %d: %v", len(runner.testFiles), runner.testFiles)
	}

	for file := range runner.testFiles {
		if !expectedFiles[file] {
			t.Errorf("Unexpected test file path %q in fast discovery", file)
		}
	}
}

// TestPreparePlanningData_ITRPathNormalization_PrefixMismatchUnchanged
// ensures that when SuiteSourceFile does not match the current subdir prefix,
// the path is not modified (conservative behavior).
func TestPreparePlanningData_ITRPathNormalization_PrefixMismatchUnchanged(t *testing.T) {
	ctx := context.Background()

	// Create monorepo with "api" and "core" subdirs
	repoRoot := t.TempDir()
	initGitRepo(t, repoRoot)

	apiDir := filepath.Join(repoRoot, "api")
	_ = os.MkdirAll(filepath.Join(apiDir, "spec", "models"), 0755)
	_ = os.WriteFile(filepath.Join(apiDir, "spec", "models", "endpoint_spec.rb"), []byte("# spec"), 0644)

	// We're in "api/" subdir but discovery returns "core/" paths (shouldn't happen in practice,
	// but tests the safety of the normalization)
	oldWd, _ := os.Getwd()
	defer func() { _ = os.Chdir(oldWd) }()
	_ = os.Chdir(apiDir)
	ciUtils.ResetCwdSubdirPrefixForTesting()
	t.Cleanup(ciUtils.ResetCwdSubdirPrefixForTesting)

	mockFramework := &MockFramework{
		FrameworkName: "rspec",
		Tests: []testoptimization.Test{
			// Path with different prefix than CWD subdir - should be left unchanged
			{Suite: "Endpoint", Name: "should respond", Parameters: "", SuiteSourceFile: "core/spec/models/order_spec.rb"},
			// Path that does match CWD subdir prefix
			{Suite: "ApiEndpoint", Name: "should work", Parameters: "", SuiteSourceFile: "api/spec/models/endpoint_spec.rb"},
		},
	}

	mockPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags:         map[string]string{"platform": "ruby"},
		Framework:    mockFramework,
	}
	mockOptimizationClient := testOptimizationClientRequiringFullDiscovery()

	runner := NewWithDependencies(mockPlatform, mockPlatform.Framework, mockOptimizationClient, newDefaultMockCIProviderDetector())

	err := runner.PreparePlanningData(ctx)
	if err != nil {
		t.Fatalf("PreparePlanningData() should not return error, got: %v", err)
	}

	// "core/spec/..." doesn't match "api" subdir prefix, should be unchanged
	// "api/spec/..." matches "api" subdir prefix, should be normalized to "spec/..."
	expectedFiles := map[string]bool{
		"core/spec/models/order_spec.rb": true, // Mismatched prefix - unchanged
		"spec/models/endpoint_spec.rb":   true, // Matched "api/" prefix - stripped
	}

	if len(runner.testFiles) != 2 {
		t.Fatalf("Expected 2 test files, got %d: %v", len(runner.testFiles), runner.testFiles)
	}

	for file := range runner.testFiles {
		if !expectedFiles[file] {
			t.Errorf("Unexpected test file path %q", file)
		}
	}
}

// TestPreparePlanningData_ITRSubdir_SkipMatching_WithSuitePathsMatchingCwd
// verifies that when running from a monorepo subdirectory, skip matching works
// correctly: both the API (skippable tests) and framework discovery use the same
// CWD-relative Suite names (e.g. "Spree::Role at ./spec/models/role_spec.rb"),
// while SuiteSourceFile is repo-root-relative (e.g. "core/spec/models/role_spec.rb")
// and needs normalization for worker splitting.
func TestPreparePlanningData_ITRSubdir_SkipMatching_WithSuitePathsMatchingCwd(t *testing.T) {
	ctx := context.Background()

	// Create a temp monorepo: repoRoot/core/spec/models/
	repoRoot := t.TempDir()
	initGitRepo(t, repoRoot)

	coreDir := filepath.Join(repoRoot, "core")
	_ = os.MkdirAll(filepath.Join(coreDir, "spec", "models"), 0755)
	_ = os.WriteFile(filepath.Join(coreDir, "spec", "models", "role_spec.rb"), []byte("# spec"), 0644)
	_ = os.WriteFile(filepath.Join(coreDir, "spec", "models", "order_spec.rb"), []byte("# spec"), 0644)

	// chdir into the subdirectory (simulating: cd core && ddtest plan)
	oldWd, _ := os.Getwd()
	defer func() { _ = os.Chdir(oldWd) }()
	_ = os.Chdir(coreDir)
	ciUtils.ResetCwdSubdirPrefixForTesting()
	t.Cleanup(ciUtils.ResetCwdSubdirPrefixForTesting)

	// Both framework discovery and API use CWD-relative Suite names.
	// SuiteSourceFile is repo-root-relative (comes from tracer's test discovery mode).
	mockFramework := &MockFramework{
		FrameworkName: "rspec",
		Tests: []testoptimization.Test{
			{Suite: "Spree::Role at ./spec/models/role_spec.rb", Name: "should be valid", Parameters: "", SuiteSourceFile: "core/spec/models/role_spec.rb"},
			{Suite: "Spree::Role at ./spec/models/role_spec.rb", Name: "should have permissions", Parameters: "", SuiteSourceFile: "core/spec/models/role_spec.rb"},
			{Suite: "Order at ./spec/models/order_spec.rb", Name: "should be valid", Parameters: "", SuiteSourceFile: "core/spec/models/order_spec.rb"},
		},
	}

	mockPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags:         map[string]string{"platform": "ruby"},
		Framework:    mockFramework,
	}

	// API returns skippable tests with the same CWD-relative Suite names
	roleTest1 := testoptimization.Test{
		Suite: "Spree::Role at ./spec/models/role_spec.rb", Name: "should be valid", Parameters: "",
	}
	roleTest2 := testoptimization.Test{
		Suite: "Spree::Role at ./spec/models/role_spec.rb", Name: "should have permissions", Parameters: "",
	}
	mockOptimizationClient := &MockTestOptimizationClient{
		Settings: testOptimizationSettings(true, true, false),
		Skippables: testSkippables(map[string]bool{
			roleTest1.DatadogTestId(): true,
			roleTest2.DatadogTestId(): true,
		}),
	}

	runner := NewWithDependencies(mockPlatform, mockPlatform.Framework, mockOptimizationClient, newDefaultMockCIProviderDetector())

	err := runner.PreparePlanningData(ctx)
	if err != nil {
		t.Fatalf("PreparePlanningData() should not return error, got: %v", err)
	}

	// 2 of 3 tests should be skipped (the role_spec.rb tests)
	expectedSkippablePercentage := float64(2) / float64(3) * 100.0
	if runner.skippablePercentage != expectedSkippablePercentage {
		t.Errorf("Expected skippablePercentage=%.2f%%, got %.2f%%",
			expectedSkippablePercentage, runner.skippablePercentage)
	}

	// All discovered source files should remain in testFiles, while calculateFileWeights omits the fully skipped role_spec.rb.
	// The SuiteSourceFile paths should be normalized from "core/spec/..." to "spec/..." (CWD-relative).
	expectedFiles := map[string]bool{
		"spec/models/role_spec.rb":  true,
		"spec/models/order_spec.rb": true,
	}

	if len(runner.testFiles) != 2 {
		t.Fatalf("Expected 2 discovered test files, got %d: %v", len(runner.testFiles), runner.testFiles)
	}

	for file := range runner.testFiles {
		if !expectedFiles[file] {
			t.Errorf("Unexpected test file path %q", file)
		}
	}

	weightedFiles := runner.calculateFileWeights()
	if len(weightedFiles) != 1 {
		t.Fatalf("Expected 1 weighted test file (only order_spec.rb), got %d: %v", len(weightedFiles), weightedFiles)
	}
	if _, ok := weightedFiles["spec/models/order_spec.rb"]; !ok {
		t.Errorf("Expected weighted test files to contain only order_spec.rb, got %v", weightedFiles)
	}
}

func assertPlannerErrorCode(t *testing.T, err error, want errcode.Code) {
	t.Helper()
	if got := errcode.CodeOf(err); got != want {
		t.Fatalf("error code = %q, want %q; error: %v", got, want, err)
	}
}

func (m *MockFramework) Command() (string, []string) { return "test", nil }

func TestTestPlanner_SuiteSourceMappingConsistentAcrossDiscoveryModes(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, tc := range []struct {
		name         string
		mappedFile   string
		wantRunnable bool
	}{
		{name: "missing mapping", wantRunnable: true},
		{name: "matching mapping", mappedFile: "tests/test_case.py"},
		{name: "normalized matching mapping", mappedFile: "./tests/test_case.py"},
		{name: "stale mapping", mappedFile: "tests/old/test_case.py", wantRunnable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, full := range []bool{false, true} {
				t.Run(fmt.Sprintf("full=%t", full), func(t *testing.T) {
					planner := newTestPlannerWithDefaults()
					planner.testSuiteDurations = map[string]map[string]api.TestSuiteDurationInfo{
						"tests": {"test_case.py": {SourceFile: tc.mappedFile}},
					}
					matcher := newSkippableMatcher(api.Skippables{Suites: api.SkippableSuites{
						{Module: "tests", Suite: "test_case.py"}: true,
					}}, nil)
					fw := &MockFramework{FrameworkName: "pytest", SuiteSourceFiles: map[string]string{}}
					if full {
						err := planner.recordFullDiscoveryResults([]testoptimization.Test{
							{Module: "tests", Suite: "test_case.py", Name: "test_case", SuiteSourceFile: "tests/test_case.py"},
						}, discovery.TestFileSet{Pattern: "**/*.py"}, matcher, fw)
						if err != nil {
							t.Fatal(err)
						}
					} else {
						if err := planner.recordFastDiscoveryFallbackFiles([]string{"tests/test_case.py"}); err != nil {
							t.Fatal(err)
						}
						planner.recordSuiteLevelSkippables(matcher, fw)
					}
					planner.suitesBySourceFile = indexSuitesBySourceFile(planner.suiteAggregates)
					planner.testFileWeights = planner.calculateFileWeights()
					_, runnable := planner.testFileWeights["tests/test_case.py"]
					if runnable != tc.wantRunnable {
						t.Fatalf("runnable = %t, want %t (backend source %q)", runnable, tc.wantRunnable, tc.mappedFile)
					}
				})
			}
		})
	}
}
