package planner

import (
	"cmp"
	"container/heap"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/DataDog/ddtest/internal/constants"
	"github.com/DataDog/ddtest/internal/settings"
)

// checkOneGranularity refuses per-test durations in which a file lists a test
// together with a class or function it lies under, such as "test_f" and
// "test_f[1]", or "TestC" and "TestC::test_m": the two could land in
// different parts, and pytest would run the test in both.
func checkOneGranularity(durations map[string]map[string]int64) error {
	files := make([]string, 0, len(durations))
	for file := range durations {
		files = append(files, file)
	}
	slices.Sort(files)
	for _, file := range files {
		tests := durations[file]
		names := make([]string, 0, len(tests))
		for name := range tests {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			for _, ancestor := range testAncestors(name) {
				if _, ok := tests[ancestor]; ok {
					return fmt.Errorf("files lists %s both as %q and as %q, which lies under it; list each file's tests at one level", file, ancestor, name)
				}
			}
		}
	}
	return nil
}

// testAncestors lists the classes and the function a pytest test name lies
// under, outermost first: "TestC::test_m[1]" lies under "TestC" and
// "TestC::test_m". Parameters end the name and may hold "::" themselves.
func testAncestors(name string) []string {
	var ancestors []string
	for i := 0; i < len(name); i++ {
		if name[i] == '[' {
			if i > 0 {
				ancestors = append(ancestors, name[:i])
			}
			break
		}
		if strings.HasPrefix(name[i:], "::") {
			ancestors = append(ancestors, name[:i])
			i++
		}
	}
	return ancestors
}

// splitLongFiles replaces each file expected to take longer than threshold,
// and whose tests durations lists, with parts of its tests: as many as it
// takes to bring each under threshold, at most one per test, balanced by the
// tests' durations. A part is a unit of the split with the file's name and
// its number, such as "tests/test_a.py[2/3]", weighted with its share of the
// file's weight, and lines maps it to the lines a runner gets for it: the
// test IDs of its tests, or, for the last part, the file itself. listed maps
// the file to the test IDs of its other parts, which the runner of the last
// part excludes (see writeSplitFileTests), so that the last part runs the
// rest of the file and a test durations leaves out, such as a new one, still
// runs once.
func splitLongFiles(weights map[string]int, durations map[string]map[string]int64, threshold time.Duration) (split map[string]int, lines map[string][]string, listed map[string][]string) {
	thresholdMillis := int(threshold.Milliseconds())
	if thresholdMillis <= 0 {
		return weights, nil, nil
	}
	split = make(map[string]int, len(weights))
	lines = make(map[string][]string)
	listed = make(map[string][]string)
	for file, weight := range weights {
		tests := durations[file]
		parts := fewestParts(tests, weight, thresholdMillis)
		if weight <= thresholdMillis || parts < 2 {
			split[file] = weight
			continue
		}
		// Balancing by duration can leave a part over the threshold, such as
		// three tests of 6s in two parts of 12s and 6s under 10s: add parts
		// until each is under it or has one test.
		overweight := func(partition []testPart) bool {
			return slices.ContainsFunc(partition, func(p testPart) bool { return len(p.names) > 1 && p.weight(weight) > thresholdMillis })
		}
		partition := partitionTests(tests, parts)
		if overweight(partition) {
			// One part per test is never overweight: search the fewest
			// parts above parts that aren't.
			low, high, best := parts+1, len(tests), partitionTests(tests, len(tests))
			for low <= high {
				mid := low + (high-low)/2
				if candidate := partitionTests(tests, mid); overweight(candidate) {
					low = mid + 1
				} else {
					high, best = mid-1, candidate
				}
			}
			partition, parts = best, len(best)
		}
		for i, part := range partition {
			unit := splitPartName(file, i+1, parts)
			split[unit] = part.weight(weight)
			if i == parts-1 {
				lines[unit] = []string{file}
				continue
			}
			for _, name := range part.names {
				lines[unit] = append(lines[unit], file+"::"+name)
			}
			listed[file] = append(listed[file], lines[unit]...)
		}
	}
	return split, lines, listed
}

// fewestParts is the fewest parts a file of weight could split into with
// each part under threshold, except a part of one test: a test over the
// threshold takes a part of its own, and only the rest of the file's weight
// needs parts under it. Like the choice of a runner count, it adds no part
// that can't shorten the longest one. Balancing the tests may still need
// more parts, which splitLongFiles searches for.
func fewestParts(tests map[string]int64, weight, thresholdMillis int) int {
	var total int64
	for _, duration := range tests {
		total += max(duration, 0)
	}
	// A test's weight is its share of the file's, as a part's is (see
	// testPart.weight); without durations, tests share it by count.
	testWeight := func(duration int64) float64 {
		if total > 0 {
			return float64(weight) * float64(max(duration, 0)) / float64(total)
		}
		return float64(weight) / float64(len(tests))
	}
	parts, rest := 0, 0.0
	for _, duration := range tests {
		if w := testWeight(duration); w > float64(thresholdMillis) {
			parts++
		} else {
			rest += w
		}
	}
	return min(parts+int(math.Ceil(rest/float64(thresholdMillis))), len(tests))
}

