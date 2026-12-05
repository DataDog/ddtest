package selection

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/DataDog/ddtest/internal/constants"
	"github.com/DataDog/ddtest/internal/discovery"
	"github.com/DataDog/ddtest/internal/ext"
	"github.com/DataDog/ddtest/internal/platform"
	"github.com/kballard/go-shellquote"
)

//go:embed scripts/python_runner.py
var pythonRunnerModule string

//go:embed scripts/python_runner_catalog.py
var pythonRunnerCatalog string

//go:embed scripts/python_runner_collection.py
var pythonRunnerCollection string

//go:embed scripts/python_runner_worker.py
var pythonRunnerWorker string

const (
	// pythonRunnerScript is the repository's test runner, which pythonRunnerLauncher runs with the dependencies its
	// inline script metadata declares.
	pythonRunnerScript   = "scripts/run-tests"
	pythonRunnerLauncher = "scripts/uv-run-script"
	// pythonRunnerModuleName is the name ddtest's scripts import the runner loader as.
	pythonRunnerModuleName = "ddtest_python_runner"
	// pythonRunnerUnsupported is the exit status of a listing that found no runner interface it knows.
	pythonRunnerUnsupported = 3
)

// The listing's bounds: its time, what it may print, and how long to wait for output pipes a descendant keeps open
// after the listing exits.
var (
	pythonRunnerListingTimeout   = 2 * time.Minute
	pythonRunnerListingLimit     = 16 << 20
	pythonRunnerDiagnosticLimit  = 64 << 10
	pythonRunnerListingWaitDelay = 5 * time.Second
)

// pythonRunner is a Python repository's own test runner, scripts/run-tests: it declares test environments by
// suite, each with its Python and the commands it runs, and prepares an environment before it runs its commands.
// ddtest lists the environments through the runner's TestRunner, and collects a command by having run_tests run
// ddtest's worker in its place.
type pythonRunner struct {
	executor ext.CommandExecutor
	// listings are the runner's listings by the process environment they were listed in, since the runner's
	// environments can depend on it.
	listings map[string]pythonRunnerListing
}

func newPythonRunner() *pythonRunner {
	return &pythonRunner{executor: &ext.DefaultCommandExecutor{}, listings: map[string]pythonRunnerListing{}}
}

// pythonRunnerListing is what the runner lists: its suites, their environments, and the commands each runs.
type pythonRunnerListing struct {
	Suites []struct {
		Name         string `json:"name"`
		Environments []struct {
			Hash        string `json:"hash"`
			Python      string `json:"python"`
			Invocations []struct {
				Command string `json:"command"`
			} `json:"invocations"`
		} `json:"environments"`
	} `json:"suites"`
}

func (r *pythonRunner) resolve(ctx context.Context, reference RunnerReference) (runnerInvocation, error) {
	listing, err := r.listing(ctx)
	if err != nil {
		return runnerInvocation{}, err
	}
	for _, suite := range listing.Suites {
		if suite.Name != reference.Suite {
			continue
		}
		for _, environment := range suite.Environments {
			if environment.Hash != reference.Environment {
				continue
			}
			index := 0
			switch {
			case reference.Invocation != nil:
				index = *reference.Invocation
			case len(environment.Invocations) != 1:
				return runnerInvocation{}, fmt.Errorf("runner environment %s runs %d commands; name one with runner.invocation", reference.Environment, len(environment.Invocations))
			}
			if index >= len(environment.Invocations) {
				return runnerInvocation{}, fmt.Errorf("runner environment %s has no invocation %d", reference.Environment, index)
			}
			// The runner puts the arguments the job passes through it in place of {cmdargs}.
			command := strings.ReplaceAll(environment.Invocations[index].Command, "{cmdargs}", shellquote.Join(reference.Args...))
			argv, ok := commandWords(command)
			if !ok {
				return runnerInvocation{}, fmt.Errorf("runner command %q is a shell program; collection supports one framework command", command)
			}
			return runnerInvocation{Reference: reference, Command: command, Argv: argv, RuntimeVersion: environment.Python}, nil
		}
		return runnerInvocation{}, fmt.Errorf("runner suite %q has no environment %s", reference.Suite, reference.Environment)
	}
	return runnerInvocation{}, fmt.Errorf("runner has no suite %q", reference.Suite)
}

