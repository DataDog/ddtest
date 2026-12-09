package planner

import (
	"maps"
	"slices"

	"github.com/DataDog/ddtest/internal/settings"
	"github.com/DataDog/ddtest/internal/testoptimization"
)

// CollectedTests are a job's tests as an earlier collection of its commands found them. A planner given them runs
// no test discovery: the tests stand in for full discovery's results, and their files for fast discovery's, so the
// plan is the one live discovery would give for the same tests.
type CollectedTests struct {
	Tests []testoptimization.Test
	// UnskippableFiles are the test files collection found an unskippable marker in; the planner reads no source.
	UnskippableFiles []string
	// TestSkippingLevel is the level the job's workers skip at, which planning uses instead of the platform's.
	TestSkippingLevel settings.TestSkippingLevel
}

// WithCollectedTests makes the planner plan from collected tests instead of discovering them.
func (tp *TestPlanner) WithCollectedTests(collected CollectedTests) *TestPlanner {
	tp.collected = &collected
	return tp
}

// testFiles are the collected tests' source files, sorted, as fast discovery lists them.
func (collected CollectedTests) testFiles() []string {
	files := map[string]bool{}
	for _, test := range collected.Tests {
		if test.SuiteSourceFile != "" {
			files[test.SuiteSourceFile] = true
		}
	}
	return slices.Sorted(maps.Keys(files))
}
