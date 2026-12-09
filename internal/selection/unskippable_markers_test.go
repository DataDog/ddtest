package selection

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// installMarkerCollector replaces the collector fixture with one that also stands in for ddtest's pytest marker
// plugin. Like pytest, it loads the plugin only when PYTEST_ADDOPTS names it with -p and PYTHONPATH holds its
// module, and fails with exit status 4 when it can't, as pytest does for a plugin it can't import. When the plugin
// loads it writes markers.json, with @ROOT@ replaced by the working directory, as the plugin's report. Each run
// appends "plugin" or "plain" to discoveries.txt, and the run exits with the status in the file status, if any.
func installMarkerCollector(t *testing.T) {
	t.Helper()
	installCommandCollector(t, "0")
	planTestFile(t, "collector/python", `#!/bin/sh
if [ "$1" = -c ]; then case "$2" in *distributions*) cat packages.json > "$3";; *) cat runtime.json > "$3";; esac; exit 0; fi
loadable=
case " $PYTEST_ADDOPTS " in *" -p ddtest_unskippable_markers "*)
  old_ifs=$IFS; IFS=:
  for directory in $PYTHONPATH; do [ -f "$directory/ddtest_unskippable_markers.py" ] && loadable=1; done
  IFS=$old_ifs;;
esac
if [ -z "$loadable" ]; then
  echo plain >> discoveries.txt
  case " $PYTEST_ADDOPTS " in *" -p ddtest_unskippable_markers "*) echo "ImportError while loading plugin" >&2; exit 4;; esac
else
  echo plugin >> discoveries.txt
  if [ -f plugin-unloadable ]; then echo "ImportError while loading plugin" >&2; exit 4; fi
  if [ -f markers.json ]; then sed "s#@ROOT@#$PWD#g" markers.json > "$DDTEST_PYTEST_MARKERS_REPORT"; fi
fi
cat identities.json > "$DD_TEST_OPTIMIZATION_DISCOVERY_FILE"
exit $(cat status 2>/dev/null || echo 0)
`)
	require.NoError(t, os.Chmod("collector/python", 0755))
	// dd-trace-py's tests/conftest.py names the reason in a constant and marks only some tests with it.
	planTestFile(t, "tests/conftest.py", "ITR_UNSKIPPABLE_REASON = \"datadog_itr_unskippable\"\n")
	planTestFile(t, "tests/test_marked.py", "def test_marked(): pass\n")
	planTestFile(t, "identities.json",
		`{"module":"actual.module","suite":"actual-suite","name":"actual-test","suiteSourceFile":"tests/test_actual.py"}`+"\n"+
			`{"module":"marked.module","suite":"marked-suite","name":"marked-test","suiteSourceFile":"tests/test_marked.py"}`+"\n")
}

func collectMarkerFixture(t *testing.T) (Inventory, []string) {
	t.Helper()
	output := filepath.Join(t.TempDir(), "inventory.json.gz")
	require.NoError(t, newFixtureSelector(t).Collect(t.Context(), Options{Output: output}, io.Discard))
	runs, err := os.ReadFile("discoveries.txt")
	require.NoError(t, err)
	return readFixtureInventory(t, output), strings.Fields(string(runs))
}

func TestCollectionReadsUnskippableMarkersFromTheCollectedTests(t *testing.T) {
	planRepositoryFixture(t)
	planTestSettings(t)
	installMarkerCollector(t)
	planTestFile(t, "markers.json", `{"collected":true,"files":["@ROOT@/tests/test_actual.py","@ROOT@/tests/test_marked.py"],"unskippable":["@ROOT@/tests/test_marked.py"]}`)
	inventory, runs := collectMarkerFixture(t)
	require.Empty(t, inventory.Errors)
	require.Equal(t, []string{"tests/test_marked.py"}, inventory.UnskippableFiles)
	require.Equal(t, []string{"plugin"}, runs)
}

// Without a report it can use, collection falls back to the source checks, which keep every file under a conftest
// that names the reason runnable.
func TestCollectionFallsBackToTheSourceChecksWithoutAUsableMarkerReport(t *testing.T) {
	everything := []string{"tests/test_actual.py", "tests/test_marked.py"}
	for name, scenario := range map[string]struct {
		files  map[string]string
		runs   []string
		errors bool
	}{
		"the plugin loads but reports nothing": {runs: []string{"plugin"}},
		"collection never finishes":            {files: map[string]string{"markers.json": `{"collected":false}`}, runs: []string{"plugin"}},
		"the report misses a collected file": {files: map[string]string{
			"markers.json": `{"collected":true,"files":["@ROOT@/tests/test_marked.py"],"unskippable":["@ROOT@/tests/test_marked.py"]}`,
		}, runs: []string{"plugin"}},
		"pytest can't load the plugin": {files: map[string]string{"plugin-unloadable": ""}, runs: []string{"plugin", "plain"}},
		"collection fails after the plugin loaded": {files: map[string]string{"markers.json": `{"collected":false}`, "status": "2"},
			runs: []string{"plugin"}, errors: true},
	} {
		t.Run(name, func(t *testing.T) {
			planRepositoryFixture(t)
			planTestSettings(t)
			installMarkerCollector(t)
			for file, contents := range scenario.files {
				planTestFile(t, file, contents)
			}
			inventory, runs := collectMarkerFixture(t)
			require.Equal(t, scenario.runs, runs)
			if scenario.errors {
				// A failure after the plugin loaded is the command's own: it isn't collected again without it.
				require.Len(t, inventory.Errors, 1)
				require.Contains(t, inventory.Errors[0], "full discovery failed")
				return
			}
			require.Empty(t, inventory.Errors)
			require.Equal(t, everything, inventory.UnskippableFiles)
		})
	}
}
