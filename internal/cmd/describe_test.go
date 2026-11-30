package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/DataDog/ddtest/internal/framework"
	"github.com/DataDog/ddtest/internal/git"
	"github.com/DataDog/ddtest/internal/platform"
	"github.com/DataDog/ddtest/internal/settings"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

const describeRuntimeTags = `{"runtime.name":"CPython","runtime.version":"3.12.9","os.platform":"Linux","os.architecture":"x86_64","os.version":"worker"}`

func describeTestSettings(t *testing.T) {
	t.Helper()
	viper.Reset()
	t.Cleanup(func() { viper.Reset(); settings.Init(); git.ResetCheckout() })
	viper.Set("runtime_tags", describeRuntimeTags)
	settings.Init()
	git.ResetCheckout()
}

func describeTestFile(t *testing.T, name, contents string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(name), 0755))
	require.NoError(t, os.WriteFile(name, []byte(contents), 0644))
}

func TestDescribePytestFiles(t *testing.T) {
	t.Chdir(t.TempDir())
	describeTestSettings(t)
	describeTestFile(t, "pytest.ini", "[pytest]\ntestpaths = defaults\npython_files = check_*.py\n")
	for _, name := range []string{"tests/check_one.py", "tests/nested/check_two.py", "tests/test_ignored.py",
		"tests/conftest.py", "tests/.venv/check_dependency.py", "other/check_other.py"} {
		describeTestFile(t, name, "raise RuntimeError('must not import tests')\n")
	}
	files, roots, err := framework.NewPytest(platform.NewPython()).CandidateFiles(context.Background(), []string{"tests/", "tests/../tests/nested/"})
	require.NoError(t, err)
	require.Equal(t, []string{"tests/check_one.py", "tests/nested/check_two.py"}, files)
	require.Equal(t, []string{"tests", "tests/nested"}, roots)
	viper.Set("tests_exclude_pattern", "**/nested/**")
	settings.Init()
	files, _, err = framework.NewPytest(platform.NewPython()).CandidateFiles(context.Background(), []string{"tests"})
	require.NoError(t, err)
	require.Equal(t, []string{"tests/check_one.py"}, files)
}

func TestDescribeRejectsInvalidRootsAndEmptyInventory(t *testing.T) {
	t.Chdir(t.TempDir())
	describeTestSettings(t)
	describeTestFile(t, "empty/helper.py", "")
	for _, root := range []string{"", "../outside", filepath.Join(string(filepath.Separator), "outside"), "missing", "empty/helper.py", "empty"} {
		_, _, err := framework.NewPytest(platform.NewPython()).CandidateFiles(context.Background(), []string{root})
		require.Error(t, err, root)
	}
}

func TestDescribePytestArgv(t *testing.T) {
	actual, err := framework.PytestCommandArguments([]string{"pytest", "-k", "alpha and not beta", "tests"}, "--ddtrace -m 'fast or smoke'")
	require.NoError(t, err)
	require.Equal(t, []string{"pytest", "--ddtrace", "-m", "fast or smoke", "-k", "alpha and not beta", "tests"}, actual)
	actual, err = framework.PytestCommandArguments([]string{"python", "-m", "pytest", "tests"}, "--ddtrace")
	require.NoError(t, err)
	require.Equal(t, []string{"python", "-m", "pytest", "--ddtrace", "tests"}, actual)
	for _, args := range [][]string{{}, {"bash", "-c", "pytest"}, {"pytest", "tests", "&&", "publish"}} {
		_, err = framework.PytestCommandArguments(args, "")
		require.Error(t, err)
	}
	_, err = framework.PytestCommandArguments([]string{"pytest"}, "'unclosed")
	require.Error(t, err)
}

