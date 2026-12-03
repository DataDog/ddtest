package platform

import (
	"path/filepath"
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
