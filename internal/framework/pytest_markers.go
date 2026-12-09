package framework

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/DataDog/ddtest/internal/constants"
	"github.com/DataDog/ddtest/internal/discovery"
	"github.com/DataDog/ddtest/internal/ext"
	"github.com/DataDog/ddtest/internal/testoptimization"
	"github.com/DataDog/ddtest/internal/utils"
)

//go:embed scripts/ddtest_unskippable_markers.py
var pytestMarkersScript string

const (
	pytestMarkersModule    = "ddtest_unskippable_markers"
	pytestMarkersReportEnv = "DDTEST_PYTEST_MARKERS_REPORT"
)

// MarkedCommandDiscoverer is a CommandDiscoverer that also reads unskippable markers from the tests it collects,
// after every collection hook ran, instead of searching source text for them. unskippable lists the source files,
// relative to the working directory, of collected tests that carry the marker. It is nil when the command could
// not report its markers; HasUnskippableMarker then decides.
type MarkedCommandDiscoverer interface {
	DiscoverMarkedCommand(ctx context.Context, argv []string, options RuntimeOptions) (tests []testoptimization.Test, unskippable []string, err error)
}

// DiscoverMarkedCommand collects like DiscoverCommand with ddtest's marker plugin loaded into pytest. The plugin
// reports the tests that carry skipif(..., reason="datadog_itr_unskippable") once every conftest hook has added its
// markers, which is what ddtrace checks before it skips a test. A conftest that only names the reason, as
// dd-trace-py's does for the tests it marks, then no longer keeps every file under it runnable.
//
// pytest loads the plugin with -p from a directory added at the end of PYTHONPATH. A command that can't load it,
// such as a Python started with -I or a runner that drops PYTHONPATH, is collected again without it.
func (p *PyTest) DiscoverMarkedCommand(ctx context.Context, argv []string, options RuntimeOptions) ([]testoptimization.Test, []string, error) {
	if len(argv) == 0 || argv[0] == "" {
		return nil, nil, fmt.Errorf("test discovery requires a command")
	}
	env, err := p.platform.DiscoveryEnv(ctx, FullDiscovery, options)
	if err != nil {
		return nil, nil, err
	}
	plugin, err := preparePytestMarkersPlugin(env)
	if err != nil {
		slog.Warn("Could not prepare ddtest's pytest marker plugin; checking unskippable markers in sources", "error", err)
		tests, err := discovery.DiscoverCommand(ctx, p.executor, argv[0], argv[1:], env)
		return tests, nil, err
	}
	defer plugin.remove()
	tests, err := discovery.DiscoverCommand(ctx, p.executor, argv[0], argv[1:], plugin.env)
	report, loaded := plugin.readReport()
	if err != nil {
		if loaded || ctx.Err() != nil {
			return nil, nil, err
		}
		slog.Warn("pytest did not load ddtest's marker plugin; collecting again without it", "error", err)
		tests, err = discovery.DiscoverCommand(ctx, p.executor, argv[0], argv[1:], env)
		return tests, nil, err
	}
	if !loaded || !report.Collected {
		slog.Info("pytest reported no unskippable markers; checking unskippable markers in sources")
		return tests, nil, nil
	}
	return tests, report.unskippableFiles(tests), nil
}

// pytestMarkersPlugin is the plugin module written for one collection, and the environment that loads it.
type pytestMarkersPlugin struct {
	directory string
	report    string
	env       map[string]string
}

func preparePytestMarkersPlugin(env map[string]string) (*pytestMarkersPlugin, error) {
	if err := os.MkdirAll(constants.PlanDirectory, 0755); err != nil {
		return nil, err
	}
	directory, err := os.MkdirTemp(constants.PlanDirectory, "pytest-markers-")
	if err != nil {
		return nil, err
	}
	plugin := &pytestMarkersPlugin{directory: directory}
	// PYTHONPATH entries are relative to the command's working directory, which a runner may change.
	absolute, err := filepath.Abs(directory)
	if err == nil {
		err = os.WriteFile(filepath.Join(absolute, pytestMarkersModule+".py"), []byte(pytestMarkersScript), 0644)
	}
	if err != nil {
		plugin.remove()
		return nil, err
	}
	plugin.report = filepath.Join(absolute, "markers.json")
	plugin.env = maps.Clone(env)
	plugin.env["PYTEST_ADDOPTS"] = strings.TrimSpace(env["PYTEST_ADDOPTS"] + " -p " + pytestMarkersModule)
	// The project's own entries keep their precedence.
	plugin.env["PYTHONPATH"] = appendPathListEntry(inheritedValue(env, "PYTHONPATH"), absolute)
	plugin.env[pytestMarkersReportEnv] = plugin.report
	return plugin, nil
}

func (p *pytestMarkersPlugin) remove() { _ = os.RemoveAll(p.directory) }

// readReport reads the plugin's report; loaded is false when the plugin never wrote one.
func (p *pytestMarkersPlugin) readReport() (report pytestMarkersReport, loaded bool) {
	data, err := os.ReadFile(p.report)
	if err != nil {
		return pytestMarkersReport{}, false
	}
	if err := json.Unmarshal(data, &report); err != nil {
		// Something the plugin wrote: it loaded, but the report can't be trusted.
		return pytestMarkersReport{}, true
	}
	return report, true
}

// pytestMarkersReport is what the plugin writes: whether collection finished, and the absolute paths of the files
// of all collected items and of the unskippable ones.
type pytestMarkersReport struct {
	Collected   bool     `json:"collected"`
	Files       []string `json:"files"`
	Unskippable []string `json:"unskippable"`
}

// unskippableFiles maps the report's paths onto tests' source files. It is nil when the report doesn't name a file
// of every test, since its paths then don't match the discovery report's and could miss a marked file.
func (r pytestMarkersReport) unskippableFiles(tests []testoptimization.Test) []string {
	root, err := os.Getwd()
	if err == nil {
		root, err = filepath.EvalSymlinks(root)
	}
	if err != nil {
		slog.Warn("Could not resolve the working directory; checking unskippable markers in sources", "error", err)
		return nil
	}
	reported := map[string]bool{}
	for _, file := range r.Files {
		reported[reportedSourceFile(root, file)] = true
	}
	for _, test := range tests {
		if file := utils.NormalizePath(test.SuiteSourceFile); !reported[file] {
			slog.Warn("pytest's marker report does not name a collected test file; checking unskippable markers in sources", "sourceFile", file)
			return nil
		}
	}
	unskippable := []string{}
	for _, file := range r.Unskippable {
		unskippable = append(unskippable, reportedSourceFile(root, file))
	}
	slices.Sort(unskippable)
	return slices.Compact(unskippable)
}

// reportedSourceFile names a reported file as discovery names source files: relative to root with forward slashes,
// or absolute when it is outside root.
func reportedSourceFile(root, file string) string {
	if resolved, err := filepath.EvalSymlinks(file); err == nil {
		file = resolved
	}
	if relative, err := filepath.Rel(root, file); err == nil && filepath.IsLocal(relative) {
		return utils.NormalizePath(relative)
	}
	return filepath.ToSlash(filepath.Clean(file))
}

// inheritedValue is the value of key a command started with env sees.
func inheritedValue(env map[string]string, key string) string {
	value, ok := env[key]
	if !ok {
		return os.Getenv(key)
	}
	if value == ext.UnsetEnvironment {
		return ""
	}
	return value
}

func appendPathListEntry(list, entry string) string {
	if list == "" {
		return entry
	}
	return list + string(os.PathListSeparator) + entry
}
