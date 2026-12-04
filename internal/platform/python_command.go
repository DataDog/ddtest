package platform

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/DataDog/ddtest/internal/constants"

	"github.com/DataDog/ddtest/internal/runmetadata"
	"github.com/DataDog/ddtest/internal/settings"
)

// InheritedTestSkippingLevel reads the tracer mode for an existing command.
// Commands run by ddtest use TestSkippingLevel and set the worker mode themselves.
func (p *Python) InheritedTestSkippingLevel() settings.TestSkippingLevel {
	value, exists := os.LookupEnv("_DD_CIVISIBILITY_ITR_SUITE_MODE")
	if !exists {
		return p.TestSkippingLevel()
	}
	if strings.EqualFold(value, "true") || value == "1" {
		return settings.TestSkippingLevelSuite
	}
	return settings.TestSkippingLevelTest
}

// CommandEnvironmentName applies the Python tracer's environment override.
func (p *Python) CommandEnvironmentName() string {
	if value, exists := os.LookupEnv("_CI_DD_ENV"); exists {
		return value
	}
	return runmetadata.EnvironmentName(os.Getenv("DD_ENV"))
}

// CommandTestSkippingLevel resolves an explicit mode or the tracer environment.
func (p *Python) CommandTestSkippingLevel(override settings.TestSkippingLevel) settings.TestSkippingLevel {
	if override != "" {
		return settings.NormalizeTestSkippingLevel(override)
	}
	if _, exists := os.LookupEnv("_DD_CIVISIBILITY_ITR_SUITE_MODE"); exists {
		return p.InheritedTestSkippingLevel()
	}
	return settings.TestSkippingLevelSuite
}

// FrameworkArguments returns the arguments argv passes to the named framework when it runs it: directly, as
// `python -m`, or through `uv run` or `poetry run`. ok is false when argv doesn't run the framework.
func (p *Python) FrameworkArguments(name string, argv []string) ([]string, bool) {
	return PythonRunnerArguments(argv, name)
}

// majorMinorVersion keeps the major and minor parts of a version.
func majorMinorVersion(version string) string {
	parts := strings.SplitN(version, ".", 3)
	if len(parts) >= 2 {
		return parts[0] + "." + parts[1]
	}
	return version
}

// CommandConfigurations uses the selected interpreter or explicit worker tags.
func (p *Python) CommandConfigurations(ctx context.Context, argv []string) (map[string]string, error) {
	return p.commandConfigurations(func() (map[string]string, error) {
		if len(argv) == 0 {
			return nil, errNoInterpreter
		}
		interpreter, prefix, err := PythonProbeCommand(argv[0], argv[1:])
		if err != nil {
			return nil, fmt.Errorf("%w: %w", errNoInterpreter, err)
		}
		return p.CreateTagsMapForInterpreter(ctx, interpreter, prefix)
	})
}

// MeasuredCommandConfigurations is CommandConfigurations for a command whose interpreter ddtest can't start itself,
// such as one a repository runner runs in its own environment: measured holds the runtime tags that interpreter
// reported where it collected.
func (p *Python) MeasuredCommandConfigurations(measured map[string]string) (map[string]string, error) {
	return p.commandConfigurations(func() (map[string]string, error) { return measured, nil })
}

// errNoInterpreter is a measure's error when the command names no Python that ddtest can probe.
var errNoInterpreter = errors.New("supply complete --runtime-tags or a command that names its Python")

