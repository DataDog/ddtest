package framework

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/DataDog/ddtest/internal/constants"
	"github.com/DataDog/ddtest/internal/discovery"
	"github.com/DataDog/ddtest/internal/ext"
)

//go:embed scripts/pytest_discovery_guard.py
var pytestDiscoveryGuard string

// DiscoverCommand lets pytest interpret the original arguments and configuration.
func (p *PyTest) DiscoverCommand(ctx context.Context, argv []string, options RuntimeOptions) (CommandDiscovery, error) {
	if err := ctx.Err(); err != nil {
		return CommandDiscovery{}, err
	}
	if len(argv) == 0 || argv[0] == "" {
		return CommandDiscovery{}, fmt.Errorf("test discovery requires a command")
	}
	env, err := p.platform.DiscoveryEnv(ctx, FullDiscovery, options)
	if err != nil {
		return CommandDiscovery{}, err
	}
	if err := os.MkdirAll(constants.PlanDirectory, 0755); err != nil {
		return CommandDiscovery{}, err
	}
	directory, err := os.MkdirTemp(constants.PlanDirectory, "pytest-discovery-")
	if err != nil {
		return CommandDiscovery{}, err
	}
	defer func() { _ = os.RemoveAll(directory) }()
	if err := os.Chmod(directory, 0755); err != nil {
		return CommandDiscovery{}, err
	}
	if err := os.WriteFile(filepath.Join(directory, "ddtest_pytest_discovery_guard.py"), []byte(pytestDiscoveryGuard), 0644); err != nil {
		return CommandDiscovery{}, err
	}
	if env == nil {
		env = make(map[string]string)
	}
	pythonPath := commandEnvironmentValue(env, "PYTHONPATH")
	runtimeReport := filepath.Join(directory, "runtime.json")
	env["DD_TEST_OPTIMIZATION_DISCOVERY_RUNTIME_FILE"] = filepath.ToSlash(runtimeReport)
	env["DD_TEST_OPTIMIZATION_DISCOVERY_PYTHONPATH"] = filepath.ToSlash(directory)
	env["PYTHONPATH"] = filepath.ToSlash(directory)
	if pythonPath != "" {
		env["PYTHONPATH"] += string(os.PathListSeparator) + pythonPath
	}
	plugins := strings.TrimSpace(commandEnvironmentValue(env, "PYTEST_PLUGINS"))
	env["PYTEST_PLUGINS"] = "ddtest_pytest_discovery_guard"
	if plugins != "" {
		env["PYTEST_PLUGINS"] += "," + plugins
	}
	tests, err := discovery.DiscoverCommand(ctx, p.executor, argv[0], argv[1:], env)
	if err != nil {
		return CommandDiscovery{}, err
	}
	data, err := os.ReadFile(runtimeReport)
	if err != nil {
		return CommandDiscovery{}, fmt.Errorf("read collection runtime: %w", err)
	}
	configurations := map[string]string{}
	if err := json.Unmarshal(data, &configurations); err != nil {
		return CommandDiscovery{}, fmt.Errorf("read collection runtime: %w", err)
	}
	for _, key := range []string{"runtime.name", "runtime.version", "os.platform", "os.architecture", "os.version"} {
		if configurations[key] == "" {
			return CommandDiscovery{}, fmt.Errorf("collection runtime is missing %s", key)
		}
	}
	return CommandDiscovery{Tests: tests, Configurations: configurations}, nil
}

func commandEnvironmentValue(env map[string]string, key string) string {
	if value, exists := env[key]; exists {
		if value == ext.UnsetEnvironment {
			return ""
		}
		return value
	}
	return os.Getenv(key)
}

var pytestPythonExecutable = regexp.MustCompile(`^python([0-9]+(\.[0-9]+)*t?)?$`)

// IsPytestCommand recognizes framework entry points without interpreting their options.
func IsPytestCommand(argv []string) bool {
	if len(argv) == 0 {
		return false
	}
	name := strings.ToLower(filepath.Base(strings.ReplaceAll(argv[0], `\`, "/")))
	name = strings.TrimSuffix(name, ".exe")
	if name == "pytest" {
		return true
	}
	if !pytestPythonExecutable.MatchString(name) || len(argv) < 2 {
		return false
	}
	return argv[1] == "-mpytest" || len(argv) >= 3 && argv[1] == "-m" && argv[2] == "pytest"
}
