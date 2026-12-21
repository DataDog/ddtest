package planner

import (
	"container/heap"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/DataDog/ddtest/internal/constants"
)

// DistributeTestFiles distributes test files using weights loaded into this planner.
func (tp *TestPlanner) DistributeTestFiles(testFiles []string, parallelRunners int) [][]string {
	if !tp.planLoaded {
		if err := tp.restoreTestOptimizationPlanCache(); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				slog.Debug("Test optimization run artifacts not found; distributing test files with default weights")
			} else {
				slog.Warn("Failed to load test optimization run artifacts; distributing test files with default weights", "error", err)
			}
		}
	}

	// The parts of split files are weighted with their share of the file and
	// keep their lines together, as the plan distributed them.
	units, lines := collectSplitUnits(testFiles, tp.splitParts)
	testFileWeights := testFileWeightsForFiles(tp.testFileWeights, units)
	for unit := range lines {
		testFileWeights[unit] = max(tp.splitParts[unit].Weight, 1)
	}
	// Each worker runs its units in the order of the runner's list, which
	// the plan wrote in collection order.
	distribution := tp.DistributeWeightedTestFiles(testFileWeights, parallelRunners)
	order := inputOrder(units)
	for i := range distribution {
		distribution[i] = inCollectionOrder(distribution[i], order)
	}
	return expandSplitUnits(distribution, lines)
}

// DistributeWeightedTestFiles distributes test files across parallel runners using weighted list scheduling.
// For Python projects, files sharing a basename are kept on distinct runners when possible:
// pytest's default import mode derives module names from basenames, so two
// same-basename files collected in one worker fail with an import file mismatch.
// A part of a split file is its file (see testFileBasename).
func (tp *TestPlanner) DistributeWeightedTestFiles(testFiles map[string]int, parallelRunners int) [][]string {
	builder := newTestSplitBuilder(parallelRunners)
	return builder.distributeFiles(testFiles, tp.basenameAffinityEnabled())
}

// basenameAffinityEnabled reports whether files sharing a basename must be
// kept on distinct runners (see DistributeWeightedTestFiles). Platform names
// are plain strings (see platform.Python.Name).
func (tp *TestPlanner) basenameAffinityEnabled() bool {
	return tp.planMetadata.Platform == "python"
}

// testFileBasename is the basename of the test file a unit of the
// distribution runs. A part of a split file, such as "tests/test_a.py[2/3]",
// is its file and takes the file's basename: filepath.Base alone would cut
// inside the brackets and name every part of every three-part file "3]".
func testFileBasename(unit string) string {
	return filepath.Base(splitPartFile(unit))
}

// hasDuplicateBasenames reports whether any two files share a basename (see
// testFileBasename). The parts of one split file are that file, which pytest
// imports once, so they don't collide with each other.
func hasDuplicateBasenames(testFiles map[string]int) bool {
	fileOf := make(map[string]string, len(testFiles)) // basename → a file of that basename
	for path := range testFiles {
		file := splitPartFile(path)
		basename := filepath.Base(file)
		if other, ok := fileOf[basename]; ok && other != file {
			return true
		}
		fileOf[basename] = file
	}
	return false
}

// basenameCollisionGroups groups files that share a basename (see
// testFileBasename) with at least one other file, a split file with all its
// parts; a split file's parts alone aren't a group. Groups are ordered by
// total weight (desc) and each group's members by weight (desc) for
// deterministic, reasonably balanced placement.
func basenameCollisionGroups(testFiles map[string]int) [][]weightedTestFile {
	byBasename := make(map[string][]weightedTestFile, len(testFiles))
	for path, weight := range testFiles {
		basename := testFileBasename(path)
		byBasename[basename] = append(byBasename[basename], weightedTestFile{path: path, weight: weight})
	}
	groups := make([][]weightedTestFile, 0)
	for _, files := range byBasename {
		first := splitPartFile(files[0].path)
		if slices.ContainsFunc(files, func(f weightedTestFile) bool { return splitPartFile(f.path) != first }) {
			sortWeightedFilesDesc(files)
			groups = append(groups, files)
		}
	}
	slices.SortFunc(groups, func(a, b []weightedTestFile) int {
		weightA, weightB := 0, 0
		for _, f := range a {
			weightA += f.weight
		}
		for _, f := range b {
			weightB += f.weight
		}
		if weightA != weightB {
			if weightA > weightB {
				return -1
			}
			return 1
		}
		if a[0].path < b[0].path {
			return -1
		}
		if a[0].path > b[0].path {
			return 1
		}
		return 0
	})
	return groups
}

