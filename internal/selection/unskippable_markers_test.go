package selection

import (
	"io"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// installMarkedCollector replaces the collector fixture's discovery report with one test in tests/test_actual.py
// and one in tests/test_marked.py, each line followed by the given unskippable fields ("" leaves the field out), as
// ddtrace's discovery writes them. tests/conftest.py names the reason in a constant and marks only some tests, as
// dd-trace-py's does, so the source checks keep every file under it runnable.
func installMarkedCollector(t *testing.T, actual, marked string) {
	t.Helper()
	installCommandCollector(t, "0")
	planTestFile(t, "tests/conftest.py", "ITR_UNSKIPPABLE_REASON = \"datadog_itr_unskippable\"\n")
	planTestFile(t, "tests/test_marked.py", "def test_marked(): pass\n")
	planTestFile(t, "identities.json",
		`{"module":"actual.module","suite":"actual-suite","name":"actual-test","suiteSourceFile":"tests/test_actual.py"`+actual+"}\n"+
			`{"module":"marked.module","suite":"marked-suite","name":"marked-test","suiteSourceFile":"tests/test_marked.py"`+marked+"}\n")
}

func collectMarkedFixture(t *testing.T) Inventory {
	t.Helper()
	output := filepath.Join(t.TempDir(), "inventory.json.gz")
	require.NoError(t, newFixtureSelector(t).Collect(t.Context(), Options{Output: output}, io.Discard))
	return readFixtureInventory(t, output)
}

func TestCollectionReadsUnskippableMarkersFromTheCollectedTests(t *testing.T) {
	planRepositoryFixture(t)
	planTestSettings(t)
	installMarkedCollector(t, `,"unskippable":false`, `,"unskippable":true`)
	inventory := collectMarkedFixture(t)
	require.Empty(t, inventory.Errors)
	require.Equal(t, []string{"tests/test_marked.py"}, inventory.UnskippableFiles)
}

func TestCollectionKeepsNoFileWhenNoCollectedTestIsUnskippable(t *testing.T) {
	planRepositoryFixture(t)
	planTestSettings(t)
	installMarkedCollector(t, `,"unskippable":false`, `,"unskippable":false`)
	inventory := collectMarkedFixture(t)
	require.Empty(t, inventory.Errors)
	require.NotNil(t, inventory.UnskippableFiles)
	require.Empty(t, inventory.UnskippableFiles)
}

// When the SDK doesn't say for every test whether it is unskippable, as SDKs that predate the field don't, the source
// checks decide, and keep every file under a conftest that names the reason runnable.
func TestCollectionFallsBackToTheSourceChecksWithoutUnskippableInDiscovery(t *testing.T) {
	for name, fields := range map[string][2]string{
		"no test says":        {"", ""},
		"only some tests say": {`,"unskippable":false`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			planRepositoryFixture(t)
			planTestSettings(t)
			installMarkedCollector(t, fields[0], fields[1])
			inventory := collectMarkedFixture(t)
			require.Empty(t, inventory.Errors)
			require.Equal(t, []string{"tests/test_actual.py", "tests/test_marked.py"}, inventory.UnskippableFiles)
		})
	}
}

func TestCollectionMarkersDoNotChangeTheCollectedTests(t *testing.T) {
	planRepositoryFixture(t)
	planTestSettings(t)
	installMarkedCollector(t, "", "")
	without := collectMarkedFixture(t)
	installMarkedCollector(t, `,"unskippable":false`, `,"unskippable":true`)
	with := collectMarkedFixture(t)
	require.Equal(t, without.Tests, with.Tests)
	require.Equal(t, without.Counts, with.Counts)
}
