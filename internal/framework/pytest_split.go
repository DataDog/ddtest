package framework

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/DataDog/ddtest/internal/constants"
	"github.com/DataDog/ddtest/internal/ext"
)

// testFilterOption is ddtrace's pytest option that names a JSON file of the
// tests of some test files the run keeps or drops.
const testFilterOption = "--ddtrace-test-filter"

// splitFileSelection is how pytest runs a batch's lines when some are parts of
// files the plan split by test (see constants.SplitFileTestsPath).
type splitFileSelection struct {
	// args are the batch's lines with each split file once, as a path.
	args []string
	// filters maps a split file's path, relative to the directory pytest
	// runs in, to the tests of it the run keeps ("keep") or, for the last
	// part of the file, drops ("drop").
	filters map[string]map[string][]string
	// onlySplitFiles says whether every line is a part of a split file.
	onlySplitFiles bool
}

// selectSplitFileTests passes pytest each split file of the batch as a path
// and filters its tests with ddtrace's test filter, instead of passing test
// IDs, which
// fail the whole run when a test no longer exists. A file's last part, its
// path among the lines, keeps the tests of the file minus those of the
// file's other parts, except those in the same batch; the other parts keep
// their tests. Without split files, it leaves the lines alone.
func selectSplitFileTests(lines []string) (splitFileSelection, error) {
	listed, err := readSplitFileTests()
	if err != nil || len(listed) == 0 {
		return splitFileSelection{args: lines}, err
	}
	selection := splitFileSelection{filters: map[string]map[string][]string{}, onlySplitFiles: true}
	kept := map[string][]string{}
	var lastParts []string
	for _, line := range lines {
		file, _, isTestID := strings.Cut(line, "::")
		if _, split := listed[file]; !split {
			selection.args = append(selection.args, line)
			selection.onlySplitFiles = false
			continue
		}
		if !slices.Contains(selection.args, file) {
			selection.args = append(selection.args, file)
		}
		if isTestID {
			kept[file] = append(kept[file], line)
		} else {
			lastParts = append(lastParts, file)
		}
	}
	for file, ids := range kept {
		if !slices.Contains(lastParts, file) {
			selection.addFilter(file, "keep", ids)
		}
	}
	for _, file := range lastParts {
		drop := slices.DeleteFunc(slices.Clone(listed[file]), func(id string) bool {
			return slices.Contains(kept[file], id)
		})
		selection.addFilter(file, "drop", drop)
	}
	return selection, nil
}

func (s splitFileSelection) addFilter(file string, rule string, ids []string) {
	s.filters[filepath.ToSlash(filepath.Clean(file))] = map[string][]string{rule: append([]string{}, ids...)}
}

// readSplitFileTests reads the plan's tests of split files, nil without one.
func readSplitFileTests() (map[string][]string, error) {
	data, err := os.ReadFile(constants.SplitFileTestsPath)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read split file tests: %w", err)
	}
	var listed map[string][]string
	if err := json.Unmarshal(data, &listed); err != nil {
		return nil, fmt.Errorf("parse split file tests %s: %w", constants.SplitFileTestsPath, err)
	}
	return listed, nil
}

// writeTestFilter writes the filters to a temporary directory and passes
// them to ddtrace's pytest plugin with --ddtrace-test-filter in env, the
// run's environment. The filters name the directory pytest runs in, the
// current one, so that the pytest sessions that tests start in their own
// directories, which inherit the option, ignore it. It returns the filters'
// path and a function that removes the directory.
func writeTestFilter(filters map[string]map[string][]string, env map[string]string) (string, func(), error) {
	runDir, err := os.Getwd()
	if err != nil {
		return "", nil, fmt.Errorf("resolve the test filter's run directory: %w", err)
	}
	dir, err := os.MkdirTemp("", "ddtest-pytest-split-*")
	if err != nil {
		return "", nil, fmt.Errorf("create test filter directory: %w", err)
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	path := filepath.Join(dir, "filters.json")
	data, err := json.Marshal(struct {
		Dir   string                         `json:"dir"`
		Files map[string]map[string][]string `json:"files"`
	}{Dir: runDir, Files: filters})
	if err == nil {
		err = os.WriteFile(path, data, 0o600)
	}
	if err != nil {
		cleanup()
		return "", nil, fmt.Errorf("write test filter: %w", err)
	}
	// PYTEST_ADDOPTS, like --ddtrace, reaches pytest through wrappers that
	// pass their own arguments, such as a command override's script.
	env[pytestAddOptsEnvVar] = appendPytestAddOpts(env, testFilterOption+"="+shellQuote(path))
	return path, cleanup, nil
}

const pytestAddOptsEnvVar = "PYTEST_ADDOPTS"

// appendPytestAddOpts puts option last in PYTEST_ADDOPTS of env, or of the
// process environment when env does not set it; a variable env unsets starts
// empty.
func appendPytestAddOpts(env map[string]string, option string) string {
	current, ok := env[pytestAddOptsEnvVar]
	if !ok {
		current = os.Getenv(pytestAddOptsEnvVar)
	}
	if current == "" || current == ext.UnsetEnvironment {
		return option
	}
	return current + " " + option
}

// shellQuote quotes s for pytest, which splits PYTEST_ADDOPTS like a POSIX
// shell: a path, such as a Windows temporary directory, may hold spaces.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}