func sortWeightedFilesDesc(files []weightedTestFile) {
	slices.SortFunc(files, func(a, b weightedTestFile) int {
		if a.weight != b.weight {
			if a.weight > b.weight {
				return -1
			}
			return 1
		}
		if a.path < b.path {
			return -1
		}
		if a.path > b.path {
			return 1
		}
		return 0
	})
}

func testFileWeightsForFiles(cacheWeights map[string]int, testFiles []string) map[string]int {
	testFileWeights := make(map[string]int, len(testFiles))
	for _, testFile := range testFiles {
		if cachedWeight, ok := cacheWeights[testFile]; ok && cachedWeight > 0 {
			testFileWeights[testFile] = cachedWeight
		} else {
			testFileWeights[testFile] = constants.DefaultTestFileWeight
		}
	}
	return testFileWeights
}

// CreateTestSplits creates test split files for parallel runners
// For multiple runners: distributes files using weighted list scheduling and writes to separate runner files
// For single runner: copies test-files.txt content to runner-0
// Each runner's files are in collection order (see inCollectionOrder).
func (tp *TestPlanner) CreateTestSplits(testFiles map[string]int, parallelRunners int, testFilesOutputPath string) error {
	if tp.planMetadata.Platform == "python" && parallelRunners <= 1 && hasDuplicateBasenames(testFiles) {
		// Single-runner distribution copies files without separating them, so
		// pytest same-basename import collisions cannot be avoided here.
		for _, group := range basenameCollisionGroups(testFiles) {
			files := make([]string, 0, len(group))
			for _, file := range group {
				files = append(files, file.path)
			}
			slog.Warn("Same-basename test files share a single runner; pytest import collisions cannot be avoided",
				"basename", testFileBasename(files[0]), "files", files,
				"hint", "use more parallel runners, add __init__.py packages, or rename files")
		}
	}
	if parallelRunners > 1 {
		// Distribute test files across parallel runners using weighted list
		// scheduling, and list each runner's in collection order, which
		// pytest runs them in.
		distribution := tp.DistributeWeightedTestFiles(testFiles, parallelRunners)
		for i := range distribution {
			distribution[i] = inCollectionOrder(distribution[i], tp.collectionOrder)
		}
		distribution = expandSplitUnits(distribution, tp.splitLines)
		if err := writeDistributedTestSplits(distribution, constants.TestsSplitDir); err != nil {
			return err
		}
		if err := writeSplitFileTests(tp.splitListed); err != nil {
			return err
		}
	} else {
		// The single runner gets test-files.txt, whose files are whole.
		if err := writeSplitFileTests(nil); err != nil {
			return err
		}
		// For single runner, copy test-files.txt to runner-0
		testFilesData, err := os.ReadFile(testFilesOutputPath)
		if err != nil {
			return fmt.Errorf("failed to read test files from %s: %w", testFilesOutputPath, err)
		}

		if err := writeRunnerSplit(constants.TestsSplitDir, 0, testFilesData); err != nil {
			return err
		}
	}

	return nil
}

type weightedTestFile struct {
	path   string
	weight int
}

