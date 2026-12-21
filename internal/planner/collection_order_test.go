package planner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/DataDog/ddtest/internal/constants"
	"github.com/DataDog/ddtest/internal/settings"
	"github.com/DataDog/ddtest/internal/testoptimization"
	"github.com/spf13/viper"
)

func TestInCollectionOrder(t *testing.T) {
	order := map[string]int{"tests/test_z.py": 0, "tests/test_long.py": 1, "tests/test_a.py": 2}
	units := []string{
		"tests/test_a.py",
		"tests/test_new_b.py",
		"tests/test_long.py[10/12]",
		"tests/test_new_a.py",
		"tests/test_long.py[2/12]",
		"tests/test_z.py",
	}

	got := inCollectionOrder(units, order)

	want := []string{
		"tests/test_z.py",
		"tests/test_long.py[2/12]",
		"tests/test_long.py[10/12]",
		"tests/test_a.py",
		"tests/test_new_a.py",
		"tests/test_new_b.py",
	}
	if !slices.Equal(got, want) {
		t.Errorf("inCollectionOrder() = %v, want %v: a part keeps its file's place, by number, and files without one go last, by path", got, want)
	}
}

func TestSplitPartNumber(t *testing.T) {
	for unit, want := range map[string]int{
		"tests/test_a.py[2/3]":    2,
		"tests/test_a.py[12/13]":  12,
		"tests/test_a.py":         0,
		"tests/test_a.py::test_x": 0,
		"tests/test_a.py::t[1/2]": 0,
	} {
		if got := splitPartNumber(unit); got != want {
			t.Errorf("splitPartNumber(%q) = %d, want %d", unit, got, want)
		}
	}
}

// pytest runs its arguments in their order, and some tests depend on what ran
// before them: each runner lists its files in the order discovery collected
// them, whatever order placement by weight gave them.
func TestTestPlanner_Plan_ListsEachRunnersFilesInCollectionOrder(t *testing.T) {
	t.Chdir(t.TempDir())
	viper.Reset()
	t.Cleanup(func() { viper.Reset(); settings.Init() })
	t.Setenv("DD_TEST_OPTIMIZATION_RUNNER_MIN_PARALLELISM", "2")
	t.Setenv("DD_TEST_OPTIMIZATION_RUNNER_MAX_PARALLELISM", "2")
	t.Setenv("DD_TEST_OPTIMIZATION_RUNNER_REPORT_ENABLED", "false")
	settings.Init()
	collected := []string{"tests/test_z.py", "tests/test_a.py", "tests/test_m.py", "tests/test_b.py"}
	var tests []testoptimization.Test
	for _, file := range collected {
		tests = append(tests, testoptimization.Test{Module: "pytest", Suite: file, Name: "test_x", SuiteSourceFile: file})
	}
	mockFramework := &MockFramework{FrameworkName: "pytest", TestFiles: collected, Tests: tests}
	mockPlatform := &MockPlatform{
		PlatformName: "python",
		Tags:         map[string]string{"language": "python"},
		Framework:    mockFramework,
		TestLevel:    settings.TestSkippingLevelTest,
	}
	client := &MockTestOptimizationClient{Settings: testOptimizationSettings(true, true, false), Skippables: testSkippables(map[string]bool{})}
	planner := NewWithDependencies(mockPlatform, mockFramework, client, newDefaultMockCIProviderDetector())

	if err := planner.Plan(context.Background()); err != nil {
		t.Fatalf("Plan() error = %v", err)
	}

	// Equal weights place a and m on runner 0, then b and z on runner 1.
	assertFileContent(t, filepath.Join(constants.TestsSplitDir, "runner-0"), "tests/test_a.py\ntests/test_m.py\n")
	assertFileContent(t, filepath.Join(constants.TestsSplitDir, "runner-1"), "tests/test_z.py\ntests/test_b.py\n")
	assertFileContent(t, constants.TestFilesOutputPath, "tests/test_z.py\ntests/test_a.py\ntests/test_m.py\ntests/test_b.py\n")
}

// The parts of a split file keep its place in collection order.
func TestTestPlanner_Plan_KeepsTheSplitFilesPlaceInCollectionOrder(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("DD_TEST_OPTIMIZATION_RUNNER_FORCE_FULL_TEST_DISCOVERY", "true")
	if _, err := planPytestWithSplitFiles(t, "60s", 2, pytestLongFileDurations, func(f *MockFramework) {
		f.FullDiscoveryUnsupported = false
		f.Tests = []testoptimization.Test{
			{Module: "pytest", Suite: "tests/test_short.py", Name: "test_x", SuiteSourceFile: "tests/test_short.py"},
			{Module: "pytest", Suite: "tests/test_long.py", Name: "test_slow_one", SuiteSourceFile: "tests/test_long.py"},
		}
	}); err != nil {
		t.Fatalf("Plan() error = %v", err)
	}

	var runners []string
	for runner := range 2 {
		runners = append(runners, readRunnerSplit(t, runner))
	}
	slices.Sort(runners)
	want := []string{"tests/test_long.py\n", "tests/test_short.py\ntests/test_long.py::test_slow_one\n"}
	if !slices.Equal(runners, want) {
		t.Errorf("runners = %q, want %q: the short file was collected first", runners, want)
	}
}

func readRunnerSplit(t *testing.T, runner int) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(constants.TestsSplitDir, fmt.Sprintf("runner-%d", runner)))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// A CI node's sessions (--ci-node-workers) each run their files in the order
// of the node's list, which the plan wrote in collection order.
func TestTestPlanner_DistributeTestFiles_KeepsTheListsOrder(t *testing.T) {
	t.Chdir(t.TempDir())
	cache := testOptimizationPlanCache{
		TestFileWeights: map[string]int{"tests/test_slow.py": 10_000, "tests/test_a.py": 1, "tests/test_b.py": 1},
		SplitParts: map[string]splitPart{
			"tests/test_c.py[1/2]": {Weight: 1, Lines: []string{"tests/test_c.py::test_x"}},
			"tests/test_c.py[2/2]": {Weight: 1, Lines: []string{"tests/test_c.py"}},
		},
	}
	if err := testoptimization.NewCacheManager().StoreTestOptimizationPlanCache(cache); err != nil {
		t.Fatal(err)
	}

	result := newTestPlannerWithDefaults().DistributeTestFiles([]string{
		"tests/test_b.py",
		"tests/test_c.py::test_x",
		"tests/test_slow.py",
		"tests/test_c.py",
		"tests/test_a.py",
	}, 2)

	assertDistribution(t, result, [][]string{
		{"tests/test_slow.py"},
		{"tests/test_b.py", "tests/test_c.py::test_x", "tests/test_c.py", "tests/test_a.py"},
	})
}
