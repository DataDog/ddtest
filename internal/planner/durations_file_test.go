package planner

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/DataDog/ddtest/internal/errcode"
	"github.com/DataDog/ddtest/internal/framework"
	"github.com/DataDog/ddtest/internal/settings"
	"github.com/DataDog/ddtest/internal/testoptimization"
	"github.com/DataDog/ddtest/internal/testoptimization/api"
	"github.com/stretchr/testify/require"
)

func writeDurationsFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "durations.json")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	return path
}

func useDurationsFile(t *testing.T, path string) {
	t.Helper()
	t.Cleanup(settings.Init)
	t.Setenv("DD_TEST_OPTIMIZATION_RUNNER_DURATIONS_FILE", path)
	settings.Init()
}

func TestReadDurationsFile(t *testing.T) {
	path := writeDurationsFile(t, `{"test_suites":{"networkx.algorithms.tests":{"test_mst.py":{"source_file":"networkx/algorithms/tests/test_mst.py","duration":{"p50":"42000000","p90":"50000000"}}}},"later_section":{"ignored":true}}`)

	file, err := readDurationsFile(path)

	require.NoError(t, err)
	require.Equal(t, map[string]map[string]api.TestSuiteDurationInfo{"networkx.algorithms.tests": {"test_mst.py": {
		SourceFile: "networkx/algorithms/tests/test_mst.py",
		Duration:   api.DurationPercentiles{P50: "42000000", P90: "50000000"},
	}}}, file.TestSuites)
}

func TestReadDurationsFileReadsTheFilesSection(t *testing.T) {
	path := writeDurationsFile(t, `{"files":{"tests/test_a.py":{"test_x":1500000000,"TestC::test_m":200000000}}}`)

	file, err := readDurationsFile(path)

	require.NoError(t, err)
	require.Nil(t, file.TestSuites)
	require.Nil(t, file.suiteDurations(), "a file with only files must leave suite durations to Datadog")
	require.Equal(t, map[string]map[string]int64{"tests/test_a.py": {"test_x": 1500000000, "TestC::test_m": 200000000}}, file.testDurations())
}

