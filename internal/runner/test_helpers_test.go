package runner

import (
	"bytes"
	"context"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"testing"

	"github.com/DataDog/ddtest/internal/discovery"
	"github.com/DataDog/ddtest/internal/framework"
	"github.com/DataDog/ddtest/internal/platform"
	"github.com/DataDog/ddtest/internal/settings"
	"github.com/DataDog/ddtest/internal/testoptimization"
)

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

type MockPlatform struct {
	platform.Platform
	PlatformName    string
	Tags            map[string]string
	TagsErr         error
	Framework       framework.Framework
	TestLevel       settings.TestSkippingLevel
	UnixSocket      bool
	SanityCheckFunc func(context.Context, map[string]string) error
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
	if m.SanityCheckFunc != nil {
		return m.SanityCheckFunc(ctx, env)
	}
	return nil
}

func (m *MockPlatform) TestSkippingLevel() settings.TestSkippingLevel {
	if m.TestLevel == "" {
		return settings.TestSkippingLevelTest
	}
	return m.TestLevel
}

func (m *MockPlatform) ReachesAgentOnUnixSocket() bool {
	return m.UnixSocket
}

type MockFramework struct {
	ExecutionPlatform        framework.PlatformEnvironment
	FrameworkName            string
	TestPatternValue         string
	Tests                    []testoptimization.Test
	Err                      error
	DiscoverTestsErr         error
	RunTestsCalls            []RunTestsCall
	FullDiscoveryUnsupported bool
	SuiteSourceFiles         map[string]string
	UnskippableFiles         map[string]bool
	mu                       sync.Mutex
}

type RunTestsCall struct {
	TestFiles []string
	EnvMap    map[string]string
	Context   context.Context
}

func (m *MockFramework) Name() string {
	return m.FrameworkName
}

func (m *MockFramework) Detect(string) (bool, error) {
	return true, nil
}

func (m *MockFramework) TestPattern() string {
	return m.TestPatternValue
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

func (m *MockFramework) DiscoverTests(ctx context.Context, testFiles discovery.TestFileSet) ([]testoptimization.Test, error) {
	if m.DiscoverTestsErr != nil {
		return nil, m.DiscoverTestsErr
	}
	return m.Tests, m.Err
}

func (m *MockFramework) RunTests(ctx context.Context, testFiles []string, envMap map[string]string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.RunTestsCalls = append(m.RunTestsCalls, RunTestsCall{
		TestFiles: slices.Clone(testFiles),
		EnvMap:    maps.Clone(envMap),
		Context:   ctx,
	})
	return m.Err
}

func (m *MockFramework) Platform() framework.PlatformEnvironment {
	if m.ExecutionPlatform != nil {
		return m.ExecutionPlatform
	}
	return &MockPlatform{}
}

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

type roundRobinTestPlanner struct{}

func (roundRobinTestPlanner) DistributeTestFiles(testFiles []string, parallelRunners int) [][]string {
	if parallelRunners <= 0 {
		parallelRunners = 1
	}

	groups := make([][]string, parallelRunners)
	for i := range groups {
		groups[i] = []string{}
	}
	for index, testFile := range testFiles {
		groups[index%parallelRunners] = append(groups[index%parallelRunners], testFile)
	}
	return groups
}

func (m *MockFramework) Command() (string, []string) { return "test", nil }
