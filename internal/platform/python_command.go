package platform

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/DataDog/ddtest/internal/runmetadata"
	"github.com/DataDog/ddtest/internal/settings"
	"github.com/DataDog/ddtest/internal/testoptimization/api"
	"os/exec"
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

// CreateTagsMapForCommand probes an explicit interpreter or the command interpreter.
func (p *Python) CreateTagsMapForCommand(ctx context.Context, interpreter string, argv []string) (map[string]string, error) {
	if interpreter == "" {
		if len(argv) == 0 || filepath.Base(argv[0]) == "pytest" {
			return nil, fmt.Errorf("supply --python or complete --runtime-tags for a pytest entry point")
		}
		interpreter = argv[0]
	}
	return p.CreateTagsMapForInterpreter(ctx, interpreter)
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

// CommandConfigurations discovers runtime tags unless complete worker tags are supplied.
func (p *Python) CommandConfigurations(ctx context.Context, interpreter string, argv []string) (map[string]string, string, error) {
	tags, err := settings.GetRuntimeTagsMap()
	if err != nil {
		return nil, "", err
	}
	var gap string
	if settings.GetRuntimeTags() == "" {
		if interpreter == "" {
			if len(argv) > 0 && filepath.Base(argv[0]) != "pytest" {
				interpreter = argv[0]
			} else {
				for _, candidate := range []string{filepath.Join(".venv", "bin", "python"), filepath.Join(".venv", "Scripts", "python.exe"), "python", "python3"} {
					if _, lookupErr := exec.LookPath(candidate); lookupErr == nil {
						interpreter = candidate
						break
					}
				}
			}
		}
		if interpreter == "" {
			gap = "Python interpreter unavailable"
		} else {
			tags, err = p.CreateTagsMapForInterpreter(ctx, interpreter)
			if err != nil {
				if ctx.Err() != nil {
					return nil, "", ctx.Err()
				}
				gap = "Python runtime discovery unavailable: " + err.Error()
			}
		}
	}
	configurations := map[string]string{}
	for _, key := range []string{"runtime.name", "runtime.version", "os.platform", "os.architecture", "os.version"} {
		if tags[key] == "" && gap == "" {
			return nil, "", fmt.Errorf("planning requires a complete runtime configuration: missing %s", key)
		}
		if tags[key] != "" {
			configurations[key] = tags[key]
		}
	}
	customTags := os.Getenv("DD_TAGS")
	if inherited, exists := os.LookupEnv("_CI_DD_TAGS"); exists {
		customTags = inherited
	}
	for key, value := range api.CustomConfigurationsFromTags(customTags) {
		configurations["test.configuration."+key] = value
	}
	for key, value := range tags {
		if strings.HasPrefix(key, "test.configuration.") || key == "runtime.architecture" || key == "test.bundle" {
			configurations[key] = value
		}
	}
	return configurations, gap, nil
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
