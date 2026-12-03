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
		tp.testFiles[file] = struct{}{}
	}
	if SuiteSelectionPolicyReason(controls) != "" {
		return SuiteFileSelection{RunnableFiles: slices.Sorted(maps.Keys(tp.testFiles))}, nil
	}
	if err := client.Initialize(nil); err != nil {
		return SuiteFileSelection{}, err
	}
	defer client.StoreCacheAndExit()
	repositorySettings := client.GetSettings()
	enabled := repositorySettings != nil && repositorySettings.ItrEnabled && repositorySettings.TestsSkipping
	matcher := newSkippableMatcher(api.NewSkippables(), nil)
	if enabled {
		matcher = tp.fetchSkippables(true)
		if repositorySettings.TestManagement.Enabled {
			managed := client.GetTestManagementTestsData()
			matcher.tiaSkippableSuites = maps.Clone(matcher.tiaSkippableSuites)
			if managed == nil {
				matcher.tiaSkippableSuites = nil
			} else {
				for module, suites := range managed.Modules {
					for suite, tests := range suites.Suites {
						for _, test := range tests.Tests {
							if test.Properties.AttemptToFix {
								delete(matcher.tiaSkippableSuites, api.SkippableSuite{Module: module, Suite: suite})
								break
							}
						}
					}
				}
			}
		}
		if durations := client.GetTestSuiteDurations(); durations != nil {
			tp.testSuiteDurations = durations.TestSuites
		}
	}
	if err := tp.recordFullDiscoveryResults(tests, discovery.TestFileSet{}, matcher, fw); err != nil {
		return SuiteFileSelection{}, err
	}
	tp.keepUnskippableMarkerSuitesRunnable(fw)
	tp.suitesBySourceFile = indexSuitesBySourceFile(tp.suiteAggregates)
	if err := ctx.Err(); err != nil {
		return SuiteFileSelection{}, err
	}
	return SuiteFileSelection{
		RunnableFiles:     append([]string{}, slices.Sorted(maps.Keys(tp.calculateFileWeights()))...),
		UnskippableSuites: tp.reportStats.unskippableMarkerSuitesForced,
	}, nil
}

// SuiteSelectionPolicyReason reports skipping controls in variables that require execution.
func SuiteSelectionPolicyReason(variables map[string]string) string {
	for _, control := range []struct {
		key      string
		disabled bool
	}{
		{"DD_CIVISIBILITY_ITR_ENABLED", false},
		{"_DD_CIVISIBILITY_ITR_PREVENT_TEST_SKIPPING", true},
	} {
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