func sortedWeightedTestFiles(testFiles map[string]int) []weightedTestFile {
	files := make([]weightedTestFile, 0, len(testFiles))
	for path, weight := range testFiles {
		files = append(files, weightedTestFile{path: path, weight: weight})
	}

	slices.SortFunc(files, func(a, b weightedTestFile) int {
		if a.weight > b.weight {
			return -1
		}
		if a.weight < b.weight {
			return 1
		}
		if a.path < b.path {
			return -1
		}
		if a.path > b.path {
			return 1
		}
		return 0
	})

	return files
}

type splitScore struct {
	parallelRunners int
	wallTime        int
	imbalance       int
	totalRuntime    int
}

func (s splitScore) wallTimeDuration() time.Duration {
	return time.Duration(s.wallTime) * time.Millisecond
}

func (s splitScore) imbalanceDuration() time.Duration {
	return time.Duration(s.imbalance) * time.Millisecond
}

func (s splitScore) totalRuntimeDuration() time.Duration {
	return time.Duration(s.totalRuntime) * time.Millisecond
}

// preparedSplitFiles precomputes the file ordering and same-basename
// collision groups that split placement needs. Preparing once lets runner
// selection score every candidate without re-sorting or regrouping the files.
type preparedSplitFiles struct {
	sortedFiles      []weightedTestFile
	collisionGroups  [][]int // sortedFiles indexes sharing a basename, in placement order
	inCollisionGroup []bool  // whether each sortedFiles entry belongs to a collision group
}

// prepareSplitFiles orders files for weighted scheduling and, when basename
// affinity applies, resolves same-basename collision groups to sortedFiles
// indexes.
func prepareSplitFiles(testFiles map[string]int, basenameAffinity bool) preparedSplitFiles {
	prepared := preparedSplitFiles{sortedFiles: sortedWeightedTestFiles(testFiles)}
	// Allocated unconditionally: the placement loops index it even when
	// no collision groups exist.
	prepared.inCollisionGroup = make([]bool, len(prepared.sortedFiles))
	if !basenameAffinity || !hasDuplicateBasenames(testFiles) {
		return prepared
	}
	indexByPath := make(map[string]int, len(prepared.sortedFiles))
	for i, file := range prepared.sortedFiles {
		indexByPath[file.path] = i
	}
	prepared.inCollisionGroup = make([]bool, len(prepared.sortedFiles))
	for _, group := range basenameCollisionGroups(testFiles) {
		indexes := make([]int, len(group))
		for i, file := range group {
			indexes[i] = indexByPath[file.path]
			prepared.inCollisionGroup[indexes[i]] = true
		}
		prepared.collisionGroups = append(prepared.collisionGroups, indexes)
	}
	return prepared
}

// scoreRunnerSplit scores a candidate runner count by simulating the exact
// placement used to create test splits, including Python basename affinity
// when enabled. Scoring must match split creation, or the selected runner
// count could report a target-meeting plan whose generated splits miss the
// target.
func scoreRunnerSplit(testFiles map[string]int, parallelRunners int, basenameAffinity bool) splitScore {
	return scorePreparedRunnerSplit(prepareSplitFiles(testFiles, basenameAffinity), parallelRunners)
}

// scorePreparedRunnerSplit scores a candidate against already prepared files
// without building runner file lists, so wide parallelism ranges stay cheap.
func scorePreparedRunnerSplit(prepared preparedSplitFiles, parallelRunners int) splitScore {
	builder := newTestSplitBuilder(parallelRunners)
	builder.placePreparedFiles(prepared, nil)
	return builder.score()
}

type testSplitBuilder struct {
	parallelRunners int
	loads           minLoadHeap
}

func newTestSplitBuilder(parallelRunners int) testSplitBuilder {
	if parallelRunners <= 0 {
		parallelRunners = 1
	}

	return testSplitBuilder{
		parallelRunners: parallelRunners,
		loads:           makeMinLoadHeap(parallelRunners),
	}
}

