package selection

import (
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/DataDog/ddtest/internal/constants"
	"github.com/DataDog/ddtest/internal/discovery"
	"github.com/DataDog/ddtest/internal/environment"
	"github.com/DataDog/ddtest/internal/errcode"
	"github.com/DataDog/ddtest/internal/git"
	"github.com/DataDog/ddtest/internal/planner"
	"github.com/DataDog/ddtest/internal/platform"
	"github.com/DataDog/ddtest/internal/settings"
	"github.com/DataDog/ddtest/internal/testoptimization"
	"github.com/DataDog/ddtest/internal/utils"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

// planFixtureTests are the tests the plan collector fixture collects: two in each of several files, two of which
// share a basename.
func planFixtureTests() []testoptimization.Test {
	tests := []testoptimization.Test{}
	for _, file := range []string{"tests/test_actual.py", "tests/a/test_util.py", "tests/b/test_util.py", "tests/test_api.py", "tests/test_db.py"} {
		suite := "actual-suite"
		if file != "tests/test_actual.py" {
			suite = file
		}
		for _, name := range []string{"test_one", "test_two"} {
			tests = append(tests, testoptimization.Test{Module: "actual.module", Suite: suite, Name: name, SuiteSourceFile: file})
		}
	}
	return tests
}

// installPlanCollector installs the collector fixture with planFixtureTests, and splits a plan of it across up to
// four runners.
func installPlanCollector(t *testing.T) {
	t.Helper()
	installCommandCollector(t, "0")
	var identities strings.Builder
	for _, test := range planFixtureTests() {
		planTestFile(t, test.SuiteSourceFile, "def test(): raise AssertionError('must not execute')\n")
		data, err := json.Marshal(test)
		require.NoError(t, err)
		identities.Write(append(data, '\n'))
	}
	planTestFile(t, "identities.json", identities.String())
	// Planning removes the plan directory first; ddtrace creates the discovery file's directory.
	planTestFile(t, "collector/python", "#!/bin/sh\nif [ \"$1\" = -c ]; then case \"$2\" in *distributions*) cat packages.json > \"$3\";; *) cat runtime.json > \"$3\";; esac; exit 0; fi\n"+
		"printf '%s\\n' \"$@\" > arguments.txt\nmkdir -p \"$(dirname \"$DD_TEST_OPTIMIZATION_DISCOVERY_FILE\")\"\ncat identities.json > \"$DD_TEST_OPTIMIZATION_DISCOVERY_FILE\"\n")
	require.NoError(t, os.Chmod("collector/python", 0755))
	for key, value := range map[string]string{"min_parallelism": "1", "max_parallelism": "4", "parallel_runner_overhead": "0s", "report_enabled": "false"} {
		viper.Set(key, value)
	}
	settings.Init()
	// A CI provider would receive the plan's outputs.
	for _, key := range []string{"GITHUB_ACTIONS", "CIRCLECI", "GITLAB_CI", "BUILDKITE", "JENKINS_URL"} {
		t.Setenv(key, "")
		require.NoError(t, os.Unsetenv(key))
	}
	environment.ResetCITags()
}

// trapCollector makes the collector fixture record any run instead of collecting.
func trapCollector(t *testing.T) {
	t.Helper()
	planTestFile(t, "collector/python", "#!/bin/sh\ntouch collector-ran\nexit 1\n")
	require.NoError(t, os.Chmod("collector/python", 0755))
}

// plannedFiles reads the files a plan writes for ddtest run: not the response caches, or the file discovery writes
// its tests to.
func plannedFiles(t *testing.T) map[string]string {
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

// planFixture plans the project as ddtest plan does, from collected tests when they are given, and returns what
// the plan wrote.
func planFixture(t *testing.T, collected *planner.CollectedTests) map[string]string {
	t.Helper()
	require.NoError(t, os.RemoveAll(constants.PlanDirectory))
	p, err := platform.DetectPlatform()
	require.NoError(t, err)
	fw, err := p.DetectFramework()
	require.NoError(t, err)
	plan := planner.New(p, fw)
	if collected != nil {
		plan.WithCollectedTests(*collected)
	}
	require.NoError(t, plan.Plan(t.Context()))
	return plannedFiles(t)
}

func collectPlanFixture(t *testing.T, level settings.TestSkippingLevel) string {
	t.Helper()
	output := filepath.Join(t.TempDir(), "inventory.json.gz")
	require.NoError(t, newFixtureSelector(t).Collect(t.Context(), Options{Output: output, TestSkippingLevel: level}, io.Discard))
	return output
}

func TestPlanFromAnInventoryEqualsPlanWithLiveDiscovery(t *testing.T) {
	for _, level := range []settings.TestSkippingLevel{settings.TestSkippingLevelSuite, settings.TestSkippingLevelTest} {
		t.Run(level.String(), func(t *testing.T) {
			backend := newSkippableBackend(t)
			skippable := planFixtureTests()[2:4]
			backend.byLevel = map[string]string{"suite": suiteResponse, "test": skippableTests(t, skippable...)}
			planRepositoryFixture(t)
			planTestSettings(t)
			installPlanCollector(t)
			inventory := collectPlanFixture(t, level)

			viper.Set("test_skipping_mode", level.String())
			settings.Init()
			require.NoError(t, os.Remove("arguments.txt"))
			live := planFixture(t, nil)
			_, err := os.Stat("arguments.txt")
			require.Equal(t, level == settings.TestSkippingLevelTest, err == nil, "live planning runs full discovery at test level only")

			// The plan takes the test level from the inventory, not from the default --test-skipping-mode.
			viper.Set("test_skipping_mode", nil)
			settings.Init()
			trapCollector(t)
			collected, err := PlanningTests(PlanOptions{Inventories: []string{inventory}, Framework: "pytest"})
			require.NoError(t, err)
			backend.skippable = nil
			fromInventory := planFixture(t, &collected)

			require.Equal(t, live, fromInventory)
			require.NoFileExists(t, "collector-ran", "planning from an inventory must not run the command")
			require.NotEqual(t, "1", live[constants.ParallelRunnersOutputPath], "the fixture must split")
			require.Equal(t, []string{level.String()}, backend.requestedTestLevels(), "the inventory's test level")
			skipped := "tests/test_actual.py"
			if level == settings.TestSkippingLevelTest {
				skipped = "tests/a/test_util.py"
			}
			require.NotContains(t, live[constants.TestFilesOutputPath], skipped, "the skippable file")
		})
	}
}

func TestPlanningTestsRejectsUnusableInventories(t *testing.T) {
	newSkippableBackend(t)
	sha := planRepositoryFixture(t)
	planTestSettings(t)
	installPlanCollector(t)
	path := collectPlanFixture(t, "")
	write := func(t *testing.T, change func(*Inventory)) string {
		inventory := readFixtureInventory(t, path)
		change(&inventory)
		file := filepath.Join(t.TempDir(), "inventory.json")
		writeFixtureInventory(t, file, inventory)
		return file
	}
	for name, scenario := range map[string]struct {
		inventories func(t *testing.T) []string
		options     PlanOptions
		message     string
	}{
		"malformed": {inventories: func(t *testing.T) []string {
			planTestFile(t, "broken.json", `{"schema_version": 1, "identity": {`)
			return []string{"broken.json"}
		}, message: "decode inventory"},
		"unknown schema version": {inventories: func(t *testing.T) []string {
			file := filepath.Join(t.TempDir(), "inventory.json")
			raw := rawInventory(t, readFixtureInventory(t, path))
			raw["schema_version"] = 2
			writeRawInventory(t, file, raw)
			return []string{file}
		}, message: "unknown inventory schema version"},
		"incomplete": {inventories: func(t *testing.T) []string {
			return []string{write(t, func(i *Inventory) { i.Complete = false })}
		}, message: "incomplete inventory"},
		"collection errors": {inventories: func(t *testing.T) []string {
			return []string{write(t, func(i *Inventory) { i.Errors = []string{"full discovery failed"} })}
		}, message: "full discovery failed"},
		"tests that don't match the digest": {inventories: func(t *testing.T) []string {
			file := filepath.Join(t.TempDir(), "inventory.json")
			inventory := readFixtureInventory(t, path)
			inventory.Tests = inventory.Tests[1:]
			writeRawInventory(t, file, inventory)
			return []string{file}
		}, message: "do not match their digest"},
		"keys that don't match": {inventories: func(t *testing.T) []string {
			file := filepath.Join(t.TempDir(), "inventory.json")
			inventory := readFixtureInventory(t, path)
			inventory.Identity.Argv = append(inventory.Identity.Argv, "tests/other")
			writeRawInventory(t, file, inventory)
			return []string{file}
		}, message: "keys do not match"},
		"no unskippable files": {inventories: func(t *testing.T) []string {
			return []string{write(t, func(i *Inventory) { i.UnskippableFiles = nil })}
		}, message: "no unskippable files"},
		"another framework": {inventories: func(t *testing.T) []string { return []string{path} },
			options: PlanOptions{Framework: "rspec"}, message: "collected pytest, but the plan runs rspec"},
		"another repository": {inventories: func(t *testing.T) []string {
			t.Setenv("DD_GIT_REPOSITORY_URL", "https://example.com/org/other.git")
			environment.ResetCITags()
			t.Cleanup(environment.ResetCITags)
			return []string{path}
		}, message: `checkout is "example.com/org/other"`},
		"inventories of different jobs": {inventories: func(t *testing.T) []string {
			return []string{path, write(t, func(i *Inventory) { i.Identity.Job = "other" })}
		}, message: "plan splits one job"},
		"the same command twice": {inventories: func(t *testing.T) []string { return []string{path, path} },
			message: "the same command is in more than one inventory"},
		"different test levels": {inventories: func(t *testing.T) []string {
			return []string{path, write(t, func(i *Inventory) { i.Datadog.TestLevel, i.CommandID = "test", "other" })}
		}, message: "different test levels"},
		"an unsupported test level": {inventories: func(t *testing.T) []string {
			return []string{write(t, func(i *Inventory) { i.Datadog.TestLevel = "module" })}
		}, message: `unsupported test level "module"`},
		"an explicit test level that differs": {inventories: func(t *testing.T) []string { return []string{path} },
			options: PlanOptions{TestSkippingLevel: settings.TestSkippingLevelTest}, message: "--test-skipping-mode test differs"},
		"a test file the checkout doesn't have": {inventories: func(t *testing.T) []string {
			require.NoError(t, os.Remove("tests/test_db.py"))
			t.Cleanup(func() { planTestFile(t, "tests/test_db.py", "") })
			return []string{path}
		}, message: "inventory lists tests/test_db.py"},
		"a subdirectory": {inventories: func(t *testing.T) []string {
			t.Chdir("tests")
			utils.ResetCwdSubdirPrefixForTesting()
			t.Cleanup(utils.ResetCwdSubdirPrefixForTesting)
			return []string{path}
		}, message: "runs at the repository root"},
	} {
		t.Run(name, func(t *testing.T) {
			restore, err := os.Getwd()
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, os.Chdir(restore)) })
			options := scenario.options
			options.Inventories = scenario.inventories(t)
			if options.Framework == "" {
				options.Framework = "pytest"
			}
			_, err = PlanningTests(options)
			require.ErrorContains(t, err, scenario.message)
		})
	}
	t.Run("a usable inventory", func(t *testing.T) {
		collected, err := PlanningTests(PlanOptions{Inventories: []string{path}, Framework: "pytest", TestSkippingLevel: settings.TestSkippingLevelSuite})
		require.NoError(t, err)
		require.Equal(t, planFixtureTests(), collected.Tests)
		require.Equal(t, settings.TestSkippingLevelSuite, collected.TestSkippingLevel)
		require.Equal(t, sha, readFixtureInventory(t, path).Identity.Commit)
	})
}

