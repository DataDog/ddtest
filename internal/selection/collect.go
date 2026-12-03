package selection

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/DataDog/ddtest/internal/constants"
	"github.com/DataDog/ddtest/internal/environment"
	"github.com/DataDog/ddtest/internal/framework"
	"github.com/DataDog/ddtest/internal/git"
	"github.com/DataDog/ddtest/internal/onboard"
	"github.com/DataDog/ddtest/internal/platform"
	"github.com/DataDog/ddtest/internal/runmetadata"
	"github.com/DataDog/ddtest/internal/settings"
	"github.com/DataDog/ddtest/internal/testoptimization"
)

func (s *Selector) collectProjectCommand(ctx context.Context, mode settings.TestSkippingLevel) (onboard.PythonCICommandCatalog, error) {
	python, ok := s.platform.(*platform.Python)
	if !ok {
		return onboard.PythonCICommandCatalog{}, fmt.Errorf("select does not support platform %q", s.platform.Name())
	}
	fw := s.framework
	collector, ok := fw.(framework.CommandDiscoverer)
	if !ok {
		return onboard.PythonCICommandCatalog{}, fmt.Errorf("framework %s does not support command discovery", fw.Name())
	}
	checkout, err := repositoryCheckout()
	if err != nil {
		return onboard.PythonCICommandCatalog{}, err
	}
	executable, args := fw.Command()
	argv := append([]string{executable}, args...)
	service := runmetadata.ResolveServiceName(checkout.RepositoryURL)
	command := onboard.PythonCICommand{PythonCatalogCommand: onboard.PythonCatalogCommand{ID: fw.Name(), Argv: argv, Cwd: "."}, Service: service, Env: python.CommandEnvironmentName(), TestLevel: python.CommandTestSkippingLevel(mode).String(), CandidateTestFiles: []string{}}
	variables := python.CommandVariables(service)
	if !framework.IsPytestCommand(argv) {
		command.Unresolved = "command planning requires a pytest invocation"
	} else if reason := suitePlanningPolicy(variables); reason != "" {
		command.Unresolved = reason
	} else {
		collected, collectErr := collector.DiscoverCommand(ctx, argv, framework.RuntimeOptions{})
		if collectErr != nil {
			if settings.GetStrictDiscovery() {
				return onboard.PythonCICommandCatalog{}, fmt.Errorf("full discovery failed: %w", collectErr)
			}
			command.Unresolved = "full discovery failed: " + collectErr.Error()
		} else {
			tags, configErr := python.CommandConfigurations(ctx, argv)
			if configErr != nil {
				command.Unresolved = "runtime configuration unavailable: " + configErr.Error()
			}
			command.Configurations = tags
			command.PythonVersion = pythonMajorMinor(tags["runtime.version"])
			setCollectedTests(&command, collected)
			command.UnskippableFiles = unskippableFiles(fw, command.CandidateTestFiles)
			if settings.GetStrictDiscovery() && command.Unresolved != "" {
				return onboard.PythonCICommandCatalog{}, fmt.Errorf("%s", command.Unresolved)
			}
		}

	}
	return onboard.PythonCICommandCatalog{SchemaVersion: onboard.CommandCatalogSchemaVersion, Source: "project", TestLevel: "suite", RepositoryURL: checkout.RepositoryURL, SHA: checkout.CommitSha, Jobs: []onboard.PythonCIJob{{CICommandJob: onboard.CICommandJob{Name: fw.Name(), Variables: variables}, Commands: []onboard.PythonCICommand{command}}}}, ctx.Err()
}

func pythonMajorMinor(version string) string {
	parts := strings.Split(version, ".")
	if len(parts) >= 2 {
		return strings.Join(parts[:2], ".")
	}
	return version
}

// unskippableFiles runs the source checks for unskippable markers where the sources are, at collection.
func unskippableFiles(fw framework.Framework, files []string) []string {
	marked := []string{}
	for _, file := range files {
		if fw.HasUnskippableMarker(file) {
			marked = append(marked, file)
		}
	}
	return marked
}

func setCollectedTests(command *onboard.PythonCICommand, tests []testoptimization.Test) {
	command.DiscoveredTests = tests
	files := map[string]bool{}
	for _, test := range tests {
		if test.SuiteSourceFile != "" {
			files[test.SuiteSourceFile] = true
		}
	}
	command.CandidateTestFiles = append([]string{}, slices.Sorted(maps.Keys(files))...)
	if len(tests) == 0 {
		command.Unresolved = "full discovery returned no tests"
	}
}

// repositoryCheckout reads the checkout identity requests use, and requires the repository root.
func repositoryCheckout() (git.LocalGitData, error) {
	metadata, err := git.GetLocalGitData()
	if err != nil {
		return git.LocalGitData{}, fmt.Errorf("read checkout metadata: %w", err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return git.LocalGitData{}, err
	}
	sourceRoot, err := filepath.EvalSymlinks(metadata.SourceRoot)
	if err != nil {
		return git.LocalGitData{}, err
	}
	cwd, err = filepath.EvalSymlinks(cwd)
	if err != nil {
		return git.LocalGitData{}, err
	}
	if cwd != sourceRoot {
		return git.LocalGitData{}, fmt.Errorf("run select from the repository root")
	}

	selected := environment.GetGitCheckoutTags()
	metadata.RepositoryURL = selected[constants.GitRepositoryURL]
	metadata.CommitSha = selected[constants.GitCommitSHA]
	return metadata, nil
}
