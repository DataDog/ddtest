package framework

import (
	"context"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/DataDog/ddtest/internal/testoptimization"
)

// DiscoverCommand lets pytest interpret the original arguments and configuration.
func (p *PyTest) DiscoverCommand(ctx context.Context, argv []string, options RuntimeOptions) ([]testoptimization.Test, error) {
	return discoverCommand(ctx, p.platform, p.executor, argv, options)
}

var pytestPythonExecutable = regexp.MustCompile(`^python([0-9]+(\.[0-9]+)*t?)?$`)

// IsPytestCommand recognizes framework entry points without interpreting their options.
func IsPytestCommand(argv []string) bool {
	if len(argv) == 0 {
		return false
	}
	name := strings.ToLower(filepath.Base(strings.ReplaceAll(argv[0], `\`, "/")))
	name = strings.TrimSuffix(name, ".exe")
	if name == "pytest" {
		return true
	}
	if !pytestPythonExecutable.MatchString(name) || len(argv) < 2 {
		return false
	}
	return argv[1] == "-mpytest" || len(argv) >= 3 && argv[1] == "-m" && argv[2] == "pytest"
}