func TestPlanningTestsAcceptsAnEarlierCommitsInventory(t *testing.T) {
	newSkippableBackend(t)
	sha := planRepositoryFixture(t)
	planTestSettings(t)
	installPlanCollector(t)
	path := collectPlanFixture(t, "")
	output, err := exec.Command("git", "-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false",
		"-c", "core.hooksPath=/dev/null", "commit", "--allow-empty", "-qm", "later").CombinedOutput()
	require.NoError(t, err, string(output))
	git.ResetCheckout()
	environment.ResetCITags()
	require.NotEqual(t, sha, environment.GetCITags()[constants.GitCommitSHA])

	collected, err := PlanningTests(PlanOptions{Inventories: []string{path}, Framework: "pytest"})
	require.NoError(t, err)
	require.Equal(t, planFixtureTests(), collected.Tests)
}

func TestPlanningTestsCombinesTheJobsCommands(t *testing.T) {
	newSkippableBackend(t)
	planRepositoryFixture(t)
	planTestSettings(t)
	installPlanCollector(t)
	path := collectPlanFixture(t, "")
	first := readFixtureInventory(t, path)
	// A second command of the job collects one of the first command's tests and a test of its own.
	second := first
	second.CommandID, second.Identity.Argv = "integration", []string{"./collector/python", "-m", "pytest", "tests/integration"}
	extra := testoptimization.Test{Module: "actual.module", Suite: "tests/integration/test_flow.py", Name: "test_flow", SuiteSourceFile: "tests/integration/test_flow.py"}
	planTestFile(t, extra.SuiteSourceFile, "")
	second.Tests = []testoptimization.Test{first.Tests[0], extra}
	second.UnskippableFiles = []string{extra.SuiteSourceFile}
	other := filepath.Join(t.TempDir(), "integration.json")
	writeFixtureInventory(t, other, second)

	collected, err := PlanningTests(PlanOptions{Inventories: []string{path, other}, Framework: "pytest"})
	require.NoError(t, err)
	require.Equal(t, append(planFixtureTests(), extra), collected.Tests)
	require.Equal(t, []string{extra.SuiteSourceFile}, collected.UnskippableFiles)
}

