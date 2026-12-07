package selection

import (
	"encoding/json"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DataDog/ddtest/internal/testoptimization"
	"github.com/stretchr/testify/require"
)

// skippableTests is a Datadog response that makes tests skippable at test level.
func skippableTests(t *testing.T, tests ...testoptimization.Test) string {
	t.Helper()
	data := []map[string]any{}
	for _, test := range tests {
		data = append(data, map[string]any{"type": "test", "attributes": map[string]any{"suite": test.Suite, "name": test.Name,
			"parameters": test.Parameters, "configurations": map[string]string{"test.bundle": test.Module}}})
	}
	response, err := json.Marshal(map[string]any{"data": data})
	require.NoError(t, err)
	return string(response)
}

// requestedTestLevel is the test level a skippable request asks about.
func requestedTestLevel(request map[string]any) string {
	data, _ := request["data"].(map[string]any)
	attributes, _ := data["attributes"].(map[string]any)
	level, _ := attributes["test_level"].(string)
	return level
}

// requestedTestLevels are the levels of the skippable requests the backend received.
func (b *skippableBackend) requestedTestLevels() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	levels := []string{}
	for _, request := range b.skippable {
		levels = append(levels, requestedTestLevel(request))
	}
	return levels
}

// suiteResponse makes the collector fixture's suite skippable at suite level.
const suiteResponse = `{"data":[{"type":"suite","attributes":{"suite":"actual-suite","configurations":{"test.bundle":"actual.module"}}}]}`

func TestSelectAsksForSkippablesAtTheCommandsTestLevel(t *testing.T) {
	for _, scenario := range []struct {
		name     string
		mode     string
		level    string
		decision string
	}{
		// The fixture's test is skippable at test level only; at suite level Datadog answers with no suite.
		{"tracer at test level", "false", "test", "skip"},
		{"tracer at suite level", "true", "suite", "run"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			backend := newSkippableBackend(t)
			backend.byLevel = map[string]string{"test": skippableTests(t, testoptimization.Test{Module: "actual.module", Suite: "actual-suite", Name: "actual-test"})}
			t.Setenv("_DD_CIVISIBILITY_ITR_SUITE_MODE", scenario.mode)
			planRepositoryFixture(t)
			planTestSettings(t)
			installCommandCollector(t, "0")
			var output strings.Builder
			require.NoError(t, newFixtureSelector(t).Select(t.Context(), Options{Output: "selection.json"}, &output))
			var selection catalogSelection
			require.NoError(t, json.Unmarshal([]byte(output.String()), &selection))
			require.Equal(t, []string{scenario.level}, backend.requestedTestLevels())
			require.Equal(t, scenario.level, selection.TestLevel)
			require.Equal(t, scenario.level, selection.Commands[0].TestLevel)
			require.Equal(t, scenario.decision, selection.Commands[0].Decision, selection.Commands[0].Reason)
		})
	}
}

func TestCollectRecordsTheTestLevel(t *testing.T) {
	for _, scenario := range []struct {
		name    string
		mode    string
		options Options
		level   string
	}{
		{"default", "", Options{}, "suite"},
		{"tracer at test level", "false", Options{}, "test"},
		{"explicit test level", "true", Options{TestSkippingLevel: "test"}, "test"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			if scenario.mode != "" {
				t.Setenv("_DD_CIVISIBILITY_ITR_SUITE_MODE", scenario.mode)
			}
			planRepositoryFixture(t)
			planTestSettings(t)
			installCommandCollector(t, "0")
			scenario.options.Output = filepath.Join(t.TempDir(), "inventory.json.gz")
			require.NoError(t, newFixtureSelector(t).Collect(t.Context(), scenario.options, io.Discard))
			require.Equal(t, scenario.level, readFixtureInventory(t, scenario.options.Output).Datadog.TestLevel)
		})
	}
}

// testLevelInventory writes the fixture's inventory at test level with tests, and returns its path.
func testLevelInventory(t *testing.T, path string, tests []testoptimization.Test) string {
	t.Helper()
	inventory := readFixtureInventory(t, path)
	inventory.Datadog.TestLevel = "test"
	inventory.Tests = tests
	file := filepath.Join(t.TempDir(), "inventory.json")
	writeFixtureInventory(t, file, inventory)
	return file
}