// listing lists the runner's environments, once per process environment.
func (r *pythonRunner) listing(ctx context.Context) (pythonRunnerListing, error) {
	environ := os.Environ()
	slices.Sort(environ)
	key := sha256.Sum256([]byte(strings.Join(environ, "\x00")))
	if listing, ok := r.listings[hex.EncodeToString(key[:])]; ok {
		return listing, nil
	}
	directory, launcher, err := pythonRunnerDirectory(map[string]string{"catalog.py": pythonRunnerCatalog})
	if err != nil {
		return pythonRunnerListing{}, err
	}
	defer func() { _ = os.RemoveAll(directory) }()
	bounded, cancel := context.WithTimeout(ctx, pythonRunnerListingTimeout)
	defer cancel()
	// no-dd-sa:go-security/command-injection
	cmd := exec.CommandContext(bounded, launcher, filepath.Join(directory, "catalog.py"))
	output, diagnostic := &cappedOutput{limit: pythonRunnerListingLimit}, &cappedOutput{limit: pythonRunnerDiagnosticLimit}
	cmd.Stdout, cmd.Stderr = output, diagnostic
	// The runner is repository code, which never gets Datadog keys; listing needs none.
	cmd.Env = overlayEnviron(slices.DeleteFunc(os.Environ(), func(entry string) bool { return strings.HasPrefix(entry, "DD_APP_KEY=") }),
		map[string]string{"DD_API_KEY": discovery.BaseEnv()["DD_API_KEY"]})
	// A descendant that keeps the output pipes open must not hold the listing past its exit or its timeout, nor
	// outlive it: the listing runs in its own process group, which a timeout kills, and what is left of it is killed
	// once the listing returns.
	cmd.WaitDelay = pythonRunnerListingWaitDelay
	ext.ConfigureProcessTree(cmd)
	err = cmd.Run()
	ext.KillProcessTree(cmd)
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == pythonRunnerUnsupported {
			return pythonRunnerListing{}, fmt.Errorf("runner listing unavailable: %s", strings.TrimSpace(diagnostic.String()))
		}
		return pythonRunnerListing{}, fmt.Errorf("runner listing unavailable: %w: %s", err, lastLines(diagnostic.String(), 20))
	}
	if output.truncated {
		return pythonRunnerListing{}, fmt.Errorf("runner listing exceeds %d bytes", pythonRunnerListingLimit)
	}
	var listing pythonRunnerListing
	if err := json.Unmarshal(output.Bytes(), &listing); err != nil {
		return pythonRunnerListing{}, fmt.Errorf("runner listing unavailable: %w", err)
	}
	r.listings[hex.EncodeToString(key[:])] = listing
	return listing, nil
}

// pythonRunnerSelection is what the collection script and the worker read.
type pythonRunnerSelection struct {
	Suite              string   `json:"suite"`
	Environment        string   `json:"environment"`
	Invocation         int      `json:"invocation"`
	WorkerCommand      string   `json:"worker_command"`
	DiscoveryVariables []string `json:"discovery_variables"`
	Command            string   `json:"command"`
	Probe              []string `json:"probe"`
	EntryPoint         string   `json:"entry_point"`
	RuntimeScript      string   `json:"runtime_script"`
	RuntimeFile        string   `json:"runtime_file"`
	PackagesScript     string   `json:"packages_script"`
	PackagesFile       string   `json:"packages_file"`
	PluginGroup        string   `json:"plugin_group"`
	Framework          string   `json:"framework"`
	Variables          []string `json:"variables"`
	VariablesFile      string   `json:"variables_file"`
	AddOpts            string   `json:"addopts"`
}

