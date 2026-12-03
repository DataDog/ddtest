package testdrive

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/DataDog/ddtest/internal/platform"
)

func pythonEnvironmentInfo(ctx context.Context, command string, args []string, source string, env map[string]string, timeout time.Duration) (environmentInfo, *reportCard) {
	info := environmentInfo{Source: source, Runtime: "Python"}
	probeCommand, prefix, err := platform.PythonProbeCommand(command, args)
	advice := "Activate the environment used to run your tests, or pass --command with its Python interpreter and pytest arguments. Install the project's test dependencies in that environment, then rerun testdrive."
	if err != nil {
		return info, environmentFinding("python-environment-unresolved", "Cannot inspect the selected Python environment", err.Error(), advice+" For wrappers, run ddtest inside the wrapper, for example: uv run --no-sync ddtest testdrive.")
	}
	if strings.TrimSuffix(filepath.Base(command), ".exe") == "uv" {
		advice = "Prepare the project's uv environment with its test dependencies, including pytest, then rerun testdrive. Select the same dependency groups or extras as CI when preparing it. Testdrive uses --no-sync for environment checks and does not install project dependencies."
		if _, err := exec.LookPath(command); err != nil {
			return info, environmentFinding("uv-not-found", "uv is not available", err.Error(), "Install uv and prepare the project's test environment, or pass --command with an existing test environment's Python interpreter and pytest arguments.")
		}
	}
	if strings.TrimSuffix(filepath.Base(command), ".exe") == "poetry" {
		env, err = pythonPoetryEnvironment(ctx, command, "", env, timeout)
		if err != nil {
			return info, environmentFinding("python-environment-unresolved", "Cannot inspect the selected Poetry environment", err.Error(), advice)
		}
		if selected := env["VIRTUAL_ENV"]; selected != "" {
			// Probe the resolved interpreter directly: Poetry can prefer its
			// original project-cache entry over an activated environment.
			for i, arg := range prefix {
				if platform.IsPythonExecutable(arg) {
					probeCommand, prefix = arg, prefix[i+1:]
					if filepath.Base(arg) == arg {
						candidate := filepath.Join(filepath.Dir(platform.PythonEnvironmentExecutable(selected)), arg)
						if _, err := os.Stat(candidate); err == nil {
							probeCommand = candidate
						}
					}
					break
				}
			}
		}
	}
	var result struct {
		Executable string
		Version    string
		Pytest     bool
		Error      string
	}
	err = probeEnvironment(ctx, probeCommand, append(prefix, "-c", pythonEnvironmentProbe), env, &result, timeout)
	if err != nil {
		return info, environmentFinding("python-environment-unresolved", "Cannot inspect the selected Python environment", err.Error(), advice)
	}
	info.Executable, info.Version = result.Executable, result.Version
	if !result.Pytest {
		return info, environmentFinding("pytest-unavailable", "pytest is unavailable in the selected Python environment", info.Executable+": "+result.Error+". Tests were not run.", advice)
	}
	return info, nil
}

const pythonEnvironmentProbe = `import json, pathlib, platform, sys
result = {"executable": sys.executable, "version": platform.python_version(), "pytest": False}
try:
    import pytest
    result["pytest"] = True
except Exception as error:
    result["error"] = str(error)
pathlib.Path(sys.argv[1]).write_text(json.dumps(result))
`

func pythonEnvironment(path string) map[string]string {
	env := map[string]string{}
	if path != "" {
		env["PYTHONPATH"] = path
		if existing := os.Getenv("PYTHONPATH"); existing != "" {
			env["PYTHONPATH"] += string(os.PathListSeparator) + existing
		}
	}
	env["PYTEST_ADDOPTS"] = strings.TrimSpace("--ddtrace " + os.Getenv("PYTEST_ADDOPTS"))

	return env
}
