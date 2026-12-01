// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package onboard

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/DataDog/ddtest/internal/git"
	"github.com/DataDog/ddtest/internal/runmetadata"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/kballard/go-shellquote"
	"mvdan.cc/sh/v3/syntax"
)

type ciEnvironment struct {
	DiscoveryArgv  []string          `json:"discovery_argv,omitempty"`
	Configurations map[string]string `json:"configurations,omitempty"`
	Hash           string            `json:"hash"`
	PythonVersion  string            `json:"python_version"`
	Packages       string            `json:"packages"`
	Command        string            `json:"command"`
	Invocations    []ciInvocation    `json:"invocations,omitempty"`
}

type ciInvocation struct {
	DiscoveryArgv    []string                     `json:"discovery_argv,omitempty"`
	RunnerSuite      string                       `json:"runner_suite,omitempty"`
	RunnerInvocation int                          `json:"runner_invocation,omitempty"`
	Command          string                       `json:"command"`
	Variables        map[string]string            `json:"variables,omitempty"`
	VariablesByJob   map[string]map[string]string `json:"variables_by_job,omitempty"`
}

// DiscoverPythonGitLabCatalog discovers jobs and asks the repository runner for its invocations.
func DiscoverPythonGitLabCatalog(ctx context.Context, root, file string) (PythonCICommandCatalog, error) {
	jobs, _, err := ReadGitLabCommandJobs(root, file)
	if err != nil {
		return PythonCICommandCatalog{}, err
	}
	data, err := discoverPythonRunner(ctx, root, jobs)
	if ctx.Err() != nil {
		return PythonCICommandCatalog{}, ctx.Err()
	}
	var gap string
	if err != nil {
		gap = err.Error()
		data = []byte(`{"suites":[]}`)
	}
	result, err := discoverPythonGitLabCatalog(ctx, root, file, data)
	if err != nil && strings.HasPrefix(err.Error(), "read command environments:") {
		gap = err.Error()
		result, err = discoverPythonGitLabCatalog(ctx, root, file, []byte(`{"suites":[]}`))
	}
	if gap != "" {
		result.Unresolved = append(result.Unresolved, gap)
		for i := range result.Jobs {
			for j := range result.Jobs[i].Commands {
				result.Jobs[i].Commands[j].Unresolved = gap
			}
		}
	}
	return result, err
}

func discoverPythonGitLabCatalog(ctx context.Context, root, file string, data []byte) (PythonCICommandCatalog, error) {
	result := PythonCICommandCatalog{SchemaVersion: CommandCatalogSchemaVersion, CIProvider: "gitlab", Source: file, TestLevel: "suite", Jobs: []PythonCIJob{}}
	jobs, gaps, err := ReadGitLabCommandJobs(root, file)
	if err != nil {
		return result, err
	}
	result.Unresolved = gaps
	var metadata struct {
		Suites []struct {
			Name  string          `json:"name"`
			Venvs []ciEnvironment `json:"venvs"`
		} `json:"suites"`
	}
	if err := json.Unmarshal(data, &metadata); err != nil {
		return result, fmt.Errorf("read command environments: %w", err)
	}
	environments := map[string]map[string]ciEnvironment{}
	for _, suite := range metadata.Suites {
		if _, exists := environments[suite.Name]; exists {
			return result, fmt.Errorf("duplicate environment suite %q", suite.Name)
		}
		environments[suite.Name] = map[string]ciEnvironment{}
		for _, env := range suite.Venvs {
			if env.Hash == "" {
				return result, fmt.Errorf("empty environment hash in %s", suite.Name)
			}
			if _, exists := environments[suite.Name][env.Hash]; exists {
				return result, fmt.Errorf("duplicate environment %s/%s", suite.Name, env.Hash)
			}
			environments[suite.Name][env.Hash] = env
		}
	}
	for _, job := range jobs {
		if value, ok := job.Variables["DD_GIT_REPOSITORY_URL"]; ok {
			job.Variables["DD_GIT_REPOSITORY_URL"] = git.FilterSensitiveInfo(value)
		}
		described := PythonCIJob{CICommandJob: job, Commands: []PythonCICommand{}}
		suite := job.Variables["TEST_SUITE"]
		var hashKeys []string
		for key := range job.Variables {
			if strings.HasPrefix(key, "TEST_ENVIRONMENTS_") {
				hashKeys = append(hashKeys, key)
			}
		}
		slices.Sort(hashKeys)
		if suite == "" || len(hashKeys) == 0 {
			described.Unresolved = append(described.Unresolved, "no environment-to-test-command mapping; declared scripts are retained")
			result.Jobs = append(result.Jobs, described)
			continue
		}
		forwarded, forwardErr := GitLabRunnerArguments(job.Script)
		seen := map[string]bool{}
		for _, key := range hashKeys {
			for _, hash := range strings.Fields(job.Variables[key]) {
				env, ok := environments[suite][hash]
				invocations := env.Invocations
				if len(invocations) == 0 {
					invocations = []ciInvocation{{Command: env.Command, DiscoveryArgv: env.DiscoveryArgv}}
				}
				for index, invocation := range invocations {
					id := job.Name + "/" + hash
					if len(invocations) > 1 {
						id += fmt.Sprintf("/command-%d", index+1)
					}
					variables := maps.Clone(job.Variables)
					maps.Copy(variables, invocation.Variables)
					if effective, exists := invocation.VariablesByJob[job.Name]; exists {
						variables = effective
					}
					service, serviceDeclared := variables["DD_SERVICE"]
					if !serviceDeclared {
						service = os.Getenv("DD_SERVICE")
					}
					environment, declared := variables["DD_ENV"]
					if !declared {
						environment = os.Getenv("DD_ENV")
					}
					environment = runmetadata.EnvironmentName(environment)
					if override, exists := variables["_CI_DD_ENV"]; exists {
						environment = override
					}
					entry := PythonCICommand{PythonCatalogCommand: PythonCatalogCommand{ID: id, Cwd: "."}, EnvironmentHash: hash,
						Service: service, Env: environment, TestLevel: "suite", Variables: catalogExecutionVariables(variables), CandidateTestFiles: []string{}}
					switch {
					case seen[hash]:
						entry.Unresolved = "duplicate environment reference " + hash
					case !ok:
						entry.Unresolved = "no command metadata for " + suite + "/" + hash
					case env.PythonVersion == "" || invocation.Command == "":
						entry.Unresolved = "incomplete command environment " + suite + "/" + hash
					case forwardErr != nil:
						entry.Unresolved = forwardErr.Error()
					default:
						entry.PythonVersion, entry.Packages = env.PythonVersion, env.Packages
						entry.Configurations = maps.Clone(env.Configurations)
						if entry.Configurations == nil {
							for _, key := range []string{"DD_TEST_OPTIMIZATION_RUNNER_RUNTIME_TAGS", "DD_TEST_OPTIMIZATION_RUNTIME_TAGS"} {
								if value := variables[key]; value != "" {
									if err := json.Unmarshal([]byte(value), &entry.Configurations); err != nil {
										entry.Unresolved = "invalid declared worker runtime tags"
									}
									break
								}
							}
						}
						argv, err := literalRunnerCommand(strings.ReplaceAll(invocation.Command, "{cmdargs}", shellquote.Join(forwarded...)))
						entry.Argv = argv
						entry.DiscoveryArgv = slices.Clone(invocation.DiscoveryArgv)
						entry.RunnerSuite, entry.RunnerInvocation = invocation.RunnerSuite, invocation.RunnerInvocation
						entry.RunnerArguments = slices.Clone(forwarded)
						if err != nil {
							entry.Unresolved = err.Error()
						}
						if value, exists := variables["_DD_CIVISIBILITY_ITR_SUITE_MODE"]; exists && !strings.EqualFold(value, "true") && value != "1" {
							entry.TestLevel = "test"
						}
					}
					described.Commands = append(described.Commands, entry)
				}
				seen[hash] = true
			}
		}
		result.Jobs = append(result.Jobs, described)
	}
	return result, nil
}

