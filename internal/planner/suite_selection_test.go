package planner

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/DataDog/ddtest/internal/environment"
	"github.com/DataDog/ddtest/internal/framework"
	"github.com/DataDog/ddtest/internal/settings"
	"github.com/DataDog/ddtest/internal/testoptimization"
	"github.com/DataDog/ddtest/internal/testoptimization/api"
	"github.com/stretchr/testify/require"
)

func TestSuiteSelectionKeepsNewAndUnskippableFiles(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.Mkdir("tests", 0755))
	for _, name := range []string{"test_old.py", "test_new.py", "test_marked.py"} {
		content := "raise AssertionError('must not import')\n"
		if name == "test_marked.py" {
			content += "# datadog_itr_unskippable\n"
		}
		require.NoError(t, os.WriteFile("tests/"+name, []byte(content), 0644))
	}
	client := &MockTestOptimizationClient{
		Settings: testOptimizationSettings(true, true, false),
		Skippables: api.Skippables{Suites: api.SkippableSuites{
			{Module: "tests", Suite: "test_old.py"}:     true,
			{Module: "tests", Suite: "test_marked.py"}:  true,
			{Module: "tests", Suite: "test_deleted.py"}: true,
		}},
		Durations: map[string]map[string]api.TestSuiteDurationInfo{"tests": {
			"test_old.py":     {SourceFile: "tests/test_old.py"},
			"test_marked.py":  {SourceFile: "tests/test_marked.py"},
			"test_deleted.py": {SourceFile: "tests/test_deleted.py"},
		}},
	}
	fw := &collectionCountingPytest{Framework: framework.NewPytest(nil)}
	selected, err := selectDiscoveredTests(t.Context(), suiteTestRecords("tests/test_old.py", "tests/test_new.py", "tests/test_marked.py"), fw, nil, client)
	require.NoError(t, err)
	require.Equal(t, []string{"tests/test_marked.py", "tests/test_new.py"}, selected.RunnableFiles)
	require.Equal(t, 1, selected.UnskippableSuites)
	require.Zero(t, fw.collections.Load())
	require.NoDirExists(t, ".testoptimization")
}

func TestSuiteSelectionWithoutSettingsRunsAllFiles(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.MkdirAll("tests", 0755))
	require.NoError(t, os.WriteFile("tests/test_new.py", []byte(""), 0644))
	files := []string{"tests/test_new.py"}
	result, err := selectDiscoveredTests(t.Context(), suiteTestRecords(files...), framework.NewPytest(nil), nil, &MockTestOptimizationClient{})
	require.NoError(t, err)
	require.Equal(t, files, result.RunnableFiles)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = selectDiscoveredTests(ctx, suiteTestRecords(files...), framework.NewPytest(nil), nil, nil)
	require.ErrorIs(t, err, context.Canceled)
}

func TestSuiteSelectionHonorsSkippingControls(t *testing.T) {
	for _, control := range []struct{ key, value string }{
		{"DD_CIVISIBILITY_ITR_ENABLED", "false"},
		{"DD_CIVISIBILITY_ITR_ENABLED", "0"},
		{"_DD_CIVISIBILITY_ITR_PREVENT_TEST_SKIPPING", "true"},
		{"_DD_CIVISIBILITY_ITR_PREVENT_TEST_SKIPPING", "1"},
		{"_DD_CIVISIBILITY_ITR_PREVENT_TEST_SKIPPING", "unresolved"},
	} {
		t.Run(control.key+control.value, func(t *testing.T) {
			t.Chdir(t.TempDir())
			require.NoError(t, os.MkdirAll("tests", 0755))
			require.NoError(t, os.WriteFile("tests/test_case.py", []byte(""), 0644))
			files := []string{"tests/test_case.py"}
			controls := map[string]string{control.key: control.value}
			client := &MockTestOptimizationClient{
				Settings:   testOptimizationSettings(true, true, false),
				Skippables: api.Skippables{Suites: api.SkippableSuites{{Module: "tests", Suite: "test_case.py"}: true}},
			}
			result, err := selectDiscoveredTests(t.Context(), suiteTestRecords(files...), framework.NewPytest(nil), controls, client)
			require.NoError(t, err)
			require.Equal(t, files, result.RunnableFiles)
		})
	}
}

