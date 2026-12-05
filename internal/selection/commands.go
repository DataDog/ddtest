package selection

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/DataDog/ddtest/internal/settings"
)

// CommandsSchemaVersion is the commands file format this ddtest reads.
const CommandsSchemaVersion = 1

// CommandsFile lists the test commands a caller, such as a pipeline generator or an orchestrator, runs in its CI
// jobs. A command uses the field names of an inventory's identity: it is the inventory before collection.
type CommandsFile struct {
	SchemaVersion int             `json:"schema_version"`
	Commands      []CallerCommand `json:"commands"`
}

// CallerCommand is one test command of a CI job, as the job runs it. Env holds the variables the job sets for the
// command, on top of ddtest's own environment. Runner names the repository runner environment the command runs its
// tests in, when the job runs them through the repository's own runner instead of calling the framework itself.
type CallerCommand struct {
	ID      string            `json:"id"`
	Job     string            `json:"job"`
	EnvHash string            `json:"env_hash"`
	Argv    []string          `json:"argv"`
	Cwd     string            `json:"cwd"`
	Env     map[string]string `json:"env"`
	Runner  *RunnerReference  `json:"runner,omitempty"`
}

// RunnerReference names one test invocation of a repository runner: an environment of one of its suites, as the
// runner lists them. Collection runs it inside that environment, which the runner prepares itself.
type RunnerReference struct {
	Suite       string `json:"suite"`
	Environment string `json:"environment"`
	// Invocation is the index of the environment's test command, when it runs more than one.
	Invocation *int `json:"invocation,omitempty"`
	// Args are the arguments the job passes through the runner to the test command.
	Args []string `json:"args,omitempty"`
}

// commandIDPattern keeps a command ID usable as a file name.
var commandIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

var variableNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// commandEnvironmentForbidden are variables a command's env may not set: Datadog keys, which collection never
// passes to repository code, and git values, which come from the checkout. Names compare without case, as Windows
// compares them.
func commandEnvironmentForbidden(name string) bool {
	name = strings.ToUpper(name)
	return name == "DD_API_KEY" || name == "DD_APP_KEY" || strings.HasPrefix(name, "DD_GIT_")
}

// ReadCommands reads and checks a commands file.
func ReadCommands(path string) ([]CallerCommand, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read commands: %w", err)
	}
	var file CommandsFile
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("decode commands %s: %w", path, err)
	}
	if file.SchemaVersion != CommandsSchemaVersion {
		return nil, fmt.Errorf("commands %s: unsupported schema_version %d; this ddtest reads %d", path, file.SchemaVersion, CommandsSchemaVersion)
	}
	if len(file.Commands) == 0 {
		return nil, fmt.Errorf("commands %s lists no commands", path)
	}
	seen := map[string]bool{}
	for i, command := range file.Commands {
		where := fmt.Sprintf("commands %s: command %d", path, i+1)
		if !commandIDPattern.MatchString(command.ID) {
			return nil, fmt.Errorf("%s: id %q must be letters, digits, '.', '_' or '-', starting with a letter or digit", where, command.ID)
		}
		where = fmt.Sprintf("commands %s: command %q", path, command.ID)
		// IDs name inventory files, so they compare without case, as case-insensitive filesystems compare names.
		if seen[strings.ToLower(command.ID)] {
			return nil, fmt.Errorf("%s is listed twice, ignoring case", where)
		}
		seen[strings.ToLower(command.ID)] = true
		if strings.TrimSpace(command.Job) == "" {
			return nil, fmt.Errorf("%s has no job", where)
		}
		if len(command.Argv) == 0 || command.Argv[0] == "" {
			return nil, fmt.Errorf("%s has no argv", where)
		}
		if command.Cwd == "" {
			file.Commands[i].Cwd = "."
		} else if !filepath.IsLocal(command.Cwd) && filepath.Clean(command.Cwd) != "." {
			return nil, fmt.Errorf("%s: cwd %q must be a path inside the repository", where, command.Cwd)
		}
		if runner := command.Runner; runner != nil {
			if strings.TrimSpace(runner.Suite) == "" || strings.TrimSpace(runner.Environment) == "" {
				return nil, fmt.Errorf("%s: runner needs a suite and an environment", where)
			}
			if runner.Invocation != nil && *runner.Invocation < 0 {
				return nil, fmt.Errorf("%s: runner invocation %d is no index", where, *runner.Invocation)
			}
		}
		for _, name := range slices.Sorted(maps.Keys(command.Env)) {
			if !variableNamePattern.MatchString(name) {
				return nil, fmt.Errorf("%s: env name %q is not a variable name", where, name)
			}
			if commandEnvironmentForbidden(name) {
				return nil, fmt.Errorf("%s: env may not set %s; collection never passes Datadog keys to repository code, and git values come from the checkout", where, name)
			}
		}
	}
	return file.Commands, nil
}

// withCommandEnvironment runs fn with env applied to the process environment, as the command's job sets it, and
// with settings read again, so collection, its probes and the inventory's identity see the command's values. It
// restores the process environment and settings afterwards.
func withCommandEnvironment(env map[string]string, fn func() error) error {
	if len(env) == 0 {
		return fn()
	}
	previous := map[string]*string{}
	for name, value := range env {
		if old, exists := os.LookupEnv(name); exists {
			previous[name] = &old
		} else {
			previous[name] = nil
		}
		_ = os.Setenv(name, value)
	}
	settings.Init()
	defer func() {
		for name, value := range previous {
			if value == nil {
				_ = os.Unsetenv(name)
			} else {
				_ = os.Setenv(name, *value)
			}
		}
		settings.Init()
	}()
	return fn()
}

// withExactEnvironment runs fn with the process environment's names set to values, and unset where values has
// none, and with settings read again. It restores the process environment and settings afterwards.
func withExactEnvironment(names []string, values map[string]string, fn func()) {
	previous := map[string]*string{}
	for _, name := range names {
		if old, exists := os.LookupEnv(name); exists {
			previous[name] = &old
		} else {
			previous[name] = nil
		}
		if value, exists := values[name]; exists {
			_ = os.Setenv(name, value)
		} else {
			_ = os.Unsetenv(name)
		}
	}
	settings.Init()
	defer func() {
		for name, value := range previous {
			if value == nil {
				_ = os.Unsetenv(name)
			} else {
				_ = os.Setenv(name, *value)
			}
		}
		settings.Init()
	}()
	fn()
}

// overlayEnviron is environ with env's values in place of its own.
func overlayEnviron(environ []string, env map[string]string) []string {
	if len(env) == 0 {
		return environ
	}
	result := make([]string, 0, len(environ)+len(env))
	for _, entry := range environ {
		name, _, _ := strings.Cut(entry, "=")
		if _, overridden := env[name]; !overridden {
			result = append(result, entry)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(env)) {
		result = append(result, name+"="+env[name])
	}
	return result
}
