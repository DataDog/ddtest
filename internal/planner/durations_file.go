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
}

// readDurationsFile reads and validates the durations file at path. It fails when the file can't be read, isn't a
// JSON object, a known section has the wrong shape, or no known section is present.
func readDurationsFile(path string) (*durationsFile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read durations file: %w", err)
	}
	var file durationsFile
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("parse durations file %s: %w", path, err)
	}
	if file.TestSuites == nil {
		return nil, fmt.Errorf("durations file %s has no known section, such as test_suites", path)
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
