package framework

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func writeConfigFixture(t *testing.T, files map[string]string) {
	t.Helper()
	for name, contents := range files {
		require.NoError(t, os.MkdirAll(filepath.Dir(name), 0755))
		require.NoError(t, os.WriteFile(name, []byte(contents), 0644))
	}
}

func TestPytestCommandConfigFile(t *testing.T) {
	pytest := NewPytest(nil)
	for name, tc := range map[string]struct {
		files map[string]string
		args  []string
		want  string
	}{
		"none":                         {files: map[string]string{"tests/test_a.py": ""}, args: []string{"tests"}, want: ""},
		"pytest.ini even when empty":   {files: map[string]string{"pytest.ini": "", "pyproject.toml": "[tool.pytest.ini_options]\n"}, want: "pytest.ini"},
		"pytest.toml first":            {files: map[string]string{"pytest.toml": "[pytest]\n", "pytest.ini": ""}, want: "pytest.toml"},
		"pyproject with ini options":   {files: map[string]string{"pyproject.toml": "[tool.pytest.ini_options]\naddopts = \"-q\"\n"}, want: "pyproject.toml"},
		"pyproject with native table":  {files: map[string]string{"pyproject.toml": "[tool.pytest]\naddopts = [\"-q\"]\n"}, want: "pyproject.toml"},
		"pyproject without pytest":     {files: map[string]string{"pyproject.toml": "[tool.ruff]\n", "tox.ini": "[pytest]\n"}, want: "tox.ini"},
		"tox.ini without pytest":       {files: map[string]string{"tox.ini": "[tox]\n", "setup.cfg": "[tool:pytest]\n"}, want: "setup.cfg"},
		"setup.cfg without pytest":     {files: map[string]string{"setup.cfg": "[metadata]\n"}, want: ""},
		"explicit -c":                  {files: map[string]string{"pytest.ini": ""}, args: []string{"-c", "ci/alternate.ini", "tests"}, want: "ci/alternate.ini"},
		"attached -c value":            {files: map[string]string{"pytest.ini": ""}, args: []string{"tests/test_skip.py", "-ccustom.ini"}, want: "custom.ini"},
		"attached -c= value":           {files: map[string]string{"pytest.ini": ""}, args: []string{"-c=custom.ini"}, want: "custom.ini"},
		"attached then separate -c":    {files: map[string]string{"pytest.ini": ""}, args: []string{"-cfirst.ini", "-c", "second.ini"}, want: "second.ini"},
		"the last -c wins":             {files: map[string]string{"pytest.ini": ""}, args: []string{"-c", "from-addopts.ini", "tests", "-c", "cli.ini"}, want: "cli.ini"},
		"explicit --config-file=":      {files: map[string]string{"pytest.ini": ""}, args: []string{"--config-file=ci/alternate.ini"}, want: "ci/alternate.ini"},
		"nearer the path arguments":    {files: map[string]string{"pytest.ini": "", "tests/unit/pytest.ini": "", "tests/unit/test_a.py": ""}, args: []string{"tests/unit/test_a.py::test_a"}, want: "tests/unit/pytest.ini"},
		"common directory of paths":    {files: map[string]string{"pytest.ini": "", "a/pytest.ini": "", "a/test_a.py": "", "b/test_b.py": ""}, args: []string{"a", "b"}, want: "pytest.ini"},
		"option values are not paths":  {files: map[string]string{"pytest.ini": "", "a/pytest.ini": ""}, args: []string{"-k", "a"}, want: "pytest.ini"},
		"no search above the checkout": {files: map[string]string{"tests/test_a.py": ""}, args: []string{"../../.."}, want: ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			writeConfigFixture(t, tc.files)
			require.Equal(t, tc.want, pytest.CommandConfigFile(tc.args))
		})
	}
}

func TestPytestCommandPluginGroup(t *testing.T) {
	require.Equal(t, "pytest11", NewPytest(nil).CommandPluginGroup())
}

func TestPytestAffectsCollection(t *testing.T) {
	pytest := NewPytest(nil)
	for _, path := range []string{"tests/test_new.py", "tests/unit/shapes_test.py", "conftest.py", "tests/conftest.py",
		"tests/__init__.py", "pyproject.toml", "ci/pytest.ini", "setup.cfg", "tox.ini", "pytest.toml"} {
		require.True(t, pytest.AffectsCollection(path), path)
	}
	for _, path := range []string{"src/shapes/area.py", "README.md", "tests/helpers.py", "docs/test_plan.md", "contest.py"} {
		require.False(t, pytest.AffectsCollection(path), path)
	}
}

func TestPytestIsDefaultTestFile(t *testing.T) {
	pytest := NewPytest(nil)
	for _, path := range []string{"tests/test_new.py", "tests/unit/shapes_test.py", "test_root.py"} {
		require.True(t, pytest.IsDefaultTestFile(path), path)
	}
	for _, path := range []string{"src/shapes/area.py", "tests/check_area.py", "docs/guide.rst", "tests/conftest.py", "tests/__init__.py", "docs/test_plan.md"} {
		require.False(t, pytest.IsDefaultTestFile(path), path)
	}
}
