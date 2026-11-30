package onboard

import (
	"context"
	"fmt"
	"github.com/DataDog/ddtest/internal/framework"
	"github.com/DataDog/ddtest/internal/platform"
	"github.com/DataDog/ddtest/internal/runmetadata"
	"github.com/DataDog/ddtest/internal/settings"
	"os"
	"strings"
)

type PythonCommandOptions struct {
	ID          string
	Args        []string
	Roots       []string
	Interpreter string
	TestLevel   settings.TestSkippingLevel
}

// DiscoverPythonCommand inspects a project without importing its test modules.
func DiscoverPythonCommand(ctx context.Context, options PythonCommandOptions, repository string) (PythonCIJob, error) {
	if hint := settings.GetPlatform(); hint != "" && hint != "python" {
		return PythonCIJob{}, fmt.Errorf("describe currently supports Python only")
	}
	if hint := settings.GetFramework(); hint != "" && hint != "pytest" {
		return PythonCIJob{}, fmt.Errorf("describe currently supports pytest only")
	}
	python := platform.NewPython()
	if len(options.Args) == 0 {
		found, err := python.Detect(".")
		if err != nil {
			return PythonCIJob{}, err
		}
		if !found && settings.GetPlatform() != "python" {
			return PythonCIJob{}, fmt.Errorf("could not discover a Python project; supply --platform python or a command override")
		}
		options.Args = []string{"pytest"}
	}
	pytest := framework.NewPytest(python)
	argv, err := pytest.CommandArguments(options.Args)
	if err != nil {
		return PythonCIJob{}, err
	}
	roots := options.Roots
	if len(roots) == 0 {
		roots, err = pytest.CommandRoots(argv)
		if err != nil {
			return PythonCIJob{}, err
		}
	}
	files, roots, err := pytest.CandidateFiles(ctx, roots)
	if err != nil {
		return PythonCIJob{}, err
	}
	tags, gap, err := python.CommandConfigurations(ctx, options.Interpreter, argv)
	if err != nil {
		return PythonCIJob{}, err
	}
	id := options.ID
	if id == "" {
		id = "pytest"
	}
	if strings.TrimSpace(id) == "" {
		return PythonCIJob{}, fmt.Errorf("command ID must not be empty")
	}
	version := tags["runtime.version"]
	if parts := strings.Split(version, "."); len(parts) >= 2 {
		version = strings.Join(parts[:2], ".")
	}
	service, env := runmetadata.ResolveServiceName(repository), python.CommandEnvironmentName()
	entry := PythonCICommand{PythonCatalogCommand: PythonCatalogCommand{ID: id, Argv: argv, Cwd: ".", TestRoots: roots, TestsLocation: settings.GetTestsLocation()},
		Service: service, Env: env, TestLevel: python.CommandTestSkippingLevel(options.TestLevel).String(),
		Configurations: tags, PythonVersion: version, CandidateTestFiles: files, Unresolved: gap}
	return PythonCIJob{CICommandJob: CICommandJob{Name: id, Variables: map[string]string{"DD_SERVICE": service, "DD_ENV": env, "DD_TAGS": os.Getenv("DD_TAGS")}}, Commands: []PythonCICommand{entry}}, nil
}
