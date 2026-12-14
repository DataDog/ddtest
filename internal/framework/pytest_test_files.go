package framework

import (
	"path"
	"slices"
	"strings"

	"github.com/DataDog/ddtest/internal/testoptimization"
)

// TestFileMatcher learns from tests, which an earlier collection found, which other files pytest can collect
// doctests from: files with the extension of a file whose doctests the collection found, when pytest's default
// names don't find that file. Such a file is a module whose doctests --doctest-modules collects, or a text file
// --doctest-glob names. Any file with its extension can then hold doctests: an edited module can gain doctests, and
// a new file can have its own. The changed paths don't tell an added file from an edited one, so each such file
// counts, the test files themselves among them.
func (p *PyTest) TestFileMatcher(tests []testoptimization.Test) TestFileMatcher {
	extensions := map[string]bool{}
	for _, test := range tests {
		if file := test.SuiteSourceFile; file != "" && !p.IsDefaultTestFile(file) && isDoctest(test, file) {
			extensions[path.Ext(file)] = true
		}
	}
	return doctestFiles{extensions: extensions}
}

// doctestFiles are the files with the extension of a test file that holds doctests.
type doctestFiles struct {
	extensions map[string]bool
}

func (d doctestFiles) MayHoldTests(file string) bool {
	return d.extensions[path.Ext(file)]
}

// isDoctest reports whether test is a doctest of file, by the name pytest gives it. A text file's doctest is named
// after the file. A module's doctest is named after the dotted name of the object it documents, which starts with
// the module's import name, so with the end of the module's path. Test functions have no dots in their names, and
// methods and parametrized tests have :: or [.
func isDoctest(test testoptimization.Test, file string) bool {
	if path.Ext(file) != ".py" {
		return test.Name == path.Base(file)
	}
	if strings.ContainsAny(test.Name, ":[") {
		return false
	}
	names := strings.Split(test.Name, ".")
	parts := strings.Split(strings.TrimSuffix(file, ".py"), "/")
	if parts[len(parts)-1] == "__init__" {
		parts = parts[:len(parts)-1]
	}
	for length := 1; length <= min(len(names), len(parts)); length++ {
		if slices.Equal(names[:length], parts[len(parts)-length:]) {
			return true
		}
	}
	return false
}
