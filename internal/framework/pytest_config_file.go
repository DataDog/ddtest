package framework

import (
	"bufio"
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

// pytestConfigFileNames are the files pytest reads its configuration from, in the order it checks them in each
// directory.
var pytestConfigFileNames = []string{"pytest.toml", ".pytest.toml", "pytest.ini", ".pytest.ini", "pyproject.toml", "tox.ini", "setup.cfg"}

// pytestValueOptions are the pytest options whose next argument is a value, not a test path.
var pytestValueOptions = []string{"-c", "--config-file", "--rootdir", "--confcutdir", "--basetemp", "--junitxml",
	"-p", "-k", "-m", "-o", "--override-ini", "--ignore", "--ignore-glob", "--deselect"}

// CommandPluginGroup is the entry point group pytest plugins register.
func (p *PyTest) CommandPluginGroup() string {
	return "pytest11"
}

// CommandConfigFile returns the configuration file pytest reads when it runs with args, the arguments after
// pytest itself preceded by PYTEST_ADDOPTS as pytest reads them, as a slash-separated path relative to the working
// directory, or "" when there is none. An explicit -c or --config-file wins, the last one when there are several,
// so the command line overrides PYTEST_ADDOPTS. Otherwise pytest checks the common directory of the path
// arguments, then each parent; the search stops at the working directory, the repository root.
func (p *PyTest) CommandConfigFile(args []string) string {
	cwd, err := os.Getwd()
	if err != nil {
		return ""
	}
	paths, explicit := []string{}, ""
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if value, ok := strings.CutPrefix(arg, "--config-file="); ok {
			explicit = value
			continue
		}
		if arg == "-c" || arg == "--config-file" {
			if i+1 < len(args) {
				explicit = args[i+1]
			}
			i++
			continue
		}
		if value, ok := strings.CutPrefix(arg, "-c"); ok && !strings.HasPrefix(arg, "--") {
			// pytest takes the short option's value attached too, as -ccustom.ini or -c=custom.ini.
			explicit = strings.TrimPrefix(value, "=")
			continue
		}
		if slices.Contains(pytestValueOptions, arg) {
			i++
			continue
		}
		if strings.HasPrefix(arg, "-") {
			continue
		}
		path, _, _ := strings.Cut(arg, "::")
		if info, err := os.Stat(path); err == nil {
			absolute, err := filepath.Abs(path)
			if err != nil {
				continue
			}
			if !info.IsDir() {
				absolute = filepath.Dir(absolute)
			}
			paths = append(paths, absolute)
		}
	}
	if explicit != "" {
		return relativeConfigPath(cwd, explicit)
	}
	for directory := commonDirectory(cwd, paths); ; directory = filepath.Dir(directory) {
		for _, name := range pytestConfigFileNames {
			candidate := filepath.Join(directory, name)
			if data, err := os.ReadFile(candidate); err == nil && isPytestConfig(name, data) {
				return relativeConfigPath(cwd, candidate)
			}
		}
		if directory == cwd || directory == filepath.Dir(directory) {
			return ""
		}
	}
}

// commonDirectory is the deepest directory that holds every path, when it is inside root, and root otherwise.
func commonDirectory(root string, paths []string) string {
	if len(paths) == 0 {
		return root
	}
	common := paths[0]
	for _, path := range paths[1:] {
		for !isWithin(path, common) {
			parent := filepath.Dir(common)
			if parent == common {
				return root
			}
			common = parent
		}
	}
	if !isWithin(common, root) {
		return root
	}
	return common
}

func isWithin(path, directory string) bool {
	relative, err := filepath.Rel(directory, path)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func relativeConfigPath(cwd, path string) string {
	if !filepath.IsAbs(path) {
		return filepath.ToSlash(filepath.Clean(path))
	}
	relative, err := filepath.Rel(cwd, path)
	if err != nil {
		return ""
	}
	return filepath.ToSlash(relative)
}

// isPytestConfig reports whether a candidate file configures pytest. pytest.ini and .pytest.ini always do, even
// when empty; the other files only with their pytest section.
func isPytestConfig(name string, data []byte) bool {
	switch name {
	case "pytest.ini", ".pytest.ini":
		return true
	case "pytest.toml", ".pytest.toml":
		return hasTOMLTable(data, "pytest")
	case "pyproject.toml":
		return hasTOMLTable(data, "tool", "pytest")
	case "tox.ini":
		return hasIniSection(data, "pytest")
	case "setup.cfg":
		return hasIniSection(data, "tool:pytest")
	}
	return false
}

func hasTOMLTable(data []byte, keys ...string) bool {
	var document map[string]any
	if err := toml.Unmarshal(data, &document); err != nil {
		return false
	}
	var value any = document
	for _, key := range keys {
		table, ok := value.(map[string]any)
		if !ok {
			return false
		}
		if value, ok = table[key]; !ok {
			return false
		}
	}
	_, ok := value.(map[string]any)
	return ok
}

func hasIniSection(data []byte, section string) bool {
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		if strings.TrimSpace(scanner.Text()) == "["+section+"]" {
			return true
		}
	}
	return false
}

// AffectsCollection reports whether a change to path, relative to the repository root, can change which tests
// pytest collects or what it names them: a test file by pytest's default names, a conftest.py or __init__.py, or
// a file pytest may read its configuration from.
func (p *PyTest) AffectsCollection(path string) bool {
	name := filepath.Base(filepath.FromSlash(path))
	if name == "conftest.py" || name == "__init__.py" || slices.Contains(pytestConfigFileNames, name) {
		return true
	}
	return p.IsDefaultTestFile(path)
}

// IsDefaultTestFile reports whether pytest's default python_files names, test_*.py and *_test.py, find path.
// Collection can take tests from other files too: modules whose doctests --doctest-modules collects, text files
// --doctest-glob names, and files a custom python_files pattern names.
func (p *PyTest) IsDefaultTestFile(path string) bool {
	name := filepath.Base(filepath.FromSlash(path))
	return strings.HasSuffix(name, ".py") && (strings.HasPrefix(name, "test_") || strings.HasSuffix(name, "_test.py"))
}
