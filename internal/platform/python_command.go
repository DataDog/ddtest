package platform

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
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
