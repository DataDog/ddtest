package planner

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/DataDog/ddtest/internal/testoptimization/api"
)

// durationsFile is the --durations-file: a JSON object whose keys are optional sections of durations that planning
// uses instead of fetching them from Datadog. Unknown keys are ignored; a file needs at least one known section.
type durationsFile struct {
	// TestSuites maps module, then suite, to the suite's source file and p50/p90 durations in nanoseconds, as
	// strings: every suite in one map, not the durations endpoint's paged response.
	TestSuites map[string]map[string]api.TestSuiteDurationInfo `json:"test_suites"`
	// Files maps a test file, then a test's name as the framework selects it after the file path and "::", such
	// as a pytest function name, to the test's duration in nanoseconds. It lets --split-files-over split the file.
	Files map[string]map[string]int64 `json:"files"`
}

// readDurationsFile reads and validates the durations file at path. It fails when the file can't be read, isn't a
// JSON object, a known section has the wrong shape, such as a null module, suite or file, or no known section is
// present, or the files section lists tests at two levels (see checkOneGranularity), so that planning refuses it
// before writing anything.
func readDurationsFile(path string) (*durationsFile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read durations file: %w", err)
	}
	// Suites decode as pointers so that a null suite is told apart from one without durations.
	var decoded struct {
		TestSuites map[string]map[string]*api.TestSuiteDurationInfo `json:"test_suites"`
		Files      map[string]map[string]int64                      `json:"files"`
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return nil, fmt.Errorf("parse durations file %s: %w", path, err)
	}
	if decoded.TestSuites == nil && decoded.Files == nil {
		return nil, fmt.Errorf("durations file %s has no known section, such as test_suites or files", path)
	}
	for testFile, tests := range decoded.Files {
		if tests == nil {
			return nil, fmt.Errorf("durations file %s: files file %q is null", path, testFile)
		}
	}
	if err := checkOneGranularity(decoded.Files); err != nil {
		return nil, fmt.Errorf("durations file %s: %w", path, err)
	}
	file := durationsFile{Files: decoded.Files}
	if decoded.TestSuites == nil {
		return &file, nil
	}
	file.TestSuites = make(map[string]map[string]api.TestSuiteDurationInfo, len(decoded.TestSuites))
	for module, suites := range decoded.TestSuites {
		if suites == nil {
			return nil, fmt.Errorf("durations file %s: test_suites module %q is null", path, module)
		}
		file.TestSuites[module] = make(map[string]api.TestSuiteDurationInfo, len(suites))
		for suite, info := range suites {
			if info == nil {
				return nil, fmt.Errorf("durations file %s: test_suites suite %q in module %q is null", path, suite, module)
			}
			file.TestSuites[module][suite] = *info
		}
	}
	return &file, nil
}

// suiteDurations returns the file's test_suites section in the shape the backend client returns, or nil when there
// is no file or it has no test_suites, so planning fetches suite durations from Datadog.
func (f *durationsFile) suiteDurations() *api.TestSuiteDurationsResponseData {
	if f == nil || f.TestSuites == nil {
		return nil
	}
	return &api.TestSuiteDurationsResponseData{TestSuites: f.TestSuites}
}

// testDurations returns the file's files section, or nil when there is no file or it has no files.
func (f *durationsFile) testDurations() map[string]map[string]int64 {
	if f == nil {
		return nil
	}
	return f.Files
}