// catalogExecutionVariables retains selection inputs without exporting unrelated runner secrets.
func catalogExecutionVariables(variables map[string]string) map[string]string {
	result := map[string]string{}
	for _, key := range []string{"DD_SERVICE", "DD_ENV", "_CI_DD_ENV", "DD_TAGS", "_CI_DD_TAGS", "PYTEST_ADDOPTS",
		"DD_CIVISIBILITY_ITR_ENABLED", "_DD_CIVISIBILITY_ITR_PREVENT_TEST_SKIPPING", "_DD_CIVISIBILITY_ITR_SUITE_MODE",
		"DD_TEST_MANAGEMENT_ENABLED", "DD_TEST_OPTIMIZATION_RUNNER_RUNTIME_TAGS", "DD_TEST_OPTIMIZATION_RUNTIME_TAGS",
		"DD_GIT_BRANCH", "DD_GIT_TAG", "DD_GIT_REPOSITORY_URL", "DD_GIT_COMMIT_SHA", "DD_GIT_COMMIT_MESSAGE",
		"DD_GIT_COMMIT_AUTHOR_NAME", "DD_GIT_COMMIT_AUTHOR_EMAIL", "DD_GIT_COMMIT_AUTHOR_DATE",
		"DD_GIT_COMMIT_COMMITTER_NAME", "DD_GIT_COMMIT_COMMITTER_EMAIL", "DD_GIT_COMMIT_COMMITTER_DATE",
		"DD_GIT_PULL_REQUEST_BASE_BRANCH", "DD_GIT_PULL_REQUEST_BASE_BRANCH_SHA", "DD_GIT_COMMIT_HEAD_SHA"} {
		if value, exists := variables[key]; exists {
			if key == "DD_GIT_REPOSITORY_URL" {
				value = git.FilterSensitiveInfo(value)
			}
			result[key] = value
		}
	}
	return result
}

func literalRunnerCommand(command string) ([]string, error) {
	parsed, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(command), "")
	if err != nil {
		return nil, fmt.Errorf("parse runner command: %w", err)
	}
	if len(parsed.Stmts) != 1 {
		return nil, fmt.Errorf("runner discovery requires one literal command")
	}
	statement := parsed.Stmts[0]
	call, ok := statement.Cmd.(*syntax.CallExpr)
	if !ok || statement.Background || statement.Negated || statement.Coprocess || statement.Disown || len(statement.Redirs) > 0 || len(call.Assigns) > 0 {
		return nil, fmt.Errorf("runner discovery requires one literal command")
	}
	arguments := make([]string, 0, len(call.Args))
	for _, word := range call.Args {
		value, err := literalShellWord(word)
		if err != nil {
			return nil, fmt.Errorf("runner command requires shell expansion: %w", err)
		}
		arguments = append(arguments, value)
	}
	return arguments, nil
}
