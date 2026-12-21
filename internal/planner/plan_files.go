package planner

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/DataDog/ddtest/internal/constants"
)

// writePlanMetadata writes the tracer tags of the plan and, when
// --split-files-over is set, its decision on splitting long files.
func writePlanMetadata(ciTags map[string]string, split *fileSplit) error {
	tags := make(map[string]string)
	for ciTag, tag := range constants.TestParallelizationPlanTags {
		if value := ciTags[ciTag]; value != "" {
			tags[tag] = value
		}
	}
	data, err := json.Marshal(struct {
		Tags      map[string]string `json:"tags"`
		FileSplit *fileSplit        `json:"file_split,omitempty"`
	}{Tags: tags, FileSplit: split})
	if err != nil {
		return fmt.Errorf("failed to encode plan metadata: %w", err)
	}
	return writePlanFile(constants.PlanMetadataPath, data)
}

// writeTestFilesArtifact lists the test files in collection order (see
// inCollectionOrder), which a single runner gets.
func writeTestFilesArtifact(testFileWeights map[string]int, order map[string]int) error {
	testFileNames := make([]string, 0, len(testFileWeights))
	for testFile := range testFileWeights {
		testFileNames = append(testFileNames, testFile)
	}
	slices.Sort(testFileNames)
	testFileNames = inCollectionOrder(testFileNames, order)

	content := strings.Join(testFileNames, "\n")
	if len(testFileNames) > 0 {
		content += "\n"
	}

	if err := writePlanFile(constants.TestFilesOutputPath, []byte(content)); err != nil {
		return fmt.Errorf("failed to write test files: %w", err)
	}
	return nil
}

func writePlanFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return fmt.Errorf("failed to create output directory for %s: %w", path, err)
	}
	if err := os.WriteFile(path, data, 0644); err != nil {
		return fmt.Errorf("failed to write %s: %w", path, err)
	}
	return nil
}