func TestSuiteSelectionRetainsAttemptToFixSuites(t *testing.T) {
	for _, mode := range []string{"atf", "ordinary", "unavailable"} {
		t.Run(mode, func(t *testing.T) {
			t.Chdir(t.TempDir())
			require.NoError(t, os.Mkdir("tests", 0755))
			require.NoError(t, os.WriteFile("tests/test_case.py", []byte("raise AssertionError('must not import')\n"), 0644))
			client := &MockTestOptimizationClient{
				Settings:   testOptimizationSettings(true, true, true),
				Skippables: api.Skippables{Suites: api.SkippableSuites{{Module: "tests", Suite: "test_case.py"}: true}},
				Durations:  map[string]map[string]api.TestSuiteDurationInfo{"tests": {"test_case.py": {SourceFile: "tests/test_case.py"}}},
			}
			if mode != "unavailable" {
				client.TestManagementTests = &api.TestManagementTestsResponseDataModules{Modules: map[string]api.TestManagementTestsResponseDataSuites{
					"tests": {Suites: map[string]api.TestManagementTestsResponseDataTests{"test_case.py": {Tests: map[string]api.TestManagementTestsResponseDataTestProperties{
						"test_case": {Properties: api.TestManagementTestsResponseDataTestPropertiesAttributes{AttemptToFix: mode == "atf"}},
					}}}},
				}}
			}
			result, err := selectDiscoveredTests(t.Context(), suiteTestRecords("tests/test_case.py"), framework.NewPytest(nil), nil, client)
			require.NoError(t, err)
			if mode == "ordinary" {
				require.Empty(t, result.RunnableFiles)
			} else {
				require.Equal(t, []string{"tests/test_case.py"}, result.RunnableFiles)
			}
			require.Len(t, client.Skippables.Suites, 1)
		})
	}
}

func suiteTestRecords(files ...string) []testoptimization.Test {
	tests := make([]testoptimization.Test, 0, len(files))
	for _, file := range files {
		tests = append(tests, testoptimization.Test{Module: "tests", Suite: filepath.Base(file), Name: "test_case", SuiteSourceFile: file})
	}
	return tests
}

func TestSuiteSelectionUsesCollectedIdentity(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.MkdirAll("tests", 0755))
	require.NoError(t, os.WriteFile("tests/check_custom.py", []byte(""), 0644))
	tests := []testoptimization.Test{{Module: "actual.module", Suite: "actual-suite", Name: "parametrized-case", SuiteSourceFile: "tests/check_custom.py"}}
	client := &MockTestOptimizationClient{Settings: testOptimizationSettings(true, true, false), Skippables: api.Skippables{Suites: api.SkippableSuites{{Module: "guessed.module", Suite: "check_custom.py"}: true}}, Durations: map[string]map[string]api.TestSuiteDurationInfo{"guessed.module": {"check_custom.py": {SourceFile: "tests/check_custom.py"}}}}
	result, err := selectDiscoveredTests(t.Context(), tests, framework.NewPytest(nil), nil, client)
	require.NoError(t, err)
	require.Equal(t, []string{"tests/check_custom.py"}, result.RunnableFiles)
	client.Skippables.Suites = api.SkippableSuites{{Module: "actual.module", Suite: "actual-suite"}: true}
	client.Durations = map[string]map[string]api.TestSuiteDurationInfo{"actual.module": {"actual-suite": {SourceFile: "tests/check_custom.py"}}}
	result, err = selectDiscoveredTests(t.Context(), tests, framework.NewPytest(nil), nil, client)
	require.NoError(t, err)
	require.Empty(t, result.RunnableFiles)
}

