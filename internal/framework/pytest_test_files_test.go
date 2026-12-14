package framework

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/ddtest/internal/testoptimization"
)

func TestPytestTestFileMatcher(t *testing.T) {
	pytest := NewPytest(nil)
	matcherOf := func(tests ...testoptimization.Test) TestFileMatcher { return pytest.TestFileMatcher(tests) }
	test := func(file, name string) testoptimization.Test {
		return testoptimization.Test{Name: name, SuiteSourceFile: file}
	}

	// Doctests of a module, which --doctest-modules collects.
	modules := matcherOf(test("src/shapes/area.py", "shapes.area.area"), test("tests/test_area.py", "test_area"))
	for _, path := range []string{"src/shapes/area.py", "src/shapes/volume.py", "src/solids/cube.py", "tests/check_area.py"} {
		require.True(t, modules.MayHoldTests(path), path)
	}
	for _, path := range []string{"README.md", "docs/guide.rst", "src/shapes/table.csv"} {
		require.False(t, modules.MayHoldTests(path), path)
	}

	// Doctests of a text file, which --doctest-glob names.
	guides := matcherOf(test("docs/guide.rst", "guide.rst"))
	require.True(t, guides.MayHoldTests("docs/install.rst"))
	require.False(t, guides.MayHoldTests("src/shapes/area.py"))

	// Without doctests: tests of files a custom python_files pattern names, or of pytest's default names, even
	// with a name like a doctest's.
	require.False(t, matcherOf(test("tests/check_area.py", "test_area"), test("tests/check_area.py", "TestArea::test_size")).MayHoldTests("tests/check_volume.py"))
	require.False(t, matcherOf(test("tests/test_area.py", "test_area.area")).MayHoldTests("src/shapes/area.py"))
}

func TestIsDoctest(t *testing.T) {
	for _, scenario := range []struct {
		file, name string
		doctest    bool
	}{
		{file: "networkx/algorithms/dag.py", name: "networkx.algorithms.dag.topological_sort", doctest: true},
		{file: "src/shapes/area.py", name: "shapes.area.Area.size", doctest: true},
		{file: "src/shapes/area.py", name: "area.area", doctest: true},
		{file: "src/shapes/area.py", name: "area", doctest: true},
		{file: "src/shapes/__init__.py", name: "shapes.Shape", doctest: true},
		{file: "src/shapes/__init__.py", name: "shapes", doctest: true},
		{file: "docs/guide.rst", name: "guide.rst", doctest: true},
		{file: "tests/check_area.py", name: "test_area"},
		{file: "tests/check_area.py", name: "TestArea::test_size"},
		{file: "tests/check_area.py", name: "test_size[1.5]"},
		{file: "src/shapes/area.py", name: "volume.cube"},
		{file: "docs/guide.rst", name: "test_guide"},
	} {
		require.Equal(t, scenario.doctest, isDoctest(testoptimization.Test{Name: scenario.name}, scenario.file), scenario.name)
	}
}
