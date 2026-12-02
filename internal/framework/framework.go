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

func discoverCommand(ctx context.Context, platform PlatformEnvironment, executor ext.CommandExecutor, argv []string, options RuntimeOptions) ([]testoptimization.Test, error) {
	if len(argv) == 0 || argv[0] == "" {
		return nil, fmt.Errorf("test discovery requires a command")
	}
	options.Command = argv
	env, err := platform.DiscoveryEnv(ctx, FullDiscovery, options)
	if err != nil {
		return nil, err
	}
	return discovery.DiscoverCommand(ctx, executor, argv[0], argv[1:], env)
}