func TestSelectDecidesAtTestLevelFromAnInventory(t *testing.T) {
	backend := newSkippableBackend(t)
	path, _ := collectFixtureInventory(t)
	leaveCheckout(t)
	first := testoptimization.Test{Module: "actual.module", Suite: "actual-suite", Name: "test_first", SuiteSourceFile: "tests/test_actual.py"}
	second := testoptimization.Test{Module: "actual.module", Suite: "actual-suite", Name: "test_second", SuiteSourceFile: "tests/test_actual.py"}
	other := testoptimization.Test{Module: "actual.module", Suite: "other-suite", Name: "test_other", SuiteSourceFile: "tests/test_other.py"}
	parametrized := func(value string) testoptimization.Test {
		return testoptimization.Test{Module: "actual.module", Suite: "actual-suite", Name: "test_value",
			Parameters: `{"arguments": {"value": "` + value + `"}, "metadata": {}}`, SuiteSourceFile: "tests/test_actual.py"}
	}
	for _, scenario := range []struct {
		name      string
		tests     []testoptimization.Test
		skippable []testoptimization.Test
		decision  string
		reason    string
		runnable  []string
	}{
		{name: "all tests skippable", tests: []testoptimization.Test{first, second, other}, skippable: []testoptimization.Test{first, second, other},
			decision: "skip", reason: "all current tests skippable", runnable: []string{}},
		{name: "one test not skippable", tests: []testoptimization.Test{first, second, other}, skippable: []testoptimization.Test{first, other},
			decision: "run", reason: "runnable tests", runnable: []string{"tests/test_actual.py"}},
		{name: "parametrized tests matched by their parameters", tests: []testoptimization.Test{parametrized("a"), parametrized("b")},
			skippable: []testoptimization.Test{parametrized("a"), parametrized("b")}, decision: "skip", reason: "all current tests skippable", runnable: []string{}},
		{name: "a parametrized test with other parameters", tests: []testoptimization.Test{parametrized("a"), parametrized("b")},
			skippable: []testoptimization.Test{parametrized("a"), parametrized("c")}, decision: "run", reason: "runnable tests", runnable: []string{"tests/test_actual.py"}},
		{name: "a suite-level skippable does not apply", tests: []testoptimization.Test{first}, decision: "run", reason: "runnable tests",
			runnable: []string{"tests/test_actual.py"}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			backend.skippable = nil
			// The fixture's suite is skippable at suite level, which a test-level command doesn't ask about.
			backend.byLevel = map[string]string{"test": skippableTests(t, scenario.skippable...), "suite": suiteResponse}
			selection, err := selectFromInventories(t, testLevelInventory(t, path, scenario.tests))
			require.NoError(t, err)
			require.Equal(t, []string{"test"}, backend.requestedTestLevels())
			require.Equal(t, scenario.decision, selection.Commands[0].Decision)
			require.Equal(t, scenario.reason, selection.Commands[0].Reason)
			require.Equal(t, scenario.runnable, selection.Commands[0].RunnableFiles)
			require.Equal(t, scenario.decision, selection.Jobs[0].Decision)
		})
	}

	t.Run("unskippable marker", func(t *testing.T) {
		inventory := readFixtureInventory(t, testLevelInventory(t, path, []testoptimization.Test{first}))
		inventory.UnskippableFiles = []string{"tests/test_actual.py"}
		writeFixtureInventory(t, "marked.json", inventory)
		backend.byLevel = map[string]string{"test": skippableTests(t, first)}
		selection, err := selectFromInventories(t, "marked.json")
		require.NoError(t, err)
		require.Equal(t, "run", selection.Commands[0].Decision)
		require.Equal(t, "unskippable suites require execution", selection.Commands[0].Reason)
	})

	t.Run("commands at both levels", func(t *testing.T) {
		backend.skippable = nil
		backend.byLevel = map[string]string{"test": skippableTests(t, first), "suite": suiteResponse}
		suiteLevel := readFixtureInventory(t, path)
		suiteLevel.Identity.Job = "suite-job"
		writeFixtureInventory(t, "suite.json", suiteLevel)
		selection, err := selectFromInventories(t, testLevelInventory(t, path, []testoptimization.Test{first}), "suite.json")
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"test", "suite"}, backend.requestedTestLevels(), "each level has its own request")
		require.Equal(t, "mixed", selection.TestLevel)
		require.Equal(t, []string{"skip", "skip"}, []string{selection.Commands[0].Decision, selection.Commands[1].Decision})
		require.Equal(t, []string{"test", "suite"}, []string{selection.Commands[0].TestLevel, selection.Commands[1].TestLevel})
	})
}
