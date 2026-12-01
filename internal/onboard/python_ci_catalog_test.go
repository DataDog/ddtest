// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package onboard

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/DataDog/ddtest/internal/settings"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

func TestDiscoverPythonGitLabCatalog(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	viper.Reset()
	settings.Init()
	t.Cleanup(func() { viper.Reset(); settings.Init() })
	writeFile(t, root, "pytest.ini", "[pytest]\ntestpaths=other\n")
	writeFile(t, root, "tests/feature/test_one.py", "raise RuntimeError('must not execute')\n")
	writeFile(t, root, "generated.yml", `.base:
  script:
    - scripts/run-tests "${venv_args[@]}" -- --ddtrace
feature:
  extends: .base
  variables:
    TEST_SUITE: feature-suite
    TEST_ENVIRONMENTS_1: "env-a env-b missing"
support:
  script: [build]
`)
	writeFile(t, root, "environments.json", `{"suites":[{"name":"feature-suite","venvs":[
 {"hash":"env-a","python_version":"3.12","packages":"dependency==1","command":"pytest {cmdargs} tests/feature/"},
 {"hash":"env-b","python_version":"3.13","packages":"dependency==2","command":"pytest {cmdargs} tests/feature/"}
 ]}]}`)
	catalog, err := readCatalogFixture(t, root, "generated.yml", "environments.json")
	require.NoError(t, err)
	require.Equal(t, "suite", catalog.TestLevel)
	require.Len(t, catalog.Jobs, 2)
	entries := catalog.Jobs[0].Commands
	require.Len(t, entries, 3)
	for _, entry := range entries[:2] {
		require.Empty(t, entry.Unresolved)
		require.Equal(t, []string{"pytest", "--ddtrace", "tests/feature/"}, entry.Argv)
		require.Empty(t, entry.CandidateTestFiles)
	}
	require.Equal(t, "feature/env-a", entries[0].ID)
	require.Equal(t, "3.13", entries[1].PythonVersion)
	require.NotEmpty(t, entries[2].Unresolved)
	require.Empty(t, entries[2].CandidateTestFiles)
	require.NotEmpty(t, catalog.Jobs[1].Unresolved)
	require.Equal(t, []string{"build"}, catalog.Jobs[1].Script)
	data, err := json.Marshal(catalog)
	require.NoError(t, err)
	require.False(t, strings.Contains(string(data), "os.platform"))
	writeFile(t, root, "environments.json", `{"suites":[{"name":"feature-suite","venvs":[{"hash":"env-a"},{"hash":"env-a"}]}]}`)
	_, err = readCatalogFixture(t, root, "generated.yml", "environments.json")
	require.ErrorContains(t, err, "duplicate environment")
}

func readCatalogFixture(t *testing.T, root, file, metadata string) (PythonCICommandCatalog, error) {
	t.Helper()
	data, err := os.ReadFile(metadata)
	require.NoError(t, err)
	return discoverPythonGitLabCatalog(t.Context(), root, file, data)
}

func TestAutomaticRunnerDiscoveryRetainsEveryInvocation(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	writeFile(t, root, "generated.yml", "unit:\n  script: [scripts/run-tests]\n  variables:\n    TEST_SUITE: unit\n    TEST_ENVIRONMENTS_1: py312\n")
	writeFile(t, root, "checks/a/test_one.py", "raise AssertionError('must not import')\n")
	writeFile(t, root, "checks/b/test_two.py", "raise AssertionError('must not import')\n")
	writeFile(t, root, "scripts/run-tests", `#!/bin/sh
[ "$1 $2" = "--list --all-suites" ] || exit 97
printf listed >> listing-observed
printf '%s' '{"suites":[{"name":"unit","venvs":[{"hash":"py312","python_version":"3.12","invocations":[{"command":"pytest checks/a"},{"command":"pytest checks/b","variables":{"DD_CIVISIBILITY_ITR_ENABLED":"false","DD_API_KEY":"private-runner-value","UNRELATED_TOKEN":"private-runner-value"}}]}]}]}'
`)
	require.NoError(t, os.Chmod("scripts/run-tests", 0755))
	result, err := DiscoverPythonGitLabCatalog(t.Context(), root, "generated.yml")
	require.NoError(t, err)
	require.Len(t, result.Jobs[0].Commands, 2)
	require.Equal(t, "unit/py312/command-1", result.Jobs[0].Commands[0].ID)
	require.Equal(t, []string{"pytest", "checks/a"}, result.Jobs[0].Commands[0].Argv)
	require.Empty(t, result.Jobs[0].Commands[0].CandidateTestFiles)
	require.Equal(t, []string{"pytest", "checks/b"}, result.Jobs[0].Commands[1].Argv)
	require.Empty(t, result.Jobs[0].Commands[1].CandidateTestFiles)
	require.Equal(t, "false", result.Jobs[0].Commands[1].Variables["DD_CIVISIBILITY_ITR_ENABLED"])
	encoded, err := json.Marshal(result)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "private-runner-value")
	require.Empty(t, result.Jobs[0].Commands[0].Configurations)
	observed, err := os.ReadFile("listing-observed")
	require.NoError(t, err)
	require.Equal(t, "listed", string(observed))
}

