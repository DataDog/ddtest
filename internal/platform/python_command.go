package platform

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/DataDog/ddtest/internal/runmetadata"
	"github.com/DataDog/ddtest/internal/settings"
)

// InheritedTestSkippingLevel reads the tracer mode for an existing command.
// Commands run by ddtest use TestSkippingLevel and set the worker mode themselves.
func (p *Python) InheritedTestSkippingLevel() settings.TestSkippingLevel {
	value, exists := os.LookupEnv("_DD_CIVISIBILITY_ITR_SUITE_MODE")
	if !exists {
		return p.TestSkippingLevel()
	}
	if strings.EqualFold(value, "true") || value == "1" {
		return settings.TestSkippingLevelSuite
	}
	return settings.TestSkippingLevelTest
}

// CommandEnvironmentName applies the Python tracer's environment override.
func (p *Python) CommandEnvironmentName() string {
	if value, exists := os.LookupEnv("_CI_DD_ENV"); exists {
		return value
	}
	return runmetadata.EnvironmentName(os.Getenv("DD_ENV"))
}

// CommandTestSkippingLevel resolves an explicit mode or the tracer environment.
func (p *Python) CommandTestSkippingLevel(override settings.TestSkippingLevel) settings.TestSkippingLevel {
	if override != "" {
		return settings.NormalizeTestSkippingLevel(override)
	}
	if _, exists := os.LookupEnv("_DD_CIVISIBILITY_ITR_SUITE_MODE"); exists {
		return p.InheritedTestSkippingLevel()
	}
	return settings.TestSkippingLevelSuite
}

// RunsFramework reports whether argv runs the named framework: directly, as `python -m`, or through `uv run`
// or `poetry run`.
func (p *Python) RunsFramework(name string, argv []string) bool {
	_, ok := PythonRunnerArguments(argv, name)
	return ok
}

// majorMinorVersion keeps the major and minor parts of a version.
func majorMinorVersion(version string) string {
	parts := strings.SplitN(version, ".", 3)
	if len(parts) >= 2 {
		return parts[0] + "." + parts[1]
	}
	return version
}

// CommandConfigurations uses the selected interpreter or explicit worker tags.
func (p *Python) CommandConfigurations(ctx context.Context, argv []string) (map[string]string, error) {
	var tags map[string]string
	if settings.GetRuntimeTags() != "" {
		var err error
		tags, err = settings.GetRuntimeTagsMap()
		if err != nil {
			return nil, err
		}
	} else {
		if len(argv) == 0 {
			return nil, fmt.Errorf("supply complete --runtime-tags or a command that names its Python")
		}
		interpreter, prefix, ok := commandPythonInterpreter(argv[0], argv[1:])
		if !ok {
			return nil, fmt.Errorf("supply complete --runtime-tags, or run pytest through Python, uv run, poetry run or an environment's pytest")
		}
		var err error
		tags, err = p.CreateTagsMapForInterpreter(ctx, interpreter, prefix)
		if err != nil {
			return nil, err
		}
	}

	configurations := map[string]string{}
	for _, key := range []string{"runtime.name", "runtime.version", "os.platform", "os.architecture", "os.version"} {
		if tags[key] == "" {
			return nil, fmt.Errorf("planning requires a complete runtime configuration: missing %s", key)
		}
		if tags[key] != "" {
			configurations[key] = tags[key]
		}
	}
	if settings.GetRuntimeTags() != "" && len(argv) > 0 {
		// The override names the workers' runtime, but collection runs the command's own Python. When their
		// versions differ, the collected tests may not be the ones the workers run.
		if interpreter, prefix, ok := commandPythonInterpreter(argv[0], argv[1:]); ok {
			collecting, err := p.CreateTagsMapForInterpreter(ctx, interpreter, prefix)
			if err != nil {
				return nil, err
			}
			if majorMinorVersion(collecting["runtime.version"]) != majorMinorVersion(tags["runtime.version"]) {
				return nil, fmt.Errorf("--runtime-tags declare Python %s, but the command collects with Python %s", tags["runtime.version"], collecting["runtime.version"])
			}
		}
	}
	customTags := os.Getenv("DD_TAGS")
	if inherited, exists := os.LookupEnv("_CI_DD_TAGS"); exists {
		customTags = inherited
	}
	for key, value := range runmetadata.CustomConfigurations(customTags) {
		configurations["test.configuration."+key] = value
	}
	for key, value := range tags {
		if strings.HasPrefix(key, "test.configuration.") || key == "runtime.architecture" || key == "test.bundle" {
			configurations[key] = value
		}
	}
	return configurations, nil
}

// CommandVariables retains identity and execution controls for later planning.
func (p *Python) CommandVariables(service string) map[string]string {
	variables := map[string]string{"DD_SERVICE": service, "DD_ENV": p.CommandEnvironmentName()}
	for _, key := range []string{"DD_TAGS", "_CI_DD_TAGS", "DD_CIVISIBILITY_ITR_ENABLED", "_DD_CIVISIBILITY_ITR_PREVENT_TEST_SKIPPING"} {
		if value, exists := os.LookupEnv(key); exists {
			variables[key] = value
		}
	}
	return variables
}
