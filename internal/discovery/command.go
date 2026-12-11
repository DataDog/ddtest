package discovery

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"

	"github.com/DataDog/ddtest/internal/constants"
	"github.com/DataDog/ddtest/internal/ext"
)

// DiscoverCommand collects an unchanged command into an isolated discovery report.
func DiscoverCommand(ctx context.Context, executor ext.CommandExecutor, executable string, args []string, env map[string]string) (CommandReport, error) {
	if err := ctx.Err(); err != nil {
		return CommandReport{}, err
	}
	if executable == "" {
		return CommandReport{}, fmt.Errorf("test discovery requires an executable")
	}
	if err := os.MkdirAll(constants.PlanDirectory, 0755); err != nil {
		return CommandReport{}, err
	}
	directory, err := os.MkdirTemp(constants.PlanDirectory, "command-discovery-")
	if err != nil {
		return CommandReport{}, err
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
		return CommandReport{}, err
	}
	if err := ctx.Err(); err != nil {
		return CommandReport{}, err
	}
	return parseTestsReport(report)
}
