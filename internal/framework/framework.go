package framework

import (
	"context"
	"fmt"

	"github.com/DataDog/ddtest/internal/discovery"
	"github.com/DataDog/ddtest/internal/ext"
)

type Framework interface {
	// Command identifies the executable and base arguments used by the framework.
	Command() (string, []string)
	Name() string
	TestPattern() string
	DiscoverTestFiles(ctx context.Context, testFiles discovery.TestFileSet) ([]string, error)
	// DiscoverTests runs full test discovery. The report also names the files the SDK marks unskippable, when it says
	// for every test whether it is.
	DiscoverTests(ctx context.Context, testFiles discovery.TestFileSet) (discovery.CommandReport, error)
	RunTests(ctx context.Context, testFiles []string, envMap map[string]string) error
	Platform() PlatformEnvironment
	SupportsFullTestDiscovery() bool
	SourceFileForSuite(suite string) (string, bool)
	HasUnskippableMarker(testFile string) bool
}

// TestFileMatcher tells which changed files can add tests to an earlier collection, besides the ones a framework
// says change the collection. A framework that can tell learns it from the tests the earlier collection found.
type TestFileMatcher interface {
	// MayHoldTests reports from its path, relative to the repository root, whether a file can hold tests the
	// earlier collection doesn't list.
	MayHoldTests(path string) bool
}

// CommandDiscoverer collects SDK discovery records for an unchanged framework command.
type CommandDiscoverer interface {
	DiscoverCommand(context.Context, []string, RuntimeOptions) (discovery.CommandReport, error)
}

func discoverCommand(ctx context.Context, platform PlatformEnvironment, executor ext.CommandExecutor, argv []string, options RuntimeOptions) (discovery.CommandReport, error) {
	if len(argv) == 0 || argv[0] == "" {
		return discovery.CommandReport{}, fmt.Errorf("test discovery requires a command")
	}
	env, err := platform.DiscoveryEnv(ctx, FullDiscovery, options)
	if err != nil {
		return discovery.CommandReport{}, err
	}
	return discovery.DiscoverCommand(ctx, executor, argv[0], argv[1:], env)
}
