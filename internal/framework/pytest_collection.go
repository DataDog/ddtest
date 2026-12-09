package framework

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"

	"github.com/DataDog/ddtest/internal/discovery"
	"github.com/DataDog/ddtest/internal/ext"
	"github.com/DataDog/ddtest/internal/testoptimization"
)

// pytestCollectionReportPlugin reports what collecting a command saw; see the script.
//
//go:embed scripts/pytest_collection_report.py
var pytestCollectionReportPlugin string

const (
	collectionReportModule = "ddtest_collection_report"
	collectionReportEnvVar = "DDTEST_COLLECTION_REPORT"
)

// CollectCommand collects argv as DiscoverCommand does, with ddtest's collection report plugin loaded through
// PYTEST_PLUGINS and PYTHONPATH. When pytest fails and the plugin names the files that failed to collect, it returns
// the tests ddtrace's discovery wrote for the other files with pytest's error.
//
// The plugin may also be why pytest failed, when the command's Python can't import it, such as python -I, which
// ignores PYTHONPATH. When pytest fails and the plugin never loaded, the command is collected again without it, as
// DiscoverCommand does, and the report is nil.
func (p *PyTest) CollectCommand(ctx context.Context, argv []string, options RuntimeOptions) ([]testoptimization.Test, *CollectionReport, error) {
	if len(argv) == 0 || argv[0] == "" {
		return nil, nil, fmt.Errorf("test discovery requires a command")
	}
	env, err := p.platform.DiscoveryEnv(ctx, FullDiscovery, options)
	if err != nil {
		return nil, nil, err
	}
	directory, err := os.MkdirTemp("", "ddtest-pytest-collection-*")
	if err != nil {
		return nil, nil, fmt.Errorf("create collection report directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(directory) }()
	if err := os.WriteFile(filepath.Join(directory, collectionReportModule+".py"), []byte(pytestCollectionReportPlugin), 0o600); err != nil {
		return nil, nil, fmt.Errorf("write collection report plugin: %w", err)
	}
	reportPath := filepath.Join(directory, "report.json")
	pluginEnv := maps.Clone(env)
	if pluginEnv == nil {
		pluginEnv = map[string]string{}
	}
	pluginEnv[collectionReportEnvVar] = reportPath
	pluginEnv["PYTHONPATH"] = prependToEnvList(pluginEnv, "PYTHONPATH", string(os.PathListSeparator), directory)
	pluginEnv["PYTEST_PLUGINS"] = prependToEnvList(pluginEnv, "PYTEST_PLUGINS", ",", collectionReportModule)

	tests, collectErr := discovery.DiscoverCommandPartially(ctx, p.executor, argv[0], argv[1:], pluginEnv)
	report, finished, readErr := readCollectionReport(reportPath)
	switch {
	case readErr != nil:
		return nil, nil, errors.Join(collectErr, readErr)
	case report == nil && collectErr != nil && ctx.Err() == nil:
		slog.Warn("pytest failed without loading ddtest's collection report plugin; collecting again without it", "error", collectErr)
		tests, err := discovery.DiscoverCommand(ctx, p.executor, argv[0], argv[1:], env)
		return tests, nil, err
	case !finished:
		// The plugin never loaded, or the session ended before collection: it saw nothing.
		if collectErr != nil {
			return nil, nil, collectErr
		}
		return tests, nil, nil
	case collectErr != nil && len(report.Errors) == 0:
		// pytest failed, but not on a file: no test list stands.
		return nil, report, collectErr
	}
	return tests, report, collectErr
}

// readCollectionReport reads the plugin's report: nil when the plugin never loaded, and whether the session that
// wrote it finished. Its files and static skips stay nil when the report has none, as null or left out, and empty
// when it lists none.
func readCollectionReport(path string) (*CollectionReport, bool, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read collection report: %w", err)
	}
	var written struct {
		Finished       bool                    `json:"finished"`
		Errors         []CollectionError       `json:"errors"`
		CollectedFiles []string                `json:"collected_files"`
		StaticSkips    []testoptimization.Test `json:"static_skips"`
	}
	if err := json.Unmarshal(data, &written); err != nil {
		return nil, false, fmt.Errorf("parse collection report: %w", err)
	}
	if written.Errors == nil {
		written.Errors = []CollectionError{}
	}
	return &CollectionReport{Errors: written.Errors, Files: written.CollectedFiles, StaticSkips: written.StaticSkips}, written.Finished, nil
}

// prependToEnvList puts value first in the list variable key of env, or of the process environment when env does
// not set it; a variable env unsets starts empty.
func prependToEnvList(env map[string]string, key, separator, value string) string {
	current, ok := env[key]
	if !ok {
		current = os.Getenv(key)
	}
	if current == "" || current == ext.UnsetEnvironment {
		return value
	}
	return value + separator + current
}