func TestAutomaticRunnerDiscoveryKeepsListingFailuresVisible(t *testing.T) {
	for _, source := range []string{"#!/bin/sh\n# --list --all-suites\nexit 42\n", "#!/bin/sh\n# --list --all-suites\nprintf invalid-json\n"} {
		t.Run(source, func(t *testing.T) {
			root := t.TempDir()
			t.Chdir(root)
			writeFile(t, root, "generated.yml", "unit:\n  script: [scripts/run-tests]\n  variables:\n    TEST_SUITE: unit\n    TEST_ENVIRONMENTS_1: py312\n")
			writeFile(t, root, "scripts/run-tests", source)
			require.NoError(t, os.Chmod("scripts/run-tests", 0755))
			result, err := DiscoverPythonGitLabCatalog(t.Context(), root, "generated.yml")
			require.NoError(t, err)
			require.NotEmpty(t, result.Unresolved)
			require.NotEmpty(t, result.Jobs[0].Commands[0].Unresolved)
			require.Empty(t, result.Jobs[0].Commands[0].Configurations)
		})
	}
}

func TestAutomaticDiscoveryDoesNotExecuteUnknownRunner(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	writeFile(t, root, "generated.yml", "unit:\n  script: [scripts/run-tests]\n  variables:\n    TEST_SUITE: unit\n    TEST_ENVIRONMENTS_1: py312\n")
	writeFile(t, root, "scripts/run-tests", "#!/bin/sh\nprintf executed > test-command-executed\n")
	require.NoError(t, os.Chmod("scripts/run-tests", 0755))
	result, err := DiscoverPythonGitLabCatalog(t.Context(), root, "generated.yml")
	require.NoError(t, err)
	require.Contains(t, result.Jobs[0].Commands[0].Unresolved, "unsupported runner interface")
	require.NoFileExists(t, "test-command-executed")
}

func TestCICatalogPreservesPytestArgumentsWithoutInferringFiles(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	writeFile(t, root, "generated.yml", "feature:\n  script: [scripts/run-tests -- --maxfail=1]\n  variables:\n    TEST_SUITE: feature\n    TEST_ENVIRONMENTS_1: fixed\n")
	data := []byte(`{"suites":[{"name":"feature","venvs":[{"hash":"fixed","python_version":"3.12","invocations":[{"command":"pytest --config-file other.ini {cmdargs} tests/case.py::test_case","discovery_argv":["worker-launcher","--collect"],"runner_suite":"feature","runner_invocation":2}]}]}]}`)
	catalog, err := discoverPythonGitLabCatalog(t.Context(), root, "generated.yml", data)
	require.NoError(t, err)
	command := catalog.Jobs[0].Commands[0]
	require.Empty(t, command.Unresolved)
	require.Equal(t, []string{"pytest", "--config-file", "other.ini", "--maxfail=1", "tests/case.py::test_case"}, command.Argv)
	require.Equal(t, []string{"worker-launcher", "--collect"}, command.DiscoveryArgv)
	require.Empty(t, command.CandidateTestFiles)
	require.Equal(t, "feature", command.RunnerSuite)
	require.Equal(t, 2, command.RunnerInvocation)
	require.Equal(t, []string{"--maxfail=1"}, command.RunnerArguments)
}

func TestCatalogExecutionVariablesRetainsSanitizedGitIdentity(t *testing.T) {
	variables := catalogExecutionVariables(map[string]string{"DD_GIT_REPOSITORY_URL": "https://user:credential@example.com/org/repo.git", "DD_GIT_COMMIT_SHA": "selected-sha", "DD_GIT_BRANCH": "selected-branch", "DD_API_KEY": "credential", "UNRELATED_TOKEN": "credential"})
	require.Equal(t, "https://example.com/org/repo.git", variables["DD_GIT_REPOSITORY_URL"])
	require.Equal(t, "selected-sha", variables["DD_GIT_COMMIT_SHA"])
	require.Equal(t, "selected-branch", variables["DD_GIT_BRANCH"])
	require.NotContains(t, variables, "DD_API_KEY")
	require.NotContains(t, variables, "UNRELATED_TOKEN")
}

func TestRunnerCommandRejectsExecutableShellSyntax(t *testing.T) {
	for _, source := range []string{"pytest tests;touch body", "pytest tests\ntouch body", "pytest $(touch body)", "pytest tests && touch body", "pytest $TEST_ROOT"} {
		_, err := literalRunnerCommand(source)
		require.Error(t, err, source)
	}
	argv, err := literalRunnerCommand("pytest -k 'quoted;value' 'tests/literal$(value).py'")
	require.NoError(t, err)
	require.Equal(t, []string{"pytest", "-k", "quoted;value", "tests/literal$(value).py"}, argv)
}