func TestPlanningTestsPlansAnEarlierCommitsInventoryFromTheChangedFiles(t *testing.T) {
	newSkippableBackend(t)
	planRepositoryFixture(t)
	planTestSettings(t)
	installPlanCollector(t)
	path := collectPlanFixture(t, "")
	// A doctest of a module that pytest's default names don't find, as --doctest-modules collects it.
	doctest := testoptimization.Test{Module: "pkg", Suite: "pkg/mod.py", Name: "pkg.mod.func", SuiteSourceFile: "pkg/mod.py"}
	planTestFile(t, doctest.SuiteSourceFile, "def func():\n    \"\"\"\n    >>> func()\n    \"\"\"\n")
	withDoctest := readFixtureInventory(t, path)
	withDoctest.Tests = append(withDoctest.Tests, doctest)
	doctests := filepath.Join(t.TempDir(), "doctests.json")
	writeFixtureInventory(t, doctests, withDoctest)
	named := readFixtureInventory(t, path)
	named.Identity.Interpreter = "python3.12"
	interpreter := filepath.Join(t.TempDir(), "interpreter.json")
	writeFixtureInventory(t, interpreter, named)
	inventoryCommit := readFixtureInventory(t, path).Identity.Commit
	output, err := exec.Command("git", "-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false",
		"-c", "core.hooksPath=/dev/null", "commit", "--allow-empty", "-qm", "later").CombinedOutput()
	require.NoError(t, err, string(output))
	git.ResetCheckout()
	environment.ResetCITags()

	testsWithout := func(tests []testoptimization.Test, file string) []testoptimization.Test {
		return slices.DeleteFunc(slices.Clone(tests), func(test testoptimization.Test) bool { return test.SuiteSourceFile == file })
	}
	for name, scenario := range map[string]struct {
		inventory   string
		changed     string
		prepare     func(t *testing.T)
		tests       []testoptimization.Test
		unskippable []string
		stale       string
		invalid     string
	}{
		"an edited test file runs in full": {changed: "tests/test_db.py\nsrc/app.py\n",
			tests: planFixtureTests(), unskippable: []string{"tests/test_db.py"}},
		"a deleted test file is left out": {changed: "tests/test_db.py\n", prepare: removePlanFile("tests/test_db.py"),
			tests: testsWithout(planFixtureTests(), "tests/test_db.py"), unskippable: []string{}},
		"a deleted file the changes don't list is an error": {changed: "src/app.py\n", prepare: removePlanFile("tests/test_db.py"),
			invalid: "inventory lists tests/test_db.py"},
		"a deleted test file the inventory doesn't have": {changed: "tests/test_gone.py\n",
			tests: planFixtureTests(), unskippable: []string{}},
		"an edited test file the checkout can't read is an error": {changed: "tests/a/test_util.py\n", prepare: lockPlanDirectory("tests/a"),
			invalid: "inventory lists tests/a/test_util.py"},
		"a new test file the checkout can't read": {changed: "locked/test_new.py\n",
			prepare: func(t *testing.T) {
				addPlanFile("locked/test_new.py", "def test_new(): pass\n")(t)
				lockPlanDirectory("locked")(t)
			},
			stale: "locked/test_new.py changed since, and it can hold tests the inventory doesn't list"},
		"a new test file": {changed: "tests/test_new.py\n", prepare: addPlanFile("tests/test_new.py", "def test_new(): pass\n"),
			stale: "tests/test_new.py changed since, and it can hold tests the inventory doesn't list"},
		"a conftest.py": {changed: "tests/test_db.py\ntests/conftest.py\n",
			stale: "tests/conftest.py changed since, which can change the collected tests"},
		"the pytest configuration": {changed: "pytest.ini\n", stale: "pytest.ini changed since"},
		"an edited doctest module runs in full": {inventory: doctests, changed: "pkg/mod.py\n",
			tests: append(planFixtureTests(), doctest), unskippable: []string{"pkg/mod.py"}},
		"a module that gains doctests": {inventory: doctests, changed: "pkg/other.py\n",
			prepare: addPlanFile("pkg/other.py", "def other():\n    \"\"\"\n    >>> other()\n    \"\"\"\n"),
			stale:   "pkg/other.py changed since, and it can hold tests"},
		"a module without doctests": {inventory: doctests, changed: "pkg/other.py\n", prepare: addPlanFile("pkg/other.py", "def other(): pass\n"),
			tests: append(planFixtureTests(), doctest), unskippable: []string{}},
		"a command that names its interpreter": {inventory: interpreter, changed: "src/app.py\n", stale: "names its interpreter"},
	} {
		t.Run(name, func(t *testing.T) {
			if scenario.prepare != nil {
				scenario.prepare(t)
			}
			inventory := scenario.inventory
			if inventory == "" {
				inventory = path
			}
			changed := filepath.Join(t.TempDir(), "changed.txt")
			require.NoError(t, os.WriteFile(changed, []byte(scenario.changed), 0644))
			collected, err := PlanningTests(PlanOptions{Inventories: []string{inventory}, Framework: "pytest", ChangedFiles: changed})
			switch {
			case scenario.stale != "":
				require.ErrorContains(t, err, "inventory is for commit "+inventoryCommit)
				require.ErrorContains(t, err, scenario.stale)
				require.Equal(t, errcode.PlanInventoryStale, errcode.CodeOf(err))
			case scenario.invalid != "":
				require.ErrorContains(t, err, scenario.invalid)
				require.Equal(t, errcode.Unknown, errcode.CodeOf(err), "the plan command codes it plan_inventory_invalid")
			default:
				require.NoError(t, err)
				require.Equal(t, scenario.tests, collected.Tests)
				require.Equal(t, scenario.unskippable, collected.UnskippableFiles)
			}
		})
	}
}

