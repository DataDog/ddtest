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
	if (base == "uv" || base == "poetry") && len(words) > 2 && words[1] == "run" {
		for i := 2; i < len(words); i++ {
			arg := words[i]
			if args, ok := PythonRunnerArguments(words[i:], runner); ok {
				return args, true
			}
			option, _, assigned := strings.Cut(arg, "=")
			switch option {
			case "--no-sync", "--locked", "--frozen", "--offline", "--active", "--no-python-downloads", "--no-default-groups", "--all-groups", "--no-dev", "--only-dev", "--all-extras", "--":
			case "--project", "--directory", "--package", "--python", "-p", "--group", "--no-group", "--only-group", "--extra", "--no-extra":
				if !assigned {
					i++
				}
			default:
				return nil, false
			}
		}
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
	if (base == "uv" || base == "poetry") && len(args) >= 2 && args[0] == "run" {
		prefix := []string{"run"}
		for i := 1; i < len(args); i++ {
			arg := args[i]
			if arg == "--" {
				prefix = append(prefix, arg)
				continue
			}
			if IsPythonExecutable(arg) || strings.TrimSuffix(filepath.Base(arg), ".exe") == "pytest" {
				// Inside the launcher's environment, its pytest runs that environment's python.
				interpreter, interpreterArgs, err := "python"+filepath.Ext(arg), []string(nil), error(nil)
				if strings.TrimSuffix(filepath.Base(arg), ".exe") != "pytest" {
					interpreter, interpreterArgs, err = PythonProbeCommand(arg, args[i+1:])
				}
				if base == "uv" && !slices.Contains(prefix, "--no-sync") {
					prefix = append([]string{"run", "--no-sync"}, prefix[1:]...)
				}
				return command, append(append(prefix, interpreter), interpreterArgs...), err
			}
			if base != "uv" {
				break
			}
			option, _, hasValue := strings.Cut(arg, "=")
			switch option {
			case "--no-sync", "--locked", "--frozen", "--offline", "--active", "--no-python-downloads", "--no-default-groups", "--all-groups", "--no-dev", "--only-dev", "--all-extras":
				prefix = append(prefix, arg)
			case "--project", "--directory", "--package", "--python", "-p", "--group", "--no-group", "--only-group", "--extra", "--no-extra":
				prefix = append(prefix, arg)
				if !hasValue && i+1 < len(args) {
					i++
					prefix = append(prefix, args[i])
				}
			default:
				return "", nil, fmt.Errorf("cannot inspect uv option %q; run ddtest inside the selected uv environment", arg)
			}
		}
	}
	return "", nil, fmt.Errorf("cannot identify a Python interpreter in %q", command)
}

// UVSyncCheckArguments returns the arguments of `uv sync --check --inexact` with the environment options of a
// command that runs Python through `uv run`. The check reports, without changing anything, whether `uv run` would
// install or change packages before it runs Python; like `uv run`, it leaves extra packages in place. ok is false
// when the command doesn't run Python through `uv run`, runs it with --no-sync, or has options ddtest can't follow.
func UVSyncCheckArguments(command string, args []string) ([]string, bool) {
	if strings.TrimSuffix(filepath.Base(command), ".exe") != "uv" || len(args) < 2 || args[0] != "run" {
		return nil, false
	}
	check := []string{"sync", "--check", "--inexact"}
	for i := 1; i < len(args); i++ {
		arg := args[i]
		if IsPythonExecutable(arg) || strings.TrimSuffix(filepath.Base(arg), ".exe") == "pytest" {
			return check, true
		}
		option, _, hasValue := strings.Cut(arg, "=")
		switch option {
		case "--":
		case "--no-sync":
			return nil, false
		case "--locked", "--frozen", "--offline", "--active", "--no-python-downloads", "--no-default-groups", "--all-groups", "--no-dev", "--only-dev", "--all-extras":
			check = append(check, arg)
		case "--project", "--directory", "--package", "--python", "-p", "--group", "--no-group", "--only-group", "--extra", "--no-extra":
			check = append(check, arg)
			if !hasValue && i+1 < len(args) {
				i++
				check = append(check, args[i])
			}
		default:
			return nil, false
		}
	}
	return nil, false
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
