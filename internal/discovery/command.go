package discovery

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"

	"github.com/DataDog/ddtest/internal/constants"
	"github.com/DataDog/ddtest/internal/ext"
	"github.com/DataDog/ddtest/internal/testoptimization"
)

// DiscoverCommand collects an unchanged command into an isolated discovery report.
func DiscoverCommand(ctx context.Context, executor ext.CommandExecutor, executable string, args []string, env map[string]string) ([]testoptimization.Test, error) {
	tests, err := DiscoverCommandPartially(ctx, executor, executable, args, env)
	if err != nil {
		return nil, err
	}
	return tests, nil
}

// DiscoverCommandPartially is DiscoverCommand, except that a command that fails after it wrote its report, as
// pytest does when a file fails to collect, returns the tests the report holds with the command's error. Only a
// caller that knows which files failed should keep them: the tests alone look like all of the command's.
func DiscoverCommandPartially(ctx context.Context, executor ext.CommandExecutor, executable string, args []string, env map[string]string) ([]testoptimization.Test, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if executable == "" {
		return nil, fmt.Errorf("test discovery requires an executable")
	}
	if err := os.MkdirAll(constants.PlanDirectory, 0755); err != nil {
		return nil, err
	}
	directory, err := os.MkdirTemp(constants.PlanDirectory, "command-discovery-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(directory) }()
	report := filepath.Join(directory, "tests.json")
	discoveryEnv := maps.Clone(env)
	if discoveryEnv == nil {
		discoveryEnv = make(map[string]string)
	}
	maps.Copy(discoveryEnv, BaseEnv())
	discoveryEnv["DD_TEST_OPTIMIZATION_DISCOVERY_FILE"] = filepath.ToSlash(report)
	if err := executeCommand(ctx, executor, executable, args, discoveryEnv); err != nil {
		if ctx.Err() == nil {
			if tests, parseErr := parseTestsFile(report); parseErr == nil {
				return tests, err
			}
		}
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return parseTestsFile(report)
}