func TestReadDurationsFileRejectsUnusableFiles(t *testing.T) {
	for name, content := range map[string]string{
		"invalid JSON":       `{"test_suites":`,
		"not an object":      `[]`,
		"null":               `null`,
		"no section":         `{}`,
		"only unknown keys":  `{"tests":{}}`,
		"null test_suites":   `{"test_suites":null}`,
		"wrong suites shape": `{"test_suites":{"module":["suite"]}}`,
		"null module":        `{"test_suites":{"module":null}}`,
		"null suite":         `{"test_suites":{"module":{"suite":null}}}`,
		"null files":         `{"files":null}`,
		"wrong files shape":  `{"files":{"tests/test_a.py":["test_x"]}}`,
		"null file":          `{"files":{"tests/test_a.py":null}}`,
		"two granularities":  `{"files":{"tests/test_a.py":{"test_f":1,"test_f[1]":2}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := readDurationsFile(writeDurationsFile(t, content))
			require.Error(t, err)
		})
	}
	t.Run("missing file", func(t *testing.T) {
		_, err := readDurationsFile(filepath.Join(t.TempDir(), "missing.json"))
		require.Error(t, err)
	})
}

func TestTestPlanner_PreparePlanningData_DurationsFileInvalid(t *testing.T) {
	useDurationsFile(t, writeDurationsFile(t, `{}`))
	mockPlatform := &MockPlatform{
		PlatformName: "ruby",
		Tags:         map[string]string{"platform": "ruby"},
		Framework:    &MockFramework{FrameworkName: "rspec"},
	}
	client := &MockTestOptimizationClient{}
	planner := NewWithDependencies(mockPlatform, mockPlatform.Framework, client, newDefaultMockCIProviderDetector())

	err := planner.PreparePlanningData(t.Context())

	assertPlannerErrorCode(t, err, errcode.PlanDurationsFileInvalid)
	require.False(t, client.InitializeCalled, "planning went on past an invalid durations file")
}

func TestTestPlanner_PreparePlanningData_UsesDurationsFile(t *testing.T) {
	useDurationsFile(t, writeDurationsFile(t, `{"test_suites":{"rspec":{"TestSuite1":{"source_file":"test/file1_test.rb","duration":{"p50":"7000000","p90":"9000000"}}}}}`))
	mockFramework := &MockFramework{
		FrameworkName:    "rspec",
		TestPatternValue: "test/**/*_test.rb",
		TestFiles:        []string{"test/file1_test.rb"},
		Tests: []testoptimization.Test{
			{Module: "rspec", Suite: "TestSuite1", Name: "test1", SuiteSourceFile: "test/file1_test.rb"},
		},
	}
	mockPlatform := &MockPlatform{PlatformName: "ruby", Tags: map[string]string{"platform": "ruby"}, Framework: mockFramework}
	client := &MockTestOptimizationClient{
		Settings: testOptimizationSettings(true, true, false),
		Durations: map[string]map[string]api.TestSuiteDurationInfo{"rspec": {"TestSuite1": {
			SourceFile: "test/file1_test.rb",
			Duration:   api.DurationPercentiles{P50: "1000000000", P90: "1000000000"},
		}}},
	}
	planner := NewWithDependencies(mockPlatform, mockFramework, client, newDefaultMockCIProviderDetector())
	telemetryClient := newPlannerTelemetryClient()
	planner.telemetryClient = telemetryClient

	require.NoError(t, planner.PreparePlanningData(t.Context()))

	require.False(t, client.DurationsCalled, "planning fetched durations from Datadog with a durations file")
	weight, ok := planner.testFileWeight("test/file1_test.rb")
	require.True(t, ok)
	require.Equal(t, 7, weight, "file weight should come from the durations file's p50")
	report := planner.newPlanReportData(splitScore{})
	require.False(t, client.DurationsCalled, "the plan report fetched durations from Datadog with a durations file")
	require.Equal(t, testSuiteDurationsReport{Available: true, Modules: 1, Suites: 1, FromFile: true}, report.TestSuiteDurations)
	planner.recordPlanningTelemetry(splitSelection{})
	tags := []string{"platform:ruby", "framework:rspec", "test_skipping_mode:test", "discovery_mode:full", "tia_enabled:true"}
	require.Equal(t, float64(1), telemetryClient.value("ddtest.planning.test_file_durations", append(tags, "source:file")...))
	require.Zero(t, telemetryClient.value("ddtest.planning.test_file_durations", append(tags, "source:backend")...))
}

func TestTestPlanner_PreparePlanningData_FetchesSuiteDurationsWithOnlyFiles(t *testing.T) {
	useDurationsFile(t, writeDurationsFile(t, `{"files":{"test/file1_test.rb":{"test1":7000000}}}`))
	mockFramework := &MockFramework{
		FrameworkName:    "rspec",
		TestPatternValue: "test/**/*_test.rb",
		TestFiles:        []string{"test/file1_test.rb"},
		Tests: []testoptimization.Test{
			{Module: "rspec", Suite: "TestSuite1", Name: "test1", SuiteSourceFile: "test/file1_test.rb"},
		},
	}
	mockPlatform := &MockPlatform{PlatformName: "ruby", Tags: map[string]string{"platform": "ruby"}, Framework: mockFramework}
	client := &MockTestOptimizationClient{
		Settings: testOptimizationSettings(true, true, false),
		Durations: map[string]map[string]api.TestSuiteDurationInfo{"rspec": {"TestSuite1": {
			SourceFile: "test/file1_test.rb",
			Duration:   api.DurationPercentiles{P50: "1000000000", P90: "1000000000"},
		}}},
	}
	planner := NewWithDependencies(mockPlatform, mockFramework, client, newDefaultMockCIProviderDetector())

	require.NoError(t, planner.PreparePlanningData(t.Context()))

	require.True(t, client.DurationsCalled, "a durations file with only files must still fetch suite durations")
	weight, ok := planner.testFileWeight("test/file1_test.rb")
	require.True(t, ok)
	require.Equal(t, 1000, weight, "file weight should come from Datadog's p50")
}

func TestSuiteSelectionDoesNotReadTheDurationsFile(t *testing.T) {
	useDurationsFile(t, filepath.Join(t.TempDir(), "missing.json"))
	t.Chdir(t.TempDir())
	require.NoError(t, os.MkdirAll("tests", 0755))
	require.NoError(t, os.WriteFile("tests/test_new.py", []byte(""), 0644))
	client := &MockTestOptimizationClient{}

	result, err := selectDiscoveredTests(t.Context(), suiteTestRecords("tests/test_new.py"), framework.NewPytest(nil), nil, client)

	require.NoError(t, err)
	require.Equal(t, []string{"tests/test_new.py"}, result.RunnableFiles)
	require.True(t, client.DurationsCalled, "selection should keep its backend durations")
}
