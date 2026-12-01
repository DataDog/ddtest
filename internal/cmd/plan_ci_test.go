package cmd

import (
	"bytes"
	"os"
	"os/exec"
	"testing"

	"github.com/DataDog/ddtest/internal/settings"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

func TestDiscoverGitLabCommandsWithoutWorkerRuntime(t *testing.T) {
	t.Chdir(t.TempDir())
	planTestSettings(t)
	viper.Set("runtime_tags", "")
	settings.Init()
	for _, args := range [][]string{
		{"init", "-q"}, {"remote", "add", "origin", "https://example.com/org/repo.git"},
		{"-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-qm", "initial"},
	} {
		out, err := exec.Command("git", args...).CombinedOutput()
		require.NoError(t, err, string(out))
	}
	planTestFile(t, "tests/test_one.py", "raise RuntimeError('must not execute')\n")
	planTestFile(t, "ci.yml", "feature:\n  script: [scripts/run-tests -- --ddtrace]\n  variables:\n    TEST_SUITE: feature\n    TEST_ENVIRONMENTS_1: fixed\n")
	planTestFile(t, "envs.json", "{\"suites\":[{\"name\":\"feature\",\"venvs\":[{\"hash\":\"fixed\",\"python_version\":\"3.12\",\"command\":\"pytest {cmdargs} tests\"}]}]}")
	planTestFile(t, ".testoptimization/runner/parallel-runners.txt", "saved plan")
	writeListingRunner(t, "envs.json")
	command := catalogTestCommand()
	command.SetContext(t.Context())
	var output bytes.Buffer
	command.SetOut(&output)
	catalog, err := discoverCI(command, "gitlab", "ci.yml")
	require.NoError(t, err)
	require.Empty(t, output.String())
	require.Len(t, catalog.Jobs, 1)
	require.Len(t, catalog.Jobs[0].Commands, 1)
	entry := catalog.Jobs[0].Commands[0]
	require.Empty(t, entry.Unresolved)
	require.Equal(t, []string{"pytest", "--ddtrace", "tests"}, entry.Argv)
	require.Empty(t, entry.CandidateTestFiles)
	require.Equal(t, "https://example.com/org/repo.git", catalog.RepositoryURL)
	require.Len(t, catalog.SHA, 40)
	require.NotContains(t, output.String(), "runtime.version")
	saved, err := os.ReadFile(".testoptimization/runner/parallel-runners.txt")
	require.NoError(t, err)
	require.Equal(t, "saved plan", string(saved))
}

func TestPlanRejectsIncompleteOrMixedCIFlags(t *testing.T) {
	for _, args := range [][]string{
		{"--ci-provider", "gitlab"},
		{"--ci-config", "ci.yml"},
		{"--ci-provider", "gitlab", "--ci-config", "ci.yml", "--command", "pytest"},
		{"--ci-provider", "gitlab", "--ci-config", "ci.yml", "--output", "selection.json", "tests"},
		{"--commands", "old.json", "--output", "selection.json"},
	} {
		command := catalogTestCommand()
		command.SetArgs(args)
		require.Error(t, command.Execute(), args)
	}
}

func writeListingRunner(t *testing.T, metadata string) {
	t.Helper()
	planTestFile(t, "scripts/run-tests", "#!/bin/sh\n[ \"$1 $2\" = \"--list --all-suites\" ] || exit 97\n/bin/cat "+metadata+"\n")
	require.NoError(t, os.Chmod("scripts/run-tests", 0755))
}
