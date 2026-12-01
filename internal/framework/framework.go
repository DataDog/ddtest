package framework

import (
	"context"

	"github.com/DataDog/ddtest/internal/discovery"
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

// CommandDiscovery contains test identities and runtime tags from the collection process.
type CommandDiscovery struct {
	Tests          []testoptimization.Test
	Configurations map[string]string
}

// CommandDiscoverer collects the tests selected by an unchanged framework command.
type CommandDiscoverer interface {
	DiscoverCommand(context.Context, []string, RuntimeOptions) (CommandDiscovery, error)
}