func TestDescribeRequiresCompleteSuppliedRuntime(t *testing.T) {
	describeTestSettings(t)
	viper.Set("runtime_tags", `{"runtime.name":"CPython"}`)
	settings.Init()
	_, err := describeConfigurations(context.Background(), "", []string{"pytest"})
	require.ErrorContains(t, err, "missing runtime.version")
	viper.Set("runtime_tags", "invalid")
	settings.Init()
	_, err = describeConfigurations(context.Background(), "", []string{"pytest"})
	require.Error(t, err)
}

func TestDescribeExportsCatalogWithoutExecutingTestsOrChangingPlan(t *testing.T) {
	t.Chdir(t.TempDir())
	describeTestSettings(t)
	for _, args := range [][]string{
		{"init", "-q"}, {"remote", "add", "origin", "https://user:password@example.com/org/repo.git"},
		{"-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-qm", "initial"},
	} {
		output, err := exec.Command("git", args...).CombinedOutput()
		require.NoError(t, err, string(output))
	}
	describeTestFile(t, "tests/test_one.py", "raise RuntimeError('must not collect tests')\n")
	describeTestFile(t, ".testoptimization/runner/parallel-runners.txt", "saved plan\n")
	t.Setenv("DD_SERVICE", "feature-tests")
	t.Setenv("DD_ENV", "ci")
	t.Setenv("_CI_DD_ENV", "worker-ci")
	t.Setenv("PYTEST_ADDOPTS", "--ddtrace")
	t.Setenv("_DD_CIVISIBILITY_ITR_SUITE_MODE", "true")
	t.Setenv("DD_API_KEY", "must-not-appear")
	root := &cobra.Command{Use: "ddtest"}
	root.PersistentFlags().String("test-skipping-mode", "test", "")
	root.AddCommand(newDescribeCommand())
	var output bytes.Buffer
	root.SetOut(&output)
	root.SetArgs([]string{"describe", "--id", "feature/environment", "--test-root", "tests", "--output", "catalog.json", "--", "pytest", "tests"})
	require.NoError(t, root.Execute())
	var actual commandDescription
	require.NoError(t, json.Unmarshal(output.Bytes(), &actual))
	require.Equal(t, 2, actual.SchemaVersion)
	require.Equal(t, describedCommand{ID: "feature/environment", Argv: []string{"pytest", "--ddtrace", "tests"}, Cwd: ".", TestRoots: []string{"tests"}}, actual.Command)
	require.Equal(t, []string{"tests/test_one.py"}, actual.CandidateTestFiles)
	require.Equal(t, "feature-tests", actual.TIARequest.Service)
	require.Equal(t, "worker-ci", actual.TIARequest.Env)
	require.Equal(t, "https://example.com/org/repo.git", actual.TIARequest.RepositoryURL)
	require.Len(t, actual.TIARequest.SHA, 40)
	require.Equal(t, settings.TestSkippingLevelSuite, actual.TIARequest.TestLevel)
	require.Equal(t, "worker", actual.TIARequest.Configurations["os.version"])
	require.NotContains(t, output.String(), "must-not-appear")
	require.NotContains(t, output.String(), "password")
	written, err := os.ReadFile("catalog.json")
	require.NoError(t, err)
	require.Equal(t, output.Bytes(), written)
	saved, err := os.ReadFile(".testoptimization/runner/parallel-runners.txt")
	require.NoError(t, err)
	require.Equal(t, "saved plan\n", string(saved))
}

func TestDescribeRequiresExplicitCommandAndIdentity(t *testing.T) {
	for _, args := range [][]string{
		{"describe", "--id", "feature", "--test-root", "tests", "pytest", "tests"},
		{"describe", "--id", "feature", "--test-root", "tests", "--"},
		{"describe", "--test-root", "tests", "--", "pytest", "tests"},
		{"describe", "--id", "", "--test-root", "tests", "--", "pytest", "tests"},
	} {
		root := &cobra.Command{Use: "ddtest", SilenceErrors: true, SilenceUsage: true}
		root.AddCommand(newDescribeCommand())
		root.SetArgs(args)
		require.Error(t, root.Execute())
	}
}

