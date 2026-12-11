package planner

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/DataDog/ddtest/internal/discovery"
	"github.com/DataDog/ddtest/internal/framework"
	"github.com/DataDog/ddtest/internal/settings"
	"github.com/DataDog/ddtest/internal/telemetry"
	"github.com/DataDog/ddtest/internal/testoptimization"
	"github.com/DataDog/ddtest/internal/testoptimization/api"
	"github.com/DataDog/ddtest/internal/utils"
)

// FileSelection reports runnable files without writing a worker plan.
type FileSelection struct {
	RunnableFiles     []string
	UnskippableSuites int
}

// SelectDiscoveredTests selects collected test identities without writing a worker plan, with the skippables of
// level: test-level skippables match each test, suite-level ones each suite. A file stays runnable while one of its
// tests is not skippable.
// controls holds the skipping controls of the planning environment.
// checkout reports whether the process runs in the repository's checkout, which can upload its git metadata.
func SelectDiscoveredTests(ctx context.Context, tests []testoptimization.Test, fw framework.Framework, level settings.TestSkippingLevel, tags map[string]string, controls map[string]string, checkout bool, telemetryClient telemetry.Client) (FileSelection, error) {
	if !completeRuntimeTags(tags) {
		return FileSelection{}, fmt.Errorf("selection requires complete worker runtime tags")
	}
	return selectDiscoveredTests(ctx, tests, fw, controls, testoptimization.NewSelectionClient(level, tags, checkout, telemetryClient))
}

// WithUnskippableFiles answers unskippable-marker checks from files found at collection instead of reading sources.
// A nil list means collection did not check, so every file counts as unskippable. The files are relative to the
// repository root; the checked files, as for the source checks, are already relative to the working directory.
func WithUnskippableFiles(fw framework.Framework, files []string) framework.Framework {
	marked := map[string]bool{}
	for _, file := range files {
		marked[normalizeSuiteSourceFile(file)] = true
	}
	return collectedMarkers{Framework: fw, checked: files != nil, marked: marked}
}

type collectedMarkers struct {
	framework.Framework
	checked bool
	marked  map[string]bool
}

func (c collectedMarkers) HasUnskippableMarker(testFile string) bool {
	return !c.checked || c.marked[utils.NormalizePath(testFile)]
}

func selectDiscoveredTests(ctx context.Context, tests []testoptimization.Test, fw framework.Framework, controls map[string]string, client testOptimizationClient) (FileSelection, error) {
	if err := ctx.Err(); err != nil {
		return FileSelection{}, err
	}
	// Each command owns its planner and backend client. No worker-plan cache is shared.
	tp := newTestPlannerWithDefaults()
	tp.optimizationClient = client
	if len(tests) == 0 {
		return FileSelection{}, fmt.Errorf("full discovery returned no tests")
	}
	for _, test := range tests {
		file := normalizeSuiteSourceFile(test.SuiteSourceFile)
		if test.Name == "" || test.Suite == "" || file == "" || !filepath.IsLocal(file) {
			return FileSelection{}, fmt.Errorf("full discovery returned an incomplete test identity or source file")
		}
		// The collected command runs every file it collected. A ddtest runner exclusion from the environment
		// filters tests inside the shared discovery step, but must not turn their files into skips.
		tp.testFiles[file] = struct{}{}
	}
	defer client.StoreCacheAndExit()
	tiaSkippingEnabled, matcher, err := tp.fetchSkippingData(nil, controls, false, nil)
	if err != nil {
		return FileSelection{}, err
	}
	// Without Datadog's answers every file stays runnable, as when Datadog says that nothing is skippable; the
	// caller tells the two apart by the error.
	if answers, reports := client.(interface{ UnansweredError() error }); reports {
		if err := answers.UnansweredError(); err != nil {
			return FileSelection{}, fmt.Errorf("no answer from Datadog: %w", err)
		}
	}
	if !tiaSkippingEnabled {
		// Planning skips nothing when TIA skipping is off: it cancels full discovery, so no test, not even a
		// disabled one, is matched. Selection keeps every file runnable the same way.
		matcher = newSkippableMatcher(api.NewSkippables(), nil)
	}
	tp.loadSuiteDurations()
	if err := tp.recordDiscoveredTests(tests, discovery.TestFileSet{}, matcher, fw); err != nil {
		return FileSelection{}, err
	}
	tp.selectRunnableFiles(fw)
	if err := ctx.Err(); err != nil {
		return FileSelection{}, err
	}
	return FileSelection{
		RunnableFiles:     append([]string{}, slices.Sorted(maps.Keys(tp.testFileWeights))...),
		UnskippableSuites: tp.reportStats.unskippableMarkerSuitesForced,
	}, nil
}

// skippingControls are the variables that disable TIA skipping for a run, and the value that disables it.
var skippingControls = []struct {
	key      string
	disabled bool
}{
	{"DD_CIVISIBILITY_ITR_ENABLED", false},
	{"_DD_CIVISIBILITY_ITR_PREVENT_TEST_SKIPPING", true},
}

// processSkippingControls reads the skipping controls of this process.
func processSkippingControls() map[string]string {
	controls := map[string]string{}
	for _, control := range skippingControls {
		if value, exists := os.LookupEnv(control.key); exists {
			controls[control.key] = value
		}
	}
	return controls
}

// SkippingControlReason reports skipping controls in variables that disable TIA skipping. Planning and
// selection both apply it.
func SkippingControlReason(variables map[string]string) string {
	for _, control := range skippingControls {
		value, exists := variables[control.key]
		if !exists {
			continue
		}
		enabled, err := strconv.ParseBool(strings.TrimSpace(value))
		if err != nil {
			return "unresolved skipping control: " + control.key
		}
		if enabled == control.disabled {
			return "worker skipping disabled by " + control.key
		}
	}
	return ""
}
