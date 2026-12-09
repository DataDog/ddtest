package framework

import (
	"context"
	"fmt"

	"github.com/DataDog/ddtest/internal/discovery"
	"github.com/DataDog/ddtest/internal/ext"
	"github.com/DataDog/ddtest/internal/testoptimization"
)

type Framework interface {
	// Command identifies the executable and base arguments used by the framework.
	Command() (string, []string)
	Name() string
	TestPattern() string
	DiscoverTestFiles(ctx context.Context, testFiles discovery.TestFileSet) ([]string, error)
	DiscoverTests(ctx context.Context, testFiles discovery.TestFileSet) ([]testoptimization.Test, error)
	RunTests(ctx context.Context, testFiles []string, envMap map[string]string) error
	Platform() PlatformEnvironment
	SupportsFullTestDiscovery() bool
	SourceFileForSuite(suite string) (string, bool)
	HasUnskippableMarker(testFile string) bool
}

// CommandDiscoverer collects SDK discovery records for an unchanged framework command.
type CommandDiscoverer interface {
	DiscoverCommand(context.Context, []string, RuntimeOptions) ([]testoptimization.Test, error)
}

// CommandCollector is a CommandDiscoverer that also reports which files failed to collect, through a plugin of
// ddtest's own. When the command fails and the report names the files that failed, it returns the tests of the
// other files with the command's error. The report is nil when the plugin didn't report, and then the tests are
// nil too whenever the command failed.
type CommandCollector interface {
	CollectCommand(context.Context, []string, RuntimeOptions) ([]testoptimization.Test, *CollectionReport, error)
}

// CollectionReport is what collecting a command saw besides its tests.
type CollectionReport struct {
	// Errors are the files that failed to collect, each with the framework's message.
	Errors []CollectionError
	// Files are the files the framework collected at least one test from, relative to the directory the command
	// ran in and sorted, including files whose tests are all skipped or deselected. Nil when not reported.
	Files []string
	// StaticSkips are the tests the discovery leaves out of its tests because they are skipped whatever runs, in
	// the discovery's own records. Nil when the discovery couldn't name them.
	StaticSkips []testoptimization.Test
}

// CollectionError is a file that failed to collect, relative to the directory the command ran in, and the
// framework's message for it.
type CollectionError struct {
	File    string `json:"file"`
	Message string `json:"message"`
}

func discoverCommand(ctx context.Context, platform PlatformEnvironment, executor ext.CommandExecutor, argv []string, options RuntimeOptions) ([]testoptimization.Test, error) {
	if len(argv) == 0 || argv[0] == "" {
		return nil, fmt.Errorf("test discovery requires a command")
	}
	env, err := platform.DiscoveryEnv(ctx, FullDiscovery, options)
	if err != nil {
		return nil, err
	}
	return discovery.DiscoverCommand(ctx, executor, argv[0], argv[1:], env)
}