func TestSuiteSelectionUsesMarkersFoundAtCollection(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.Mkdir("tests", 0755))
	files := []string{"tests/test_old.py", "tests/test_marked.py"}
	for _, file := range files {
		require.NoError(t, os.WriteFile(file, []byte("raise AssertionError('must not import')\n"), 0644))
	}
	newClient := func() *MockTestOptimizationClient {
		return &MockTestOptimizationClient{
			Settings: testOptimizationSettings(true, true, false),
			Skippables: api.Skippables{Suites: api.SkippableSuites{
				{Module: "tests", Suite: "test_old.py"}:    true,
				{Module: "tests", Suite: "test_marked.py"}: true,
			}},
			Durations: map[string]map[string]api.TestSuiteDurationInfo{"tests": {
				"test_old.py":    {SourceFile: "tests/test_old.py"},
				"test_marked.py": {SourceFile: "tests/test_marked.py"},
			}},
		}
	}
	for _, scenario := range []struct {
		name     string
		marked   []string
		runnable []string
	}{
		{"collected marker without a marker in the file", []string{"./tests/test_marked.py"}, []string{"tests/test_marked.py"}},
		{"no markers found", []string{}, []string{}},
		{"markers not checked", nil, files},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			fw := WithUnskippableFiles(framework.NewPytest(nil), scenario.marked)
			result, err := selectDiscoveredTests(t.Context(), suiteTestRecords(files...), fw, nil, newClient())
			require.NoError(t, err)
			require.ElementsMatch(t, scenario.runnable, result.RunnableFiles)
		})
	}
}

func TestSuiteSelectionPolicyIgnoresTheProcessEnvironment(t *testing.T) {
	t.Setenv("DD_CIVISIBILITY_ITR_ENABLED", "false")
	require.Empty(t, SkippingControlReason(nil))
	require.Contains(t, SkippingControlReason(map[string]string{"DD_CIVISIBILITY_ITR_ENABLED": "false"}), "worker skipping disabled")
}

