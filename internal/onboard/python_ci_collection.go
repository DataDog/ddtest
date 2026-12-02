package onboard

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/DataDog/ddtest/internal/framework"
	"github.com/DataDog/ddtest/internal/platform"
	"github.com/DataDog/ddtest/internal/testoptimization/api"
)

//go:embed scripts/python_runner_collection.py
var pythonRunnerCollection string

// CollectPythonCICommand collects a command in the environment declared by its runner.
func CollectPythonCICommand(ctx context.Context, root string, job PythonCIJob, command *PythonCICommand) error {
	if !framework.IsPytestCommand(command.Argv) {
		return fmt.Errorf("command does not support pytest discovery")
	}
	for _, arg := range command.Argv {
		if slices.Contains([]string{"&&", "||", ";", "|", ">", "<"}, arg) {
			return fmt.Errorf("compound commands do not support pytest discovery")
		}
	}
	variables := maps.Clone(job.Variables)
	if variables == nil {
		variables = map[string]string{}
	}
	maps.Copy(variables, command.Variables)
	argv := slices.Clone(command.DiscoveryArgv)
	var runtimeFile string
	if command.RunnerSuite != "" {
		directory, err := os.MkdirTemp(filepath.Join(root, ".testoptimization"), "ci-collection-")
		if os.IsNotExist(err) {
			if err = os.MkdirAll(filepath.Join(root, ".testoptimization"), 0755); err != nil {
				return err
			}
			directory, err = os.MkdirTemp(filepath.Join(root, ".testoptimization"), "ci-collection-")
		}
		if err != nil {
			return err
		}
		defer func() { _ = os.RemoveAll(directory) }()
		relative, err := filepath.Rel(root, directory)
		if err != nil {
			return err
		}
		script := filepath.Join(relative, "collect.py")
		input := filepath.Join(relative, "selection.json")
		runtimeFile = filepath.Join(relative, "runtime.json")
		interpreter := "python"
		if platform.IsPythonExecutable(command.Argv[0]) {
			interpreter = command.Argv[0]
		} else if filepath.Dir(command.Argv[0]) != "." {
			interpreter = filepath.Join(filepath.Dir(command.Argv[0]), "python")
			if strings.HasSuffix(strings.ToLower(command.Argv[0]), ".exe") {
				interpreter += ".exe"
			}
		}
		data, err := json.Marshal(struct {
			Suite       string            `json:"suite"`
			Environment string            `json:"environment"`
			Invocation  int               `json:"invocation"`
			Argv        []string          `json:"argv"`
			Variables   map[string]string `json:"variables"`
			RuntimeFile string            `json:"runtime_file"`
			Interpreter string            `json:"interpreter"`
		}{command.RunnerSuite, command.EnvironmentHash, command.RunnerInvocation, command.Argv, variables, filepath.ToSlash(runtimeFile), interpreter})
		if err != nil {
			return err
		}
		if err = os.WriteFile(filepath.Join(directory, "ddtest_runner_environment.py"), []byte(pythonRunnerEnvironment), 0600); err != nil {
			return err
		}
		if err = os.WriteFile(filepath.Join(root, script), []byte(pythonRunnerCollection), 0600); err != nil {
			return err
		}
		if err = os.WriteFile(filepath.Join(root, input), data, 0600); err != nil {
			return err
		}
		argv = []string{filepath.Join(root, "scripts/uv-run-script"), script, input}
	} else if len(argv) == 0 {
		return fmt.Errorf("runner did not declare a collection command for its environment")
	} else if !framework.IsPytestCommand(argv) {
		return fmt.Errorf("runner collection command does not identify a supported pytest interpreter")
	}
	declared := maps.Clone(command.Configurations)
	tests, err := framework.NewPytest(platform.NewPython()).DiscoverCommand(ctx, argv, framework.RuntimeOptions{Env: variables})
	if err != nil {
		return err
	}
	if len(tests) == 0 {
		return fmt.Errorf("full discovery returned no tests")
	}
	probe := map[string]string{}
	if runtimeFile != "" {
		data, err := os.ReadFile(filepath.Join(root, runtimeFile))
		if err != nil {
			return fmt.Errorf("read collected worker runtime: %w", err)
		}
		if err = json.Unmarshal(data, &probe); err != nil {
			return fmt.Errorf("read collected worker runtime: %w", err)
		}
		if err := platform.ValidatePythonCommandDiscoveryVersion(probe["_ddtest.ddtrace_version"]); err != nil {
			return err
		}
		delete(probe, "_ddtest.ddtrace_version")
	}
	command.Configurations = maps.Clone(probe)
	if command.Configurations == nil {
		command.Configurations = map[string]string{}
	}
	maps.Copy(command.Configurations, declared)
	if runtimeFile != "" {
		for _, version := range []string{probe["runtime.version"], command.Configurations["runtime.version"]} {
			if command.PythonVersion != "" && version != command.PythonVersion && !strings.HasPrefix(version, command.PythonVersion+".") {
				return fmt.Errorf("collected Python version differs from the declared environment: %s", command.PythonVersion)
			}
		}
	}
	custom := variables["DD_TAGS"]
	if inherited, ok := variables["_CI_DD_TAGS"]; ok {
		custom = inherited
	}
	for key, value := range api.CustomConfigurationsFromTags(custom) {
		command.Configurations["test.configuration."+key] = value
	}
	files := map[string]bool{}
	for _, test := range tests {
		if test.SuiteSourceFile != "" {
			files[test.SuiteSourceFile] = true
		}
	}
	command.DiscoveredTests = tests
	command.CandidateTestFiles = slices.Sorted(maps.Keys(files))
	if version := command.Configurations["runtime.version"]; runtimeFile != "" && version != "" {
		parts := strings.Split(version, ".")
		if len(parts) >= 2 {
			command.PythonVersion = strings.Join(parts[:2], ".")
		}
	}
	return ctx.Err()
}
