package planner

import (
	"cmp"
	"slices"
	"strconv"
	"strings"
)

// recordCollectionOrder notes file's place in the order discovery listed the
// tests, as the tests.json that ddtrace writes lists them: the order of the
// first test of each file. pytest runs its arguments in the order it gets
// them, and some tests depend on what ran before them, so the runners' lists
// keep that order (see inCollectionOrder).
func (tp *TestPlanner) recordCollectionOrder(file string) {
	if tp.collectionOrder == nil {
		tp.collectionOrder = make(map[string]int)
	}
	if _, ok := tp.collectionOrder[file]; !ok {
		tp.collectionOrder[file] = len(tp.collectionOrder)
	}
}

// inCollectionOrder sorts the units of a runner by the place of their files
// in order, and the parts of one split file by their number, so that a part
// keeps its file's place. Units of files order does not have come last, by
// path.
func inCollectionOrder(units []string, order map[string]int) []string {
	sorted := slices.Clone(units)
	slices.SortStableFunc(sorted, func(a, b string) int {
		fileA, fileB := splitPartFile(a), splitPartFile(b)
		rankA, orderedA := order[fileA]
		rankB, orderedB := order[fileB]
		if orderedA != orderedB {
			if orderedA {
				return -1
			}
			return 1
		}
		if orderedA && rankA != rankB {
			return cmp.Compare(rankA, rankB)
		}
		if fileA != fileB {
			return cmp.Compare(fileA, fileB)
		}
		return cmp.Compare(splitPartNumber(a), splitPartNumber(b))
	})
	return sorted
}

// inputOrder is the order of the files of units, as a runner's list gives
// them.
func inputOrder(units []string) map[string]int {
	order := make(map[string]int, len(units))
	for _, unit := range units {
		file := splitPartFile(unit)
		if _, ok := order[file]; !ok {
			order[file] = len(order)
		}
	}
	return order
}

// splitPartNumber is the number of a part of a split file, such as 2 for
// "tests/test_a.py[2/3]", and 0 for a unit that is not a part.
func splitPartNumber(unit string) int {
	file := splitPartFile(unit)
	if file == unit || strings.Contains(unit, "::") {
		return 0
	}
	part, _, _ := strings.Cut(unit[len(file)+1:len(unit)-1], "/")
	number, _ := strconv.Atoi(part)
	return number
}
