package platform

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// PythonModule identifies -m among interpreter options, returning the index
// of the argument holding it and the module followed by its arguments.
// Attached -mmodule and clustered flags (-Im, -IBum) are normalized. Parsing
// stops at a script, -c, stdin or --; later -m belongs to that target.
// Unknown interpreter options remain unresolved rather than being skipped.
func PythonModule(args []string) (int, []string) {
	index, _, module := pythonModuleOptions(args)
	return index, module
}

// PythonInterpreterOptions are the interpreter options before -m, one flag
// per word as Python reads them: -IBu becomes -I -B -u and -Werror becomes
// -W error. ok is false without a module.
func PythonInterpreterOptions(args []string) (options []string, ok bool) {
	index, options, _ := pythonModuleOptions(args)
	return options, index >= 0
}

// pythonFlags are the interpreter's options without a value.
const pythonFlags = "bBdEiIOPqRsSuvx"

func pythonModuleOptions(args []string) (int, []string, []string) {
	options := []string{}
	for i := 0; i < len(args); i++ {
		at, arg := i, args[i]
		if arg == "--check-hash-based-pycs" {
			if i+1 >= len(args) {
				return -1, nil, nil
			}
			options = append(options, arg, args[i+1])
			i++
			continue
		}
		if len(arg) < 2 || arg[0] != '-' || arg[1] == '-' {
			return -1, nil, nil
		}
		// A cluster of flags ends at the first option that takes a value,
		// which is the rest of the word or the next argument.
		for j := 1; j < len(arg); j++ {
			flag := arg[j]
			if strings.IndexByte(pythonFlags, flag) >= 0 {
				options = append(options, "-"+string(flag))
				continue
			}
			if flag != 'm' && flag != 'W' && flag != 'X' {
				return -1, nil, nil
			}
			value, rest := arg[j+1:], args[i+1:]
			if value == "" {
				if len(rest) == 0 {
					return -1, nil, nil
				}
				value, rest = rest[0], rest[1:]
				i++
			}
			if flag == 'm' {
				return at, options, append([]string{value}, rest...)
			}
			options = append(options, "-"+string(flag), value)
			break
		}
	}
	return -1, nil, nil
}

// launcherRun is a command that runs another command through `uv run` or `poetry run`: the launcher, its
// environment options before the command it runs, and that command.
type launcherRun struct {
	launcher string
	// options are the launcher's environment options in order, each with its value, as the command gives them.
	options []string
	// separated reports whether "--" separates the options from the command.
	separated bool
	command   []string
}

// noSync reports whether the launcher runs the command without syncing its environment first.
func (run launcherRun) noSync() bool {
	return slices.Contains(run.options, "--no-sync")
}

// uvRunFlags are the `uv run` options without a value that ddtest follows; uvRunValueOptions take one.
var (
	uvRunFlags = []string{"--no-sync", "--locked", "--frozen", "--offline", "--active", "--no-python-downloads",
		"--no-default-groups", "--all-groups", "--no-dev", "--only-dev", "--all-extras"}
	uvRunValueOptions = []string{"--project", "--directory", "--package", "--python", "-p", "--group", "--no-group",
		"--only-group", "--extra", "--no-extra"}
)

