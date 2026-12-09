package planner

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/DataDog/ddtest/internal/constants"
	"github.com/DataDog/ddtest/internal/discovery"
	"github.com/DataDog/ddtest/internal/environment"
	"github.com/DataDog/ddtest/internal/settings"
	"github.com/DataDog/ddtest/internal/testoptimization"
	"github.com/DataDog/ddtest/internal/testoptimization/api"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

// collectedPlanFixture is a Python job whose files share basenames, take different times, and carry an unskippable
// marker, so a plan of it has several runners and keeps same-basename files apart.
var collectedPlanFixture = struct {
	files       []string
	durations   map[string]string
	unskippable string
}{
	files: []string{"tests/a/test_util.py", "tests/b/test_util.py", "tests/test_api.py", "tests/test_db.py",
		"tests/test_marked.py", "tests/test_models.py", "tests/test_slow.py", "tests/test_views.py"},
	durations: map[string]string{"test_slow.py": "9000000000", "test_db.py": "4000000000", "test_api.py": "3000000000",
		"test_models.py": "2000000000", "test_marked.py": "2000000000"},
	unskippable: "tests/test_marked.py",
}

func collectedPlanTests() []testoptimization.Test {
	tests := []testoptimization.Test{}
	for _, file := range collectedPlanFixture.files {
		for _, name := range []string{"test_one", "test_two"} {
			tests = append(tests, testoptimization.Test{Module: "tests", Suite: filepath.Base(file), Name: name, SuiteSourceFile: file})
		}
	}
	return tests
}

func collectedPlanClient(level settings.TestSkippingLevel) *MockTestOptimizationClient {
	skippables := api.NewSkippables()
	for _, test := range collectedPlanTests() {
		switch {
		case level == settings.TestSkippingLevelSuite && (test.Suite == "test_views.py" || test.Suite == "test_marked.py"):
			skippables.Suites[api.SkippableSuite{Module: test.Module, Suite: test.Suite}] = true
		case level == settings.TestSkippingLevelTest && (test.Suite == "test_views.py" || test.Suite == "test_marked.py" ||
			(test.Suite == "test_db.py" && test.Name == "test_one")):
			skippables.Tests[test.DatadogTestId()] = true
		}
	}
	durations := map[string]api.TestSuiteDurationInfo{}
	for _, file := range collectedPlanFixture.files {
		info := api.TestSuiteDurationInfo{SourceFile: file}
		info.Duration.P50 = collectedPlanFixture.durations[filepath.Base(file)]
		durations[filepath.Base(file)] = info
	}
	return &MockTestOptimizationClient{
		Settings:   testOptimizationSettings(true, true, false),
		Skippables: skippables,
		Durations:  map[string]map[string]api.TestSuiteDurationInfo{"tests": durations},
	}
}

// planFiles reads the files a plan writes for ddtest run: not the response caches, or the file discovery writes
// its tests to, which only discovery and its cache read.
func planFiles(t *testing.T) map[string]string {
	t.Helper()
	files := map[string]string{}
	skipped := []string{constants.RunnerCacheDir, filepath.Join(constants.PlanDirectory, "cache"), filepath.Dir(filepath.Clean(discovery.TestsFilePath))}
	require.NoError(t, filepath.WalkDir(constants.PlanDirectory, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || slices.ContainsFunc(skipped, func(dir string) bool { return strings.HasPrefix(path, dir+string(filepath.Separator)) }) {
			return err
		}
		data, err := os.ReadFile(path)
		files[path] = string(data)
		return err
	}))
	return files
}

