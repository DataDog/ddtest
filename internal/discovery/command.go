package discovery

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"

	"github.com/DataDog/ddtest/internal/constants"
	"github.com/DataDog/ddtest/internal/ext"
)

// DiscoverCommand collects an unchanged command into an isolated discovery report. A command that exits with an
// error because files failed to collect, as ddtrace's pytest discovery does, still returns the tests of the files
// that collected, without an error, when the SDK's collection summary names those files: the caller reads them from
// the report's Collection. Any other failure returns no tests.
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
	runErr := executeCommand(ctx, executor, executable, args, discoveryEnv)
	if err := ctx.Err(); err != nil {
		return CommandReport{}, err
	}
	summary, summaryErr := parseCollectionSummary(collectionSummaryPath(report))
	if runErr != nil {
		// Only files that failed to collect explain the failure; the tests file then holds the other files' tests.
		if summaryErr != nil || summary == nil || len(summary.Errors) == 0 {
			return CommandReport{}, runErr
		}
		parsed, err := parseTestsReport(report)
		if err != nil {
			return CommandReport{}, runErr
		}
		slog.Warn("Test discovery failed to collect some files; keeping the tests of the others", "files", len(summary.Errors))
		parsed.Collection = summary
		return parsed, nil
	}
	parsed, err := parseTestsReport(report)
	if err != nil {
		return CommandReport{}, err
	}
	if summaryErr != nil {
		// The summary adds to the tests, so a discovery that succeeded keeps them, as with an SDK that writes none.
		slog.Warn("Ignoring the test discovery collection summary", "error", summaryErr)
	}
	parsed.Collection = summary
	return parsed, nil
}
