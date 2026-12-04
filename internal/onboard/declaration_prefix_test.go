// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026 Datadog, Inc.

package onboard

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGitLabDeclarationPrefixRequiresReview(t *testing.T) {
	useCIProvider(t, "gitlab")
	for _, declaration := range []string{
		"SUITE=unit export SUITE",
		"SUITE=unit export COPY=$SUITE",
		"SUITE=unit readonly SUITE",
		"if test -f flag; then SUITE=unit export SUITE; fi",
		"if [ \"$SUITE\" = integration ]; then SUITE=unit export SUITE; fi",
	} {
		t.Run(declaration, func(t *testing.T) {
			root := newJestRepository(t, jestWorkflow)
			writeFile(t, root, ".gitlab-ci.yml", "test:\n  image: node:22\n  variables:\n    SUITE: integration\n  script:\n    - "+declaration+"\n    - npx jest $SUITE\n")
			scope, err := DiscoverValidationScope(root, "jest")
			require.NoError(t, err)
			require.Empty(t, scope.Commands)
			require.Contains(t, strings.Join(scope.Unresolved, "\n"), "assignment before")
		})
	}
}

func TestBuildkiteDeclarationPrefixRequiresReview(t *testing.T) {
	root := buildkiteRepository(t, `steps:
  - label: test
    env:
      SUITE: integration
    commands:
      - SUITE=unit export SUITE
      - npx jest $$SUITE
`)
	scope, err := DiscoverValidationScope(root, "jest")
	require.NoError(t, err)
	require.Empty(t, scope.Commands)
	require.Contains(t, strings.Join(scope.Unresolved, "\n"), "assignment before export")
}

func TestDeclarationPrefixReadersRequireReview(t *testing.T) {
	_, problem := circleExpandVariables("SUITE=unit export SUITE; npm test -- $SUITE", map[string]string{"SUITE": "integration"})
	require.Contains(t, problem, "declaration prefix")

	_, _, readable := javaAgentCommands("JAR=dd-java-agent.jar export JAR; cp cache.jar $JAR", nil, "dd-java-agent.jar")
	require.False(t, readable)

	_, _, err := resolveVariantStep(ciWorkflow{}, runtimeJob{}, runtimeStep{
		Run: "SUITE=unit export SUITE; npx jest $SUITE",
		Env: map[string]string{"SUITE": "integration"},
	}, nil, "jest")
	require.Error(t, err)

	file, parsed := parseCIShell("SUITE=unit export SUITE; echo ready")
	require.True(t, parsed)
	require.False(t, knownCISetup(file))
	require.False(t, gitLabStateOnly(file.Stmts[0]))
	require.False(t, circleStateOnly(file.Stmts[0]))
}

func TestGitLabPlainExportSelectsSuite(t *testing.T) {
	useCIProvider(t, "gitlab")
	root := newJestRepository(t, jestWorkflow)
	writeFile(t, root, ".gitlab-ci.yml", "test:\n  image: node:22\n  variables:\n    SUITE: integration\n  script:\n    - export SUITE=unit\n    - npx jest $SUITE\n")
	scope, err := DiscoverValidationScope(root, "jest")
	require.NoError(t, err)
	require.Empty(t, scope.Unresolved)
	require.Len(t, scope.Commands, 1)
	require.Equal(t, "jest unit", scope.Commands[0].Command)
}