func planCollectedFixture(t *testing.T, level settings.TestSkippingLevel, collected bool) (map[string]string, *MockFramework) {
	t.Helper()
	require.NoError(t, os.RemoveAll(constants.PlanDirectory))
	fw := &MockFramework{FrameworkName: "pytest", Tests: collectedPlanTests(), TestFiles: collectedPlanFixture.files,
		UnskippableFiles: map[string]bool{collectedPlanFixture.unskippable: true}}
	mockPlatform := &MockPlatform{PlatformName: "python", Tags: map[string]string{
		constants.OSPlatform: "linux", constants.OSArchitecture: "x86_64", constants.OSVersion: "6.8", constants.RuntimeName: "CPython", constants.RuntimeVersion: "3.12.9",
	}, Framework: fw, TestLevel: level}
	plan := NewWithDependencies(mockPlatform, fw, collectedPlanClient(level), newDefaultMockCIProviderDetector())
	if collected {
		// Live planning would discover these tests; the collected ones must give the same plan without discovery.
		discovering := &MockFramework{FrameworkName: "pytest", Err: os.ErrInvalid, TestPatternValue: "["}
		mockPlatform.Framework, mockPlatform.TestLevel = discovering, settings.TestSkippingLevelTest
		plan = NewWithDependencies(mockPlatform, discovering, collectedPlanClient(level), newDefaultMockCIProviderDetector())
		plan.WithCollectedTests(CollectedTests{Tests: collectedPlanTests(), UnskippableFiles: []string{collectedPlanFixture.unskippable}, TestSkippingLevel: level})
		fw = discovering
	}
	require.NoError(t, plan.Plan(t.Context()))
	return planFiles(t), fw
}

func TestPlanFromCollectedTestsEqualsPlanWithLiveDiscovery(t *testing.T) {
	for _, level := range []settings.TestSkippingLevel{settings.TestSkippingLevelSuite, settings.TestSkippingLevelTest} {
		t.Run(level.String(), func(t *testing.T) {
			t.Chdir(t.TempDir())
			environment.ResetCITags()
			t.Cleanup(environment.ResetCITags)
			// Values another test set directly would win over the environment.
			viper.Reset()
			t.Cleanup(func() { viper.Reset(); settings.Init() })
			t.Setenv("DD_TEST_OPTIMIZATION_RUNNER_MIN_PARALLELISM", "1")
			t.Setenv("DD_TEST_OPTIMIZATION_RUNNER_MAX_PARALLELISM", "4")
			t.Setenv("DD_TEST_OPTIMIZATION_RUNNER_CI_JOB_OVERHEAD", "0s")
			t.Setenv("DD_TEST_OPTIMIZATION_RUNNER_REPORT_ENABLED", "false")
			settings.Init()

			live, liveFramework := planCollectedFixture(t, level, false)
			fromCollected, discovering := planCollectedFixture(t, level, true)

			require.Equal(t, live, fromCollected)
			require.Empty(t, discovering.DiscoverTestsFiles, "planning from collected tests must not discover them")
			if level == settings.TestSkippingLevelTest {
				require.NotEmpty(t, liveFramework.DiscoverTestsFiles, "live planning at test level runs full discovery")
			}
			// The fixture must exercise splitting: several runners, with the same-basename files apart.
			require.NotEqual(t, "1", live[constants.ParallelRunnersOutputPath])
			for path, runner := range live {
				if strings.HasPrefix(path, constants.TestsSplitDir) {
					require.False(t, strings.Contains(runner, "tests/a/test_util.py") && strings.Contains(runner, "tests/b/test_util.py"), runner)
				}
			}
			require.Contains(t, live[constants.TestFilesOutputPath], collectedPlanFixture.unskippable)
			require.NotContains(t, live[constants.TestFilesOutputPath], "tests/test_views.py")
		})
	}
}

func TestPlanReportSaysTheTestsWereCollected(t *testing.T) {
	tp := newTestPlannerWithDefaults()
	tp.recordDiscoveryReport(discoveryModeFull, discoveryCacheResult{}, 0)
	var report bytes.Buffer
	printDiscoveryPlanningReport(&report, tp.newPlanningReport().Discovery)
	require.NotContains(t, report.String(), "Source:")

	tp.WithCollectedTests(CollectedTests{})
	report.Reset()
	printDiscoveryPlanningReport(&report, tp.newPlanningReport().Discovery)
	require.Contains(t, report.String(), "Source: collected tests; discovery did not run")
}