func (b *testSplitBuilder) addFile(weight int) int {
	lightestRunner := heap.Pop(&b.loads).(runnerLoad)
	lightestRunner.load += weight
	heap.Push(&b.loads, lightestRunner)
	return lightestRunner.index
}

func (b *testSplitBuilder) distributeFiles(testFiles map[string]int, basenameAffinity bool) [][]string {
	result, unavoidableCollisions := b.placeFiles(testFiles, basenameAffinity)
	for basename, files := range unavoidableCollisions {
		slog.Warn("Same-basename test files exceed the runner count; pytest import collisions cannot be avoided",
			"basename", basename, "files", files, "parallelRunners", b.parallelRunners)
	}
	return result
}

// placeFiles distributes files across runners without logging, so candidate
// scoring can reuse the exact split-creation placement.
func (b *testSplitBuilder) placeFiles(testFiles map[string]int, basenameAffinity bool) ([][]string, map[string][]string) {
	return b.placePrepared(prepareSplitFiles(testFiles, basenameAffinity))
}

func (b *testSplitBuilder) placePrepared(prepared preparedSplitFiles) ([][]string, map[string][]string) {
	assignments := make([]int, len(prepared.sortedFiles))
	collisions := b.placePreparedFiles(prepared, assignments)
	// Rebuild the runner lists in placement order: same-basename groups
	// first, then the remaining files by descending weight.
	result := make([][]string, b.parallelRunners)
	for i := range result {
		result[i] = []string{}
	}
	for _, group := range prepared.collisionGroups {
		for _, fileIndex := range group {
			runnerIndex := assignments[fileIndex]
			result[runnerIndex] = append(result[runnerIndex], prepared.sortedFiles[fileIndex].path)
		}
	}
	for i, file := range prepared.sortedFiles {
		if prepared.inCollisionGroup[i] {
			continue
		}
		result[assignments[i]] = append(result[assignments[i]], file.path)
	}
	return result, collisions
}

// placePreparedFiles applies the split-creation placement to the builder's
// runner loads. When assignments is non-nil, the chosen runner index is
// recorded for every sortedFiles entry; load-only scoring passes nil so no
// output lists are constructed. It returns same-basename groups that could
// not be placed on distinct runners.
func (b *testSplitBuilder) placePreparedFiles(prepared preparedSplitFiles, assignments []int) map[string][]string {
	var collisions map[string][]string
	for _, group := range prepared.collisionGroups {
		// The group's files on each runner: a unit goes where no other file
		// of the group is, and a split file's next part goes beside its other
		// parts when a runner free of the group's files must stay free for
		// each of the group's files not placed yet.
		held := make(map[int][]string, len(group))
		waiting := make(map[string]bool, len(group))
		for _, fileIndex := range group {
			waiting[splitPartFile(prepared.sortedFiles[fileIndex].path)] = true
		}
		for _, fileIndex := range group {
			unit := prepared.sortedFiles[fileIndex]
			file := splitPartFile(unit.path)
			first := waiting[file]
			delete(waiting, file)
			free := b.parallelRunners - len(held)
			runnerIndex, ok := b.lightestRunnerFor(held, file, first || free > len(waiting))
			if !ok {
				// More same-basename files than runners: the collision cannot
				// be avoided; place the rest for balance and report it.
				if collisions == nil {
					collisions = make(map[string][]string)
				}
				basename := filepath.Base(file)
				collisions[basename] = append(collisions[basename], unit.path)
				runnerIndex = b.addFile(unit.weight)
			} else {
				b.addLoadToRunner(runnerIndex, unit.weight)
			}
			if !slices.Contains(held[runnerIndex], file) {
				held[runnerIndex] = append(held[runnerIndex], file)
			}
			if assignments != nil {
				assignments[fileIndex] = runnerIndex
			}
		}
	}
	for i, file := range prepared.sortedFiles {
		if prepared.inCollisionGroup[i] {
			continue
		}
		runnerIndex := b.addFile(file.weight)
		if assignments != nil {
			assignments[i] = runnerIndex
		}
	}
	return collisions
}