// splitPartName names part i of parts of a split file, such as
// "tests/test_a.py[2/3]", and splitPartFile reads the file back from it, or
// from a test ID of the file, such as "tests/test_a.py::test_x".
func splitPartName(file string, i, parts int) string {
	return fmt.Sprintf("%s[%d/%d]", file, i, parts)
}

// splitPartFile is the test file a unit of the distribution runs: the file a
// part names (see splitPartName), or the unit itself when it is a whole file.
func splitPartFile(unit string) string {
	if file, _, isTestID := strings.Cut(unit, "::"); isTestID {
		return file
	}
	open := strings.LastIndexByte(unit, '[')
	if open < 0 || !strings.HasSuffix(unit, "]") {
		return unit
	}
	part, parts, ok := strings.Cut(unit[open+1:len(unit)-1], "/")
	if !ok || !isDigits(part) || !isDigits(parts) {
		return unit
	}
	return unit[:open]
}

func isDigits(s string) bool {
	return s != "" && strings.Trim(s, "0123456789") == ""
}

// splitPart is a part of a split file as a runner's lines give it: its
// weight, its share of the file's, and the lines that run it.
type splitPart struct {
	Weight int      `json:"weight"`
	Lines  []string `json:"lines"`
}

type testPart struct {
	names    []string
	duration int64
	// share is the part's fraction of the file's tests' total duration.
	share float64
}

// weight is the part's share of the file's weight, at least 1 ms.
func (p testPart) weight(fileWeight int) int {
	return max(1, int(math.Round(float64(fileWeight)*p.share)))
}

// partitionTests deals tests into parts, longest first, each to the part
// with the least duration so far, and then sorts each part's names. Tests
// without a duration are dealt by count.
func partitionTests(tests map[string]int64, parts int) []testPart {
	names := make([]string, 0, len(tests))
	var total int64
	for name, duration := range tests {
		names = append(names, name)
		total += max(duration, 0)
	}
	slices.SortFunc(names, func(a, b string) int {
		return cmp.Or(cmp.Compare(tests[b], tests[a]), cmp.Compare(a, b))
	})
	split := make([]testPart, parts)
	lightest := &partHeap{parts: split, order: make([]int, parts)}
	for i := range lightest.order {
		lightest.order[i] = i
	}
	heap.Init(lightest)
	for _, name := range names {
		i := lightest.order[0]
		split[i].names = append(split[i].names, name)
		split[i].duration += max(tests[name], 0)
		heap.Fix(lightest, 0)
	}
	for i := range split {
		slices.Sort(split[i].names)
		if total > 0 {
			split[i].share = float64(split[i].duration) / float64(total)
		} else {
			split[i].share = float64(len(split[i].names)) / float64(len(names))
		}
	}
	return split
}

// testFilterSupport is a framework whose runs can take the parts of split
// files, which says whether the environment it runs tests in supports that.
type testFilterSupport interface {
	SupportsTestFilter(ctx context.Context) (bool, error)
}

// fileSplit is the plan's decision on --split-files-over, which
// plan-metadata.json keeps as file_split: Over is the threshold, Applied
// says whether planning split the long files, which it may do without
// finding one, and Reason says why it planned whole files instead.
type fileSplit struct {
	Over    string `json:"over"`
	Applied bool   `json:"applied"`
	Reason  string `json:"reason,omitempty"`
}

// The reasons for planning whole files with --split-files-over set.
const (
	// fileSplitNoTestDurations: --durations-file has no files section.
	fileSplitNoTestDurations = "no_test_durations"
	// fileSplitNotPytest: only pytest's runs take the parts of a file.
	fileSplitNotPytest = "not_pytest"
	// fileSplitTestFilterMissing: pytest's help has no --ddtrace-test-filter.
	fileSplitTestFilterMissing = "test_filter_missing"
	// fileSplitTestFilterCheckFailed: pytest --help failed.
	fileSplitTestFilterCheckFailed = "test_filter_check_failed"
)