// parseLauncherRun reads words as a command that runs another one through `uv run` or `poetry run`, with the
// environment options ddtest knows. ok is false when words don't run a launcher. An option ddtest doesn't know is
// an error, since it can select another environment.
func parseLauncherRun(words []string) (run launcherRun, ok bool, err error) {
	if len(words) < 3 || words[1] != "run" {
		return launcherRun{}, false, nil
	}
	run.launcher = strings.TrimSuffix(filepath.Base(strings.ReplaceAll(words[0], `\`, "/")), ".exe")
	if run.launcher != "uv" && run.launcher != "poetry" {
		return launcherRun{}, false, nil
	}
	for i := 2; i < len(words); i++ {
		arg := words[i]
		if arg == "--" {
			run.separated = true
			run.command = words[i+1:]
			return run, true, nil
		}
		option, _, hasValue := strings.Cut(arg, "=")
		switch {
		case !strings.HasPrefix(arg, "-"):
			run.command = words[i:]
			return run, true, nil
		case slices.Contains(uvRunFlags, option):
			run.options = append(run.options, arg)
		case slices.Contains(uvRunValueOptions, option):
			run.options = append(run.options, arg)
			if !hasValue && i+1 < len(words) {
				i++
				run.options = append(run.options, words[i])
			}
		default:
			return launcherRun{}, true, fmt.Errorf("cannot inspect %s option %q; run ddtest inside the selected %s environment", run.launcher, arg, run.launcher)
		}
	}
	return run, true, nil
}

// runsPython reports whether a command word is a Python interpreter or a pytest entry point, which inside a
// launcher's environment runs that environment's Python.
func runsPython(word string) bool {
	return IsPythonExecutable(word) || strings.TrimSuffix(filepath.Base(word), ".exe") == "pytest"
}

// PythonRunnerArguments returns the arguments a command passes to runner when it runs it directly, as
// `python -m runner`, or through `uv run` or `poetry run` with their known options. ok is false otherwise.
func PythonRunnerArguments(words []string, runner string) ([]string, bool) {
	if len(words) == 0 {
		return nil, false
	}
	base := strings.TrimSuffix(filepath.Base(strings.ReplaceAll(words[0], `\`, "/")), ".exe")
	if base == runner {
		return words[1:], true
	}
	if IsPythonExecutable(words[0]) {
		index, module := PythonModule(words[1:])
		if index >= 0 && module[0] == runner {
			return module[1:], true
		}
		return nil, false
	}
	if run, ok, err := parseLauncherRun(words); ok && err == nil {
		return PythonRunnerArguments(run.command, runner)
	}
	return nil, false
}

// PythonProbeCommand returns the Python a command runs and the arguments that select it: the interpreter's own
// options, or the prefix that runs Python through `uv run` or `poetry run`. A pytest entry point resolves to the
// Python next to it.
//
// Recognize the supported runner forms without guessing through shell commands
// or arbitrary wrappers. Keep uv's environment selectors on every probe.
func PythonProbeCommand(command string, args []string) (string, []string, error) {
	base := strings.TrimSuffix(filepath.Base(command), ".exe")
	if IsPythonExecutable(command) {
		if options, ok := PythonInterpreterOptions(args); ok {
			return command, options, nil
		}
		return command, nil, nil
	}
	if base == "pytest" {
		interpreter, err := pytestEntryPointPython(command)
		return interpreter, nil, err
	}
	run, ok, err := parseLauncherRun(append([]string{command}, args...))
	if err != nil {
		return "", nil, err
	}
	if !ok || len(run.command) == 0 || (run.launcher == "poetry" && len(run.options) > 0) {
		return "", nil, fmt.Errorf("cannot identify a Python interpreter in %q", command)
	}
	arg := run.command[0]
	if !runsPython(arg) {
		return "", nil, fmt.Errorf("cannot identify the Python %s runs in %q", run.launcher, arg)
	}
	// Inside the launcher's environment, its pytest runs that environment's python.
	interpreter, interpreterArgs := "python"+filepath.Ext(arg), []string(nil)
	if strings.TrimSuffix(filepath.Base(arg), ".exe") != "pytest" {
		interpreter, interpreterArgs, err = PythonProbeCommand(arg, run.command[1:])
	}
	prefix := []string{"run"}
	if run.launcher == "uv" && !run.noSync() {
		prefix = append(prefix, "--no-sync")
	}
	prefix = append(prefix, run.options...)
	if run.separated {
		prefix = append(prefix, "--")
	}
	return command, append(append(prefix, interpreter), interpreterArgs...), err
}

// UVSyncCheckArguments returns the arguments of `uv sync --check --inexact` with the environment options of a
// command that runs Python through `uv run`. The check reports, without changing anything, whether `uv run` would
// install or change packages before it runs Python; like `uv run`, it leaves extra packages in place. ok is false
// when the command doesn't run Python through `uv run`, runs it with --no-sync, or has options ddtest can't follow.
func UVSyncCheckArguments(command string, args []string) ([]string, bool) {
	run, ok, err := parseLauncherRun(append([]string{command}, args...))
	if !ok || err != nil || run.launcher != "uv" || run.noSync() || len(run.command) == 0 || !runsPython(run.command[0]) {
		return nil, false
	}
	return append([]string{"sync", "--check", "--inexact"}, run.options...), true
}

// pytestEntryPointPython returns the Python a pytest entry point runs. On Windows the launcher is an executable next
// to its environment's python.exe. Elsewhere the script names its interpreter on its #! line, which can differ from
// the Python next to it, for example when the entry point links to another environment's pytest.
func pytestEntryPointPython(command string) (string, error) {
	path := command
	if resolved, err := exec.LookPath(command); err == nil {
		path = resolved
	}
	if strings.EqualFold(filepath.Ext(path), ".exe") {
		return filepath.Join(filepath.Dir(path), "python"+filepath.Ext(path)), nil
	}
	target, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("cannot read pytest entry point %q: %w", command, err)
	}
	interpreter, ok := scriptInterpreter(target)
	if !ok || !IsPythonExecutable(interpreter) {
		return "", fmt.Errorf("cannot identify the Python that pytest entry point %q runs", command)
	}
	return interpreter, nil
}

// scriptInterpreter reads the interpreter a script names on its #! line. It follows `/usr/bin/env python3` and the
// `/bin/sh` wrapper pip writes when the interpreter path is too long for a #! line.
func scriptInterpreter(path string) (string, bool) {
	file, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer func() { _ = file.Close() }()
	header := make([]byte, 4096)
	n, _ := io.ReadFull(file, header)
	lines := strings.SplitN(string(header[:n]), "\n", 4)
	shebang, ok := strings.CutPrefix(strings.TrimSpace(lines[0]), "#!")
	if !ok {
		return "", false
	}
	fields := strings.Fields(shebang)
	if len(fields) == 0 {
		return "", false
	}
	if filepath.Base(fields[0]) == "env" {
		for _, field := range fields[1:] {
			if !strings.HasPrefix(field, "-") {
				return field, true
			}
		}
		return "", false
	}
	if filepath.Base(fields[0]) == "sh" && len(lines) > 1 {
		if quoted, found := strings.CutPrefix(strings.TrimSpace(lines[1]), `'''exec' "`); found {
			interpreter, _, closed := strings.Cut(quoted, "\"")
			return interpreter, closed
		}
		return "", false
	}
	return fields[0], true
}