// lightestRunnerFor returns the least-loaded runner for a unit of file, one
// of a collision group whose files each runner holds in held: one that holds
// only file's other parts, or, with takeFree, one that holds none of the
// group's files. It prefers lower runner indexes on ties.
func (b *testSplitBuilder) lightestRunnerFor(held map[int][]string, file string, takeFree bool) (int, bool) {
	best := -1
	bestLoad := 0
	for _, load := range b.loads {
		files := held[load.index]
		if !slices.Equal(files, []string{file}) && (!takeFree || len(files) > 0) {
			continue
		}
		if best == -1 || load.load < bestLoad || (load.load == bestLoad && load.index < best) {
			best = load.index
			bestLoad = load.load
		}
	}
	return best, best != -1
}

// addLoadToRunner adds weight to a runner by index, keeping the heap valid.
func (b *testSplitBuilder) addLoadToRunner(index int, weight int) {
	for i := range b.loads {
		if b.loads[i].index == index {
			b.loads[i].load += weight
			heap.Fix(&b.loads, i)
			return
		}
	}
}

func (b testSplitBuilder) score() splitScore {
	minLoad, maxLoad, totalLoad := loadStats(b.loads)
	return splitScore{
		parallelRunners: b.parallelRunners,
		wallTime:        maxLoad,
		imbalance:       maxLoad - minLoad,
		totalRuntime:    totalLoad,
	}
}

type runnerLoad struct {
	index int
	load  int
}

type minLoadHeap []runnerLoad

func (h minLoadHeap) Len() int {
	return len(h)
}

func (h minLoadHeap) Less(i, j int) bool {
	if h[i].load == h[j].load {
		return h[i].index < h[j].index
	}
	return h[i].load < h[j].load
}

func (h minLoadHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
}

func (h *minLoadHeap) Push(x any) {
	*h = append(*h, x.(runnerLoad))
}

func (h *minLoadHeap) Pop() any {
	old := *h
	n := len(old)
	x := old[n-1]
	*h = old[:n-1]
	return x
}

func makeMinLoadHeap(parallelRunners int) minLoadHeap {
	loads := make(minLoadHeap, parallelRunners)
	for i := range loads {
		loads[i] = runnerLoad{index: i}
	}
	heap.Init(&loads)
	return loads
}

func loadStats(loads []runnerLoad) (int, int, int) {
	minLoad := loads[0].load
	maxLoad := loads[0].load
	totalLoad := loads[0].load
	for _, load := range loads[1:] {
		if load.load < minLoad {
			minLoad = load.load
		}
		if load.load > maxLoad {
			maxLoad = load.load
		}
		totalLoad += load.load
	}
	return minLoad, maxLoad, totalLoad
}

func writeDistributedTestSplits(distribution [][]string, testsSplitDir string) error {
	for i, runnerFiles := range distribution {
		runnerContent := strings.Join(runnerFiles, "\n")
		if len(runnerFiles) > 0 {
			runnerContent += "\n"
		}

		if err := writeRunnerSplit(testsSplitDir, i, []byte(runnerContent)); err != nil {
			return err
		}
	}

	return nil
}

func writeRunnerSplit(testsSplitDir string, runnerIndex int, content []byte) error {
	if err := os.MkdirAll(testsSplitDir, 0755); err != nil {
		return fmt.Errorf("failed to create tests-split directory %s: %w", testsSplitDir, err)
	}

	runnerFilePath := filepath.Join(testsSplitDir, fmt.Sprintf("runner-%d", runnerIndex))
	if err := os.WriteFile(runnerFilePath, content, 0644); err != nil {
		return fmt.Errorf("failed to write runner-%d files to %s: %w", runnerIndex, runnerFilePath, err)
	}

	return nil
}