// splitLongTestFiles splits the long files of the plan by test when
// --split-files-over is set and --durations-file has a files section, which
// readDurationsFile has already checked. It returns its decision, nil when
// --split-files-over is not set.
func (tp *TestPlanner) splitLongTestFiles(ctx context.Context) *fileSplit {
	threshold, durations := settings.GetSplitFilesOver(), tp.durationsFile.testDurations()
	if threshold <= 0 {
		return nil
	}
	refused := func(reason string) *fileSplit {
		return &fileSplit{Over: threshold.String(), Reason: reason}
	}
	if len(durations) == 0 {
		slog.Warn("The durations file has no files section, which lists the tests of split test files; planning whole files")
		return refused(fileSplitNoTestDurations)
	}
	// Only pytest's runs take the parts of a split file, through ddtrace's
	// --ddtrace-test-filter: other frameworks' runners would get test IDs as
	// paths.
	support, ok := tp.framework.(testFilterSupport)
	if tp.framework == nil || tp.framework.Name() != "pytest" || !ok {
		framework := ""
		if tp.framework != nil {
			framework = tp.framework.Name()
		}
		slog.Warn("Only pytest runs parts of split test files; planning whole files", "framework", framework)
		return refused(fileSplitNotPytest)
	}
	if supported, err := support.SupportsTestFilter(ctx); err != nil {
		slog.Warn("Could not check that the installed ddtrace has the --ddtrace-test-filter pytest option, which runs the parts of split test files; planning whole files", "error", err)
		return refused(fileSplitTestFilterCheckFailed)
	} else if !supported {
		slog.Warn("The installed ddtrace has no --ddtrace-test-filter pytest option, which runs the parts of split test files; planning whole files")
		return refused(fileSplitTestFilterMissing)
	}
	tp.testFileWeights, tp.splitLines, tp.splitListed = splitLongFiles(tp.testFileWeights, durations, threshold)
	tp.splitParts = make(map[string]splitPart, len(tp.splitLines))
	for unit, ids := range tp.splitLines {
		tp.splitParts[unit] = splitPart{Weight: tp.testFileWeights[unit], Lines: ids}
		slog.Info("Split a long test file by test", "part", unit, "tests", len(ids), "estimatedRuntime", time.Duration(tp.testFileWeights[unit])*time.Millisecond)
	}
	return &fileSplit{Over: threshold.String(), Applied: true}
}

// expandSplitUnits replaces the parts of split files in each runner's list
// with their test IDs.
func expandSplitUnits(distribution [][]string, lines map[string][]string) [][]string {
	if len(lines) == 0 {
		return distribution
	}
	expanded := make([][]string, len(distribution))
	for i, units := range distribution {
		for _, unit := range units {
			if ids, ok := lines[unit]; ok {
				expanded[i] = append(expanded[i], ids...)
			} else {
				expanded[i] = append(expanded[i], unit)
			}
		}
	}
	return expanded
}

// collectSplitUnits turns the lines of a runner back into the units the plan
// distributed: the lines of a part of a split file become the part, in the
// place of its first line, and other lines stay. lines maps each part to the
// lines it collected, for expandSplitUnits.
func collectSplitUnits(testFiles []string, parts map[string]splitPart) (units []string, lines map[string][]string) {
	if len(parts) == 0 {
		return testFiles, nil
	}
	partOf := make(map[string]string)
	for unit, part := range parts {
		for _, line := range part.Lines {
			partOf[line] = unit
		}
	}
	lines = make(map[string][]string)
	for _, line := range testFiles {
		unit, ok := partOf[line]
		if !ok {
			units = append(units, line)
			continue
		}
		if _, seen := lines[unit]; !seen {
			units = append(units, unit)
		}
		lines[unit] = append(lines[unit], line)
	}
	return units, lines
}

// writeSplitFileTests writes, for the runners of the last parts of split
// files, the test IDs of each file's other parts (see splitLongFiles),
// and removes the file a previous plan wrote when there are none. Runners
// read every split file's path among their lines as its last part, so the
// caller passes nil when it gives runners whole files instead of parts.
func writeSplitFileTests(listed map[string][]string) error {
	if len(listed) == 0 {
		if err := os.Remove(constants.SplitFileTestsPath); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove split file tests: %w", err)
		}
		return nil
	}
	for _, ids := range listed {
		slices.Sort(ids)
	}
	data, err := json.Marshal(listed)
	if err != nil {
		return fmt.Errorf("encode split file tests: %w", err)
	}
	return writePlanFile(constants.SplitFileTestsPath, data)
}

// partHeap orders the parts being dealt, the lightest first: by duration,
// then by number of tests, then by index.
type partHeap struct {
	parts []testPart
	order []int
}

func (h *partHeap) Len() int { return len(h.order) }

func (h *partHeap) Less(i, j int) bool {
	a, b := h.parts[h.order[i]], h.parts[h.order[j]]
	return cmp.Or(cmp.Compare(a.duration, b.duration), cmp.Compare(len(a.names), len(b.names)), cmp.Compare(h.order[i], h.order[j])) < 0
}

func (h *partHeap) Swap(i, j int) { h.order[i], h.order[j] = h.order[j], h.order[i] }

func (h *partHeap) Push(x any) { h.order = append(h.order, x.(int)) }

func (h *partHeap) Pop() any {
	last := h.order[len(h.order)-1]
	h.order = h.order[:len(h.order)-1]
	return last
}