// TestPlanAndSelectDecideTheSame runs the same collected tests and backend data through planning and through
// selection, which must keep the same files runnable. With TIA skipping on, selection has every test identity,
// so it is compared with planning that has them too (full discovery). With TIA skipping off, it is compared
// with default planning, which skips nothing; at test level planning always runs full discovery, which can
// finish before the settings cancel it, so that case is compared at suite level only. At test level,
// skippables name parametrized tests by their parameters, and a file runs while one of its tests is not
// skippable.
func TestPlanAndSelectDecideTheSame(t *testing.T) {
	files := []string{"tests/test_disabled.py", "tests/test_fix.py", "tests/test_marked.py", "tests/test_new.py", "tests/test_old.py", "tests/test_param.py", "tests/test_partial.py"}
	tests := suiteTestRecords("tests/test_disabled.py", "tests/test_fix.py", "tests/test_marked.py", "tests/test_new.py", "tests/test_old.py")
	for _, file := range []string{"tests/test_param.py", "tests/test_partial.py"} {
		for _, parameters := range []string{`{"arguments":{"value":"a"}}`, `{"arguments":{"value":"b"}}`} {
			tests = append(tests, testoptimization.Test{Module: "tests", Suite: filepath.Base(file), Name: "test_case", Parameters: parameters, SuiteSourceFile: file})
		}
	}
	newClient := func(level settings.TestSkippingLevel, tiaEnabled bool) *MockTestOptimizationClient {
		skippables := api.NewSkippables()
		switch level {
		case settings.TestSkippingLevelSuite:
			for _, file := range []string{"tests/test_old.py", "tests/test_fix.py", "tests/test_marked.py"} {
				skippables.Suites[api.SkippableSuite{Module: "tests", Suite: filepath.Base(file)}] = true
			}
		case settings.TestSkippingLevelTest:
			for _, test := range tests {
				if test.Suite == "test_old.py" || test.Suite == "test_fix.py" || test.Suite == "test_marked.py" || test.Suite == "test_param.py" ||
					(test.Suite == "test_partial.py" && strings.Contains(test.Parameters, `"a"`)) {
					skippables.Tests[test.DatadogTestId()] = true
				}
			}
		}
		property := func(attributes api.TestManagementTestsResponseDataTestPropertiesAttributes) api.TestManagementTestsResponseDataTests {
			return api.TestManagementTestsResponseDataTests{Tests: map[string]api.TestManagementTestsResponseDataTestProperties{"test_case": {Properties: attributes}}}
		}
		durations := map[string]api.TestSuiteDurationInfo{}
		for _, file := range files {
			durations[filepath.Base(file)] = api.TestSuiteDurationInfo{SourceFile: file}
		}
		return &MockTestOptimizationClient{
			Settings:   testOptimizationSettings(tiaEnabled, tiaEnabled, true),
			Skippables: skippables,
			Durations:  map[string]map[string]api.TestSuiteDurationInfo{"tests": durations},
			TestManagementTests: &api.TestManagementTestsResponseDataModules{Modules: map[string]api.TestManagementTestsResponseDataSuites{
				"tests": {Suites: map[string]api.TestManagementTestsResponseDataTests{
					"test_fix.py":      property(api.TestManagementTestsResponseDataTestPropertiesAttributes{AttemptToFix: true}),
					"test_disabled.py": property(api.TestManagementTestsResponseDataTestPropertiesAttributes{Disabled: true}),
				}},
			}},
		}
	}
	for _, scenario := range []struct {
		name       string
		level      settings.TestSkippingLevel
		tiaEnabled bool
		controls   map[string]string
		runnable   []string
	}{
		{"TIA enabled", settings.TestSkippingLevelSuite, true, nil, []string{"tests/test_fix.py", "tests/test_marked.py", "tests/test_new.py", "tests/test_param.py", "tests/test_partial.py"}},
		{"TIA enabled at test level", settings.TestSkippingLevelTest, true, nil, []string{"tests/test_fix.py", "tests/test_marked.py", "tests/test_new.py", "tests/test_partial.py"}},
		{"TIA disabled by settings", settings.TestSkippingLevelSuite, false, nil, files},
		{"TIA disabled by a control", settings.TestSkippingLevelSuite, true, map[string]string{"DD_CIVISIBILITY_ITR_ENABLED": "false"}, files},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			require.NoError(t, os.Mkdir("tests", 0755))
			for _, file := range files {
				require.NoError(t, os.WriteFile(file, []byte("raise AssertionError('must not import')\n"), 0644))
			}
			for key, value := range scenario.controls {
				t.Setenv(key, value)
			}
			environment.ResetCITags()
			t.Cleanup(environment.ResetCITags)
			setPlannerForceFullTestDiscovery(t, scenario.tiaEnabled && scenario.controls == nil)
			fw := &MockFramework{FrameworkName: "pytest", Tests: tests, TestFiles: files, UnskippableFiles: map[string]bool{"tests/test_marked.py": true}}
			mockPlatform := &MockPlatform{PlatformName: "python", Tags: map[string]string{"platform": "python"}, Framework: fw, TestLevel: scenario.level}
			plan := NewWithDependencies(mockPlatform, fw, newClient(scenario.level, scenario.tiaEnabled), newDefaultMockCIProviderDetector())
			require.NoError(t, plan.PreparePlanningData(t.Context()))
			planned := slices.Sorted(maps.Keys(plan.testFileWeights))

			selected, err := selectDiscoveredTests(t.Context(), tests, WithUnskippableFiles(fw, []string{"tests/test_marked.py"}), scenario.controls, newClient(scenario.level, scenario.tiaEnabled))
			require.NoError(t, err)

			require.Equal(t, scenario.runnable, planned, "plan")
			require.Equal(t, planned, selected.RunnableFiles, "select")
		})
	}
}

func TestSuiteSelectionKeepsFilesFilteredByRunnerExclusions(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.MkdirAll("tests", 0755))
	require.NoError(t, os.WriteFile("tests/test_new.py", []byte(""), 0644))
	t.Setenv("DD_TEST_OPTIMIZATION_RUNNER_TESTS_EXCLUDE_PATTERN", "tests/**")
	settings.Init()
	t.Cleanup(settings.Init)
	result, err := selectDiscoveredTests(t.Context(), suiteTestRecords("tests/test_new.py"), framework.NewPytest(nil), nil, &MockTestOptimizationClient{})
	require.NoError(t, err)
	require.Equal(t, []string{"tests/test_new.py"}, result.RunnableFiles)
}
