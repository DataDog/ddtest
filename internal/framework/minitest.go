package framework

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/DataDog/ddtest/internal/discovery"
	"github.com/DataDog/ddtest/internal/ext"
	"github.com/DataDog/ddtest/internal/settings"
	"github.com/DataDog/ddtest/internal/testoptimization"
	"github.com/DataDog/ddtest/internal/utils"
)

const (
	binRailsPath            = "bin/rails"
	minitestTestFilePattern = "*_test.rb"
	minitestRootDir         = "test"
)

type Minitest struct {
	executor        ext.CommandExecutor
	commandOverride []string
	platform        PlatformEnvironment
}

func NewMinitest(p PlatformEnvironment) *Minitest {
	return &Minitest{
		executor:        &ext.DefaultCommandExecutor{},
		commandOverride: loadCommandOverride(),
		platform:        p,
	}
}

func (m *Minitest) Platform() PlatformEnvironment { return m.platform }

func (m *Minitest) Name() string {
	return "minitest"
}

// DiscoverCommand returns the SDK discovery records for the supplied Ruby command.
func (m *Minitest) DiscoverCommand(ctx context.Context, argv []string, options RuntimeOptions) (discovery.CommandReport, error) {
	return discoverCommand(ctx, m.platform, m.executor, argv, options)
}

func (m *Minitest) DiscoverTests(ctx context.Context, testFiles discovery.TestFileSet) (discovery.CommandReport, error) {
	discovery.Cleanup()

	if testFiles.Empty() {
		return discovery.CommandReport{Tests: []testoptimization.Test{}}, nil
	}

	envMap, err := m.platform.DiscoveryEnv(ctx, FullDiscovery, RuntimeOptions{})
	if err != nil {
		return discovery.CommandReport{}, err
	}

	executable, args, isRails := m.getMinitestCommand(ctx)

	if isRails {
		if testFiles.UseExplicitFiles() {
			args = withFrameworkFiles(executable, args, "rails", testFiles.ExplicitFiles)
		} else {
			args = withFrameworkFiles(executable, args, "rails", []string{testFiles.Pattern})
		}
	} else {
		args = withFrameworkFiles(executable, args, "rake", nil)
		// Non-Rails Minitest discovery uses Rake's TEST pattern input; planner post-filtering removes excluded files.
		envMap["TEST"] = testFiles.Pattern
	}

	return discovery.DiscoverTests(ctx, m.executor, executable, args, envMap)
}

func (m *Minitest) TestPattern() string {
	if custom := settings.GetTestsLocation(); custom != "" {
		return custom
	}
	return filepath.Join(minitestRootDir, "**", minitestTestFilePattern)
}

func (m *Minitest) DiscoverTestFiles(ctx context.Context, testFiles discovery.TestFileSet) ([]string, error) {
	if testFiles.Empty() {
		return []string{}, nil
	}
	if testFiles.UseExplicitFiles() {
		return testFiles.ExplicitFiles, nil
	}
	return discovery.DiscoverTestFiles(testFiles.Pattern, settings.GetTestsExcludePattern())
}

func (m *Minitest) RunTests(ctx context.Context, testFiles []string, envMap map[string]string) error {
	command, args, isRails := m.getMinitestCommand(ctx)
	slog.Info("Running tests with command", "command", command, "args", args)

	// Add test files if provided
	if len(testFiles) > 0 {
		if isRails {
			// Rails test accepts files as command-line arguments
			args = withFrameworkFiles(command, args, "rails", testFiles)
		} else {
			args = withFrameworkFiles(command, args, "rake", nil)
			// Rake test requires TEST_FILES environment variable
			if envMap == nil {
				envMap = make(map[string]string)
			}
			envMap["TEST_FILES"] = strings.Join(testFiles, " ")
		}
	}

	mergedEnv, err := m.platform.RunEnv(RuntimeOptions{Env: envMap})
	if err != nil {
		return err
	}
	return m.executor.Run(ctx, command, args, mergedEnv)
}

// isRailsApplication determines if the current project is a Rails application
func (m *Minitest) isRailsApplication(ctx context.Context) bool {
	// Check if rails gem is installed
	// Command selection must not resolve or create a customer's lockfile.
	probeEnv := map[string]string{"BUNDLE_FROZEN": "true"}
	output, err := m.executor.CombinedOutput(ctx, "bundle", []string{"show", "rails"}, probeEnv)
	if err != nil {
		slog.Debug("Not a Rails application: bundle show rails failed", "output", string(output), "error", err)
		return false
	}

	// Bundler can emit tracer debug logs alongside the gem path (DD_TRACE_DEBUG).
	// Find the path on its own line rather than treating all output as a path.
	var railsPath string
	for line := range strings.SplitSeq(string(output), "\n") {
		candidate := strings.TrimSpace(line)
		if info, err := os.Stat(candidate); err == nil && info.IsDir() {
			railsPath = candidate
			break
		}
	}
	if railsPath == "" {
		slog.Debug("Not a Rails application: bundle show rails returned no existing gem directory", "output", string(output))
		return false
	}

	// Check if rails command works
	output, err = m.executor.CombinedOutput(ctx, "bundle", []string{"exec", "rails", "version"}, probeEnv)
	if err != nil {
		slog.Debug("Not a Rails application: bundle exec rails version failed", "output", string(output), "error", err)
		return false
	}

	// Rails version output can also be surrounded by tracer debug logs.
	for line := range strings.SplitSeq(string(output), "\n") {
		versionOutput := strings.TrimSpace(line)
		if strings.HasPrefix(versionOutput, "Rails ") {
			slog.Debug("Detected Rails application", "version_output", versionOutput)
			return true
		}
	}

	slog.Debug("Not a Rails application: rails version output has no line starting with 'Rails '", "output", string(output))
	return false
}

// getMinitestCommand determines whether to use rails test or rake test
// Returns: command, args, isRails
func (m *Minitest) getMinitestCommand(ctx context.Context) (string, []string, bool) {
	isRails := m.isRailsApplication(ctx)
	if len(m.commandOverride) > 0 {
		return m.commandOverride[0], m.commandOverride[1:], isRails
	}
	if isRails {
		// Check if bin/rails exists and is executable
		if info, err := os.Stat(binRailsPath); err == nil && !info.IsDir() {
			// Check if file is executable
			if info.Mode()&0111 != 0 {
				slog.Info("Found Ruby on Rails. Using bin/rails test for Minitest commands")
				return binRailsPath, []string{"test"}, true
			}
		}
		slog.Info("Found Ruby on Rails. Using bundle exec rails test for Minitest commands")
		return "bundle", []string{"exec", "rails", "test"}, true
	}

	slog.Info("No Ruby on Rails found. Using bundle exec rake test for Minitest commands")
	return "bundle", []string{"exec", "rake", "test"}, false
}

func (m *Minitest) SupportsFullTestDiscovery() bool {
	return true
}

func (m *Minitest) SourceFileForSuite(suite string) (string, bool) {
	return trailingRubySuiteSourceFile(suite)
}

func (m *Minitest) HasUnskippableMarker(testFile string) bool {
	return utils.FileContainsAll(testFile, "datadog_itr_unskippable")
}

func (m *Minitest) Command() (string, []string) {
	command, args, _ := m.getMinitestCommand(context.Background())
	return command, args
}