// commandConfigurations builds a command's configurations from explicit worker tags, or else from the runtime tags
// measure reports for the interpreter that collects. Explicit tags must name that interpreter's version.
func (p *Python) commandConfigurations(measure func() (map[string]string, error)) (map[string]string, error) {
	var tags map[string]string
	if settings.GetRuntimeTags() != "" {
		var err error
		tags, err = settings.GetRuntimeTagsMap()
		if err != nil {
			return nil, err
		}
	} else {
		var err error
		if tags, err = measure(); err != nil {
			return nil, err
		}
	}

	configurations := map[string]string{}
	for _, key := range []string{"runtime.name", "runtime.version", "os.platform", "os.architecture", "os.version"} {
		if tags[key] == "" {
			return nil, fmt.Errorf("planning requires a complete runtime configuration: missing %s", key)
		}
		if tags[key] != "" {
			configurations[key] = tags[key]
		}
	}
	if settings.GetRuntimeTags() != "" {
		// The override names the workers' runtime, but collection runs the command's own Python. When their
		// versions differ, the collected tests may not be the ones the workers run.
		collecting, err := measure()
		if err != nil && !errors.Is(err, errNoInterpreter) {
			return nil, err
		}
		if err == nil && majorMinorVersion(collecting["runtime.version"]) != majorMinorVersion(tags["runtime.version"]) {
			return nil, fmt.Errorf("--runtime-tags declare Python %s, but the command collects with Python %s", tags["runtime.version"], collecting["runtime.version"])
		}
	}
	customTags := os.Getenv("DD_TAGS")
	if inherited, exists := os.LookupEnv("_CI_DD_TAGS"); exists {
		customTags = inherited
	}
	for key, value := range runmetadata.CustomConfigurations(customTags) {
		configurations["test.configuration."+key] = value
	}
	for key, value := range tags {
		if strings.HasPrefix(key, "test.configuration.") || key == "runtime.architecture" || key == "test.bundle" {
			configurations[key] = value
		}
	}
	return configurations, nil
}

//go:embed scripts/python_packages.py
var pythonPackagesScript string

// CommandPackages are the packages installed for a test command: every distribution as name==version, sorted,
// and the framework plugins with their versions.
type CommandPackages struct {
	Distributions []string          `json:"distributions"`
	Plugins       map[string]string `json:"plugins"`
}

// CommandPackages lists the distributions installed for the Python argv runs, and as plugins the framework's
// distribution and the ones that register an entry point of pluginGroup, such as pytest11 for pytest.
func (p *Python) CommandPackages(ctx context.Context, argv []string, framework, pluginGroup string) (CommandPackages, error) {
	if len(argv) == 0 {
		return CommandPackages{}, fmt.Errorf("no command")
	}
	interpreter, prefix, err := PythonProbeCommand(argv[0], argv[1:])
	if err != nil {
		return CommandPackages{}, err
	}
	if err := os.MkdirAll(constants.PlanDirectory, 0755); err != nil {
		return CommandPackages{}, err
	}
	output := filepath.Join(constants.PlanDirectory, "python_packages.json")
	defer func() { _ = os.Remove(output) }()
	args := append(slices.Clone(prefix), "-c", pythonPackagesScript, output, pluginGroup, framework)
	if combined, err := p.executor.CombinedOutput(ctx, interpreter, args, nil); err != nil {
		return CommandPackages{}, runtimeTagProbeError("failed to list installed packages", combined, err)
	}
	data, err := os.ReadFile(output)
	if err != nil {
		return CommandPackages{}, err
	}
	return ParseCommandPackages(data)
}

// ParseCommandPackages reads the packages the packages probe wrote.
func ParseCommandPackages(data []byte) (CommandPackages, error) {
	var packages CommandPackages
	if err := json.Unmarshal(data, &packages); err != nil {
		return CommandPackages{}, fmt.Errorf("parse installed packages: %w", err)
	}
	if packages.Distributions == nil || packages.Plugins == nil {
		return CommandPackages{}, fmt.Errorf("installed packages are incomplete")
	}
	return packages, nil
}

// PythonProbeScripts are the scripts that probe a Python: the one that writes its runtime tags to the file its
// first argument names, and the one that writes its packages to its first argument's file, given a framework's
// plugin entry point group and the framework as the next two. A worker that runs inside an environment ddtest can't
// start itself, such as a repository runner's, runs them there.
func PythonProbeScripts() (runtimeTags, packages string) {
	return pythonEnvScript, pythonPackagesScript
}

// ResetCommandEnvironment reads the framework's base environment, such as PYTEST_ADDOPTS, from the process again.
// Collection calls it once a command's environment is applied, and again once it is restored.
func (p *Python) ResetCommandEnvironment() {
	p.frameworkEnv = p.baseEnv()
}

// CommandLockFiles are the lock files a Python job may install from, as patterns relative to the repository root.
func (p *Python) CommandLockFiles() []string {
	return []string{"uv.lock", "poetry.lock", "pdm.lock", "Pipfile.lock", "requirements*.txt"}
}
