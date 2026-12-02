package platform

import (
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