func TestDescribePytestEntryPointRequiresAnExplicitRuntime(t *testing.T) {
	describeTestSettings(t)
	viper.Set("runtime_tags", "")
	settings.Init()
	_, err := describeConfigurations(context.Background(), "", []string{"pytest"})
	require.ErrorContains(t, err, "--python or complete --runtime-tags")
}

func TestDescribeRuntimeOverrideAvoidsTheCommandInterpreter(t *testing.T) {
	describeTestSettings(t)
	tags, err := describeConfigurations(context.Background(), "", []string{"missing/python", "-m", "pytest"})
	require.NoError(t, err)
	require.Equal(t, "3.12.9", tags["runtime.version"])
}

func TestDescribePreservesCustomConfigurations(t *testing.T) {
	describeTestSettings(t)
	t.Setenv("DD_TAGS", "ordinary:ignored,test.configuration.variant:worker,test.configuration.empty:")
	tags, err := describeConfigurations(context.Background(), "", []string{"pytest"})
	require.NoError(t, err)
	require.Equal(t, "worker", tags["test.configuration.variant"])
	require.Contains(t, tags, "test.configuration.empty")
	require.NotContains(t, tags, "ordinary")
	viper.Set("runtime_tags", `{"runtime.name":"CPython","runtime.version":"3.12.9","os.platform":"Linux","os.architecture":"x86_64","os.version":"worker","test.configuration.variant":"declared"}`)
	settings.Init()
	tags, err = describeConfigurations(context.Background(), "", []string{"pytest"})
	require.NoError(t, err)
	require.Equal(t, "declared", tags["test.configuration.variant"])
}

func TestDescribeUsesEffectiveIdentityDefaults(t *testing.T) {
	describeRepositoryFixture(t)
	describeTestSettings(t)
	describeTestFile(t, "tests/test_case.py", "raise AssertionError('must not import')\n")
	t.Setenv("DD_SERVICE", "")
	t.Setenv("DD_ENV", "")
	t.Setenv("_CI_DD_ENV", "")
	require.NoError(t, os.Unsetenv("_CI_DD_ENV"))
	command := newDescribeCommand()
	var output bytes.Buffer
	command.SetOut(&output)
	command.SetArgs([]string{"--id", "unit", "--test-root", "tests", "--", "pytest", "tests"})
	require.NoError(t, command.Execute())
	var description commandDescription
	require.NoError(t, json.Unmarshal(output.Bytes(), &description))
	require.Equal(t, "repo", description.TIARequest.Service)
	require.Equal(t, "none", description.TIARequest.Env)
}

func TestDescribeRejectsDiscoveryOverrides(t *testing.T) {
	for _, options := range [][]string{{"-o", "python_files=check_*.py"}, {"-opython_files=check_*.py"}, {"--override-ini=python_files=check_*.py"}, {"--override-ini", "python_files=check_*.py"}, {"-c", "alternate.ini"}, {"-calternate.ini"}} {
		_, err := framework.PytestCommandArguments(append([]string{"pytest"}, options...), "")
		require.ErrorContains(t, err, "unsupported pytest discovery override")
	}
	_, err := framework.PytestCommandArguments([]string{"pytest", "tests"}, "-o python_files=check_*.py")
	require.ErrorContains(t, err, "unsupported pytest discovery override")
}

func TestFilterTestsLocation(t *testing.T) {
	files := []string{"tests/test_apps.py", "tests/test_views.py", "tests/sub/test_x.py"}
	kept, err := filterTestsLocation(files, "tests/test_[a-h]*.py")
	require.NoError(t, err)
	require.Equal(t, []string{"tests/test_apps.py"}, kept)
	kept, err = filterTestsLocation(files, "")
	require.NoError(t, err)
	require.Equal(t, files, kept)
	_, err = filterTestsLocation(files, "nothing/*.py")
	require.Error(t, err)
	_, err = filterTestsLocation(files, "tests/[")
	require.Error(t, err)
}
