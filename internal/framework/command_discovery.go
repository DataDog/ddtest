package framework

import (
	"context"
	"fmt"

	"github.com/DataDog/ddtest/internal/discovery"
	"github.com/DataDog/ddtest/internal/ext"
	"github.com/DataDog/ddtest/internal/testoptimization"
)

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