func TestPlanningTestsIgnoresTheChangesForTheCheckoutsCommit(t *testing.T) {
	newSkippableBackend(t)
	planRepositoryFixture(t)
	planTestSettings(t)
	installPlanCollector(t)
	path := collectPlanFixture(t, "")
	changed := filepath.Join(t.TempDir(), "changed.txt")
	require.NoError(t, os.WriteFile(changed, []byte("tests/conftest.py\ntests/test_db.py\n"), 0644))

	collected, err := PlanningTests(PlanOptions{Inventories: []string{path}, Framework: "pytest", ChangedFiles: changed})
	require.NoError(t, err)
	require.Equal(t, planFixtureTests(), collected.Tests)
	require.Equal(t, []string{}, collected.UnskippableFiles)
}

// removePlanFile removes a file of the plan fixture for one test.
func removePlanFile(name string) func(t *testing.T) {
	return func(t *testing.T) {
		data, err := os.ReadFile(name)
		require.NoError(t, err)
		require.NoError(t, os.Remove(name))
		t.Cleanup(func() { planTestFile(t, name, string(data)) })
	}
}

// lockPlanDirectory makes a directory of the plan fixture unreadable for one test, so that the files in it can't be
// statted.
func lockPlanDirectory(name string) func(t *testing.T) {
	return func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root can read a directory without permissions")
		}
		require.NoError(t, os.Chmod(name, 0))
		t.Cleanup(func() { require.NoError(t, os.Chmod(name, 0o755)) })
	}
}

// addPlanFile adds a file to the plan fixture for one test.
func addPlanFile(name, contents string) func(t *testing.T) {
	return func(t *testing.T) {
		planTestFile(t, name, contents)
		t.Cleanup(func() { require.NoError(t, os.Remove(name)) })
	}
}