func (r *pythonRunner) collect(ctx context.Context, invocation runnerInvocation, framework, pluginGroup string, variables []string) (runnerCollection, error) {
	// The worker probes the Python that runs the command, inside the runner's environment, where it also finds the
	// interpreter a pytest entry point runs.
	interpreter, prefix, entryPoint, err := platform.PythonEnvironmentProbeCommand(invocation.Argv[0], invocation.Argv[1:])
	if err != nil {
		return runnerCollection{}, err
	}
	var probe []string
	launch := []string{"python3"}
	if entryPoint == "" {
		probe = append([]string{interpreter}, prefix...)
		launch = probe
	}
	directory, launcher, err := pythonRunnerDirectory(map[string]string{"collect.py": pythonRunnerCollection, "worker.py": pythonRunnerWorker})
	if err != nil {
		return runnerCollection{}, err
	}
	defer func() { _ = os.RemoveAll(directory) }()
	// The paths are relative to the repository root, where the runner runs its commands, also inside a container
	// that mounts the repository elsewhere.
	file := func(name string) string { return filepath.ToSlash(filepath.Join(directory, name)) }
	runtimeScript, packagesScript := platform.PythonProbeScripts()
	selection := pythonRunnerSelection{
		Suite: invocation.Reference.Suite, Environment: invocation.Reference.Environment,
		WorkerCommand:      shellquote.Join(append(slices.Clone(launch), file("worker.py"), file("selection.json"))...),
		DiscoveryVariables: slices.Sorted(maps.Keys(discovery.BaseEnv())),
		Command:            invocation.Command, Probe: probe, EntryPoint: entryPoint,
		RuntimeScript: runtimeScript, RuntimeFile: file("runtime.json"),
		PackagesScript: packagesScript, PackagesFile: file("packages.json"), PluginGroup: pluginGroup, Framework: framework,
		Variables: variables, VariablesFile: file("variables.json"), AddOpts: platform.PythonDiscoveryAddOpts(),
	}
	if invocation.Reference.Invocation != nil {
		selection.Invocation = *invocation.Reference.Invocation
	}
	data, err := json.Marshal(selection)
	if err != nil {
		return runnerCollection{}, err
	}
	if err := os.WriteFile(file("selection.json"), data, 0600); err != nil {
		return runnerCollection{}, err
	}
	// The runner runs with the command's whole environment, but no Datadog keys; discovery adds only its own
	// variables, with a placeholder key, which the collection script passes on to the worker.
	tests, err := discovery.DiscoverCommand(ctx, r.executor, launcher, []string{file("collect.py"), file("selection.json")},
		map[string]string{"DD_APP_KEY": ext.UnsetEnvironment})
	if err != nil {
		return runnerCollection{}, err
	}
	collection := runnerCollection{Tests: tests}
	if err := readJSONFile(file("runtime.json"), &collection.RuntimeTags); err != nil {
		return runnerCollection{}, fmt.Errorf("read the worker's runtime tags: %w", err)
	}
	if err := readJSONFile(file("variables.json"), &collection.Variables); err != nil {
		return runnerCollection{}, fmt.Errorf("read the worker's variables: %w", err)
	}
	packages, err := os.ReadFile(file("packages.json"))
	if err != nil {
		return runnerCollection{}, fmt.Errorf("read the worker's packages: %w", err)
	}
	if collection.Packages, err = platform.ParseCommandPackages(packages); err != nil {
		return runnerCollection{}, err
	}
	return collection, ctx.Err()
}

// pythonRunnerDirectory writes ddtest's runner scripts to a new directory inside the repository, where a runner
// that runs its commands in a container still finds them, and returns it with the runner's launcher. Each script
// starts with the runner's own inline script metadata, so it runs with the dependencies the runner loads with.
func pythonRunnerDirectory(scripts map[string]string) (string, string, error) {
	launcher := filepath.Join(".", pythonRunnerLauncher)
	source, err := os.ReadFile(pythonRunnerScript)
	if err != nil {
		return "", "", fmt.Errorf("runner listing unavailable: %w", err)
	}
	if info, err := os.Stat(launcher); err != nil || info.IsDir() {
		return "", "", fmt.Errorf("runner listing unavailable: %s runs with %s, which is missing", pythonRunnerScript, pythonRunnerLauncher)
	}
	if err := os.MkdirAll(constants.PlanDirectory, 0755); err != nil {
		return "", "", err
	}
	directory, err := os.MkdirTemp(constants.PlanDirectory, "runner-")
	if err != nil {
		return "", "", err
	}
	metadata := inlineScriptMetadata(source)
	scripts[pythonRunnerModuleName+".py"] = pythonRunnerModule
	for name, script := range scripts {
		if strings.HasSuffix(name, ".py") && name != pythonRunnerModuleName+".py" && name != "worker.py" {
			script = metadata + script
		}
		if err := os.WriteFile(filepath.Join(directory, name), []byte(script), 0600); err != nil {
			_ = os.RemoveAll(directory)
			return "", "", err
		}
	}
	return directory, launcher, nil
}

// inlineScriptMetadata returns a script's inline metadata block, the `# /// script` lines that declare the Python
// and dependencies it runs with, or "" when it has none.
func inlineScriptMetadata(source []byte) string {
	var block strings.Builder
	inside := false
	scanner := bufio.NewScanner(bytes.NewReader(source))
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case !inside && strings.TrimRight(line, " ") == "# /// script":
			inside = true
		case inside && strings.TrimRight(line, " ") == "# ///":
			block.WriteString(line + "\n")
			return block.String()
		case inside && line != "#" && !strings.HasPrefix(line, "# "):
			return ""
		}
		if inside {
			block.WriteString(line + "\n")
		}
	}
	return ""
}

func readJSONFile(path string, value any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, value)
}

// lastLines keeps the last n lines of a command's diagnostic output.
func lastLines(output string, n int) string {
	lines := strings.Split(strings.TrimSpace(output), "\n")
	return strings.Join(lines[max(0, len(lines)-n):], "\n")
}
