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
	"github.com/DataDog/ddtest/internal/telemetry"
	"github.com/DataDog/ddtest/internal/testoptimization"
	"github.com/DataDog/ddtest/internal/testoptimization/api"
)

// SuiteFileSelection reports runnable files without writing a worker plan.
type SuiteFileSelection struct {
	RunnableFiles     []string
	UnskippableSuites int
}

// SelectDiscoveredSuiteTests selects collected suite identities without writing a worker plan.
// controls holds the skipping controls of the planning environment.
func SelectDiscoveredSuiteTests(ctx context.Context, tests []testoptimization.Test, fw framework.Framework, tags map[string]string, controls map[string]string, telemetryClient telemetry.Client) (SuiteFileSelection, error) {
	if !completeRuntimeTags(tags) {
		return SuiteFileSelection{}, fmt.Errorf("suite selection requires complete worker runtime tags")
	}
	return selectSuiteTests(ctx, tests, fw, controls, testoptimization.NewSuiteSelectionClient(tags, telemetryClient))
}

// WithUnskippableFiles answers unskippable-marker checks from files found at collection instead of reading sources.
// A nil list means collection did not check, so every file counts as unskippable.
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
	return !c.checked || c.marked[normalizeSuiteSourceFile(testFile)]
}

func selectSuiteTests(ctx context.Context, tests []testoptimization.Test, fw framework.Framework, controls map[string]string, client testOptimizationClient) (SuiteFileSelection, error) {
	if err := ctx.Err(); err != nil {
		return SuiteFileSelection{}, err
	}
	// Each command owns its planner and backend client. No worker-plan cache is shared.
	tp := newTestPlannerWithDefaults()
	tp.optimizationClient = client
	if len(tests) == 0 {
		return SuiteFileSelection{}, fmt.Errorf("full discovery returned no tests")
	}
	for _, test := range tests {
		file := normalizeSuiteSourceFile(test.SuiteSourceFile)
		if test.Name == "" || test.Suite == "" || file == "" || !filepath.IsLocal(file) {
			return SuiteFileSelection{}, fmt.Errorf("full discovery returned an incomplete test identity or source file")
		}
		info, err := os.Stat(filepath.FromSlash(file))
		if err != nil || info.IsDir() {
			return SuiteFileSelection{}, fmt.Errorf("full discovery source file is unavailable: %s", file)
		}
		// The collected command runs every file it collected. A ddtest runner exclusion from the environment
		// filters tests inside the shared discovery step, but must not turn their files into skips.
		tp.testFiles[file] = struct{}{}
	}
	defer client.StoreCacheAndExit()
	tiaSkippingEnabled, matcher, err := tp.fetchSkippingData(nil, controls, false, nil)
	if err != nil {
		return SuiteFileSelection{}, err
	}
	if !tiaSkippingEnabled {
		// Planning skips nothing when TIA skipping is off: it cancels full discovery, so no test, not even a
		// disabled one, is matched. Selection keeps every file runnable the same way.
		matcher = newSkippableMatcher(api.NewSkippables(), nil)
	}
	tp.loadSuiteDurations()
	if err := tp.recordDiscoveredTests(tests, discovery.TestFileSet{}, matcher, fw); err != nil {
		return SuiteFileSelection{}, err
	}
	tp.selectRunnableFiles(fw)
	if err := ctx.Err(); err != nil {
		return SuiteFileSelection{}, err
	}
	return SuiteFileSelection{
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
