package onboard

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRunnerCollectionSelectsOneInvocationAndForwardsDiscovery(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("Python 3 is required for the repository runner adapter")
	}
	root := t.TempDir()
	t.Chdir(root)
	writeFile(t, root, "scripts/run-tests", nativeCollectionRunner)
	writeFile(t, root, "worker-imports/ddtrace.dist-info/METADATA", "Metadata-Version: 2.1\nName: ddtrace\nVersion: 4.17.0\n")
	writeFile(t, root, "bin/pytest", "#!"+python+` 
import json,os,sys
assert "checks/first" not in sys.argv
with open("pytest-argv.json","w") as stream: json.dump(sys.argv[1:],stream)
with open(os.environ["DD_TEST_OPTIMIZATION_DISCOVERY_FILE"],"w") as stream:
    json.dump({"module":"checks","suite":"second.py","name":"test_case","suiteSourceFile":"checks/second.py"},stream)
`)
	require.NoError(t, os.Chmod("bin/pytest", 0755))
	writeFile(t, root, "bin/python", "#!/bin/sh\nexit 91\n")
	require.NoError(t, os.Chmod("bin/python", 0755))
	writeFile(t, root, "collection.py", pythonRunnerCollection)
	writeFile(t, root, "ddtest_runner_environment.py", pythonRunnerEnvironment)
	selection := map[string]any{"suite": "feature", "environment": "fixed", "invocation": 1, "argv": []string{"pytest", "-k", "selected case", "checks/second;touch", "$(touch body-substitution)", "literal{cmdargs}"}, "variables": map[string]string{"PYTHONPATH": "wrong-host-path", "DD_SERVICE": "job-service", "DD_ENV": "job-env", "DD_TAGS": "test.configuration.scope:job", "DD_GIT_BRANCH": "job-branch", "DD_GIT_COMMIT_SHA": "job-sha", "DD_GIT_REPOSITORY_URL": "https://job/repo"}, "runtime_file": "runtime.json", "interpreter": python}
	data, err := json.Marshal(selection)
	require.NoError(t, err)
	writeFile(t, root, "selection.json", string(data))
	t.Setenv("PATH", filepath.Join(root, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("DD_TEST_OPTIMIZATION_DISCOVERY_FILE", "tests.json")
	t.Setenv("DD_TEST_OPTIMIZATION_DISCOVERY_ENABLED", "1")
	output, err := exec.Command(python, "collection.py", "selection.json").CombinedOutput()
	require.NoError(t, err, string(output))
	data, err = os.ReadFile("invocation.json")
	require.NoError(t, err)
	var invocation struct {
		Environment, Run, Pythonpath, Plugins string
		Arguments                             []string
		Variables                             map[string]string
	}
	require.NoError(t, json.Unmarshal(data, &invocation))
	require.Equal(t, "fixed", invocation.Environment)
	require.Equal(t, "second", invocation.Run)
	require.Equal(t, "worker-imports", invocation.Pythonpath)
	require.Equal(t, "project_plugin", invocation.Plugins)
	require.Empty(t, invocation.Arguments)
	require.NoFileExists(t, "body-run")
	require.NoFileExists(t, "body-substitution")
	require.Equal(t, "suite-service", invocation.Variables["DD_SERVICE"])
	require.Equal(t, "run-env", invocation.Variables["DD_ENV"])
	require.Equal(t, "test.configuration.scope:run", invocation.Variables["DD_TAGS"])
	require.Equal(t, "run-branch", invocation.Variables["DD_GIT_BRANCH"])
	require.Equal(t, "run-sha", invocation.Variables["DD_GIT_COMMIT_SHA"])
	require.Equal(t, "https://suite/repo", invocation.Variables["DD_GIT_REPOSITORY_URL"])
	data, err = os.ReadFile("pytest-argv.json")
	require.NoError(t, err)
	var actualArgv []string
	require.NoError(t, json.Unmarshal(data, &actualArgv))
	require.Equal(t, []string{"-k", "selected case", "checks/second;touch", "$(touch body-substitution)", "literal{cmdargs}"}, actualArgv)
	data, err = os.ReadFile("runtime.json")
	require.NoError(t, err)
	var tags map[string]string
	require.NoError(t, json.Unmarshal(data, &tags))
	require.NotEmpty(t, tags["runtime.version"])
	require.NotEmpty(t, tags["os.platform"])
	require.FileExists(t, "tests.json")
}

func TestCollectCICommandDoesNotExecuteUnsupportedCommands(t *testing.T) {
	for _, argv := range [][]string{{"python", "script.py"}, {"pytest", "tests", "&&", "publish"}, {"pytest", "tests"}} {
		command := PythonCICommand{PythonCatalogCommand: PythonCatalogCommand{Argv: argv}, DiscoveryArgv: []string{"must-not-execute"}}
		err := CollectPythonCICommand(t.Context(), t.TempDir(), PythonCIJob{}, &command)
		require.Error(t, err)
		require.NotContains(t, err.Error(), "must-not-execute")
	}
}

const nativeCollectionRunner = `from dataclasses import dataclass
import json, os, shlex, subprocess
@dataclass(frozen=True)
class Run:
    command: str
    env: tuple
    @property
    def environment(self): return dict(self.env)
@dataclass(frozen=True)
class Environment:
    hash: str
    python: str
    direct_dependencies: tuple
    runs: tuple
class TestRunner:
    def __init__(self):
        self.in_ci=True
        self.suites={"feature":{"env":{"DD_SERVICE":"suite-service","DD_ENV":"suite-env","DD_TAGS":"test.configuration.scope:suite","DD_GIT_REPOSITORY_URL":"https://suite/repo","DD_GIT_BRANCH":"suite-branch","DD_GIT_COMMIT_SHA":"suite-sha","PYTHONPATH":"suite-imports","PYTEST_PLUGINS":"suite_plugin"}}}
        self.environments={"feature": [Environment("fixed","3.12",(),(
            Run("pytest checks/first", (("RUN","first"),)),
            Run("pytest {cmdargs} checks/second; touch body-run\n$(touch body-substitution)", (("RUN","second"),("PYTHONPATH","worker-imports"),("PYTEST_PLUGINS","project_plugin"),("DD_ENV","run-env"),("DD_TAGS","test.configuration.scope:run"),("DD_GIT_BRANCH","run-branch"),("DD_GIT_COMMIT_SHA","run-sha"))),
        ))]}
    def run_tests(self,environments,test_args):
        assert len(environments)==1 and len(environments[0].runs)==1
        environment=environments[0]
        run=environment.runs[0]
        # environment.runs[0].command
        effective=dict(os.environ,**run.environment)
        with open("invocation.json","w") as stream:
            json.dump({"environment":environment.hash,"run":effective["RUN"],"pythonpath":effective["PYTHONPATH"],"plugins":effective["PYTEST_PLUGINS"],"arguments":test_args,"variables":{key:effective.get(key) for key in ("DD_SERVICE","DD_ENV","DD_TAGS","DD_GIT_BRANCH","DD_GIT_COMMIT_SHA","DD_GIT_REPOSITORY_URL")}},stream)
        return subprocess.run(run.command.replace("{cmdargs}",shlex.join(test_args)),shell=True,env=effective).returncode==0
`

func TestNativeCatalogUsesSuiteAndRunEnvironments(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("Python 3 is required for the repository runner adapter")
	}
	root := t.TempDir()
	t.Chdir(root)
	writeFile(t, root, "scripts/run-tests", nativeCollectionRunner)
	writeFile(t, root, "catalog.py", pythonRunnerCatalog)
	writeFile(t, root, "ddtest_runner_environment.py", pythonRunnerEnvironment)
	jobs := []CICommandJob{{Name: "feature-job", Variables: map[string]string{"TEST_SUITE": "feature", "DD_SERVICE": "job-service", "DD_ENV": "job-env", "DD_TAGS": "test.configuration.scope:job", "DD_GIT_COMMIT_SHA": "job-sha", "DD_GIT_REPOSITORY_URL": "https://job/repo"}}}
	input, err := json.Marshal(jobs)
	require.NoError(t, err)
	command := exec.Command(python, "catalog.py")
	command.Stdin = bytes.NewReader(input)
	output, err := command.CombinedOutput()
	require.NoError(t, err, string(output))
	var metadata struct {
		Suites []struct {
			Venvs []struct {
				Invocations []ciInvocation `json:"invocations"`
			} `json:"venvs"`
		} `json:"suites"`
	}
	require.NoError(t, json.Unmarshal(output, &metadata))
	variables := metadata.Suites[0].Venvs[0].Invocations[1].VariablesByJob["feature-job"]
	require.Equal(t, "suite-service", variables["DD_SERVICE"])
	require.Equal(t, "run-env", variables["DD_ENV"])
	require.Equal(t, "test.configuration.scope:run", variables["DD_TAGS"])
	require.Equal(t, "run-sha", variables["DD_GIT_COMMIT_SHA"])
	require.Equal(t, "https://suite/repo", variables["DD_GIT_REPOSITORY_URL"])
}

func TestNativeLocalEnvironmentDoesNotInheritHostService(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("Python 3 is required for the repository runner adapter")
	}
	root := t.TempDir()
	t.Chdir(root)
	writeFile(t, root, "ddtest_runner_environment.py", pythonRunnerEnvironment)
	t.Setenv("DD_SERVICE", "host-service")
	t.Setenv("DD_ENV", "host-env")
	source := `from ddtest_runner_environment import invocation_environment
class Runner:
    in_ci=False
    suites={}
class Run:
    environment={}
assert invocation_environment(Runner(),"feature",Run(),{})["DD_SERVICE"]==""
assert invocation_environment(Runner(),"feature",Run(),{})["DD_ENV"]==""
Runner.in_ci=True
assert invocation_environment(Runner(),"feature",Run(),{})["DD_SERVICE"]=="host-service"
assert invocation_environment(Runner(),"feature",Run(),{})["DD_ENV"]=="host-env"
`
	output, err := exec.Command(python, "-c", source).CombinedOutput()
	require.NoError(t, err, string(output))
}

func TestCollectPythonCICommandChecksWorkerSDK(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("Python 3 is required")
	}
	for _, sdk := range []string{"4.14.0", "4.17.0"} {
		t.Run(sdk, func(t *testing.T) {
			root := t.TempDir()
			t.Chdir(root)
			writeFile(t, root, "scripts/run-tests", nativeCollectionRunner)
			writeFile(t, root, "scripts/uv-run-script", "#!/bin/sh\nexec "+python+" \"$@\"\n")
			require.NoError(t, os.Chmod("scripts/uv-run-script", 0755))
			writeFile(t, root, "worker-imports/ddtrace.dist-info/METADATA", "Metadata-Version: 2.1\nName: ddtrace\nVersion: "+sdk+"\n")
			writeFile(t, root, "worker-imports/pytest.py", `import json, os
with open(os.environ["DD_TEST_OPTIMIZATION_DISCOVERY_FILE"], "w") as stream:
    json.dump({"module":"checks","suite":"second.py","name":"test_case","suiteSourceFile":"checks/second.py"}, stream)
`)
			command := PythonCICommand{PythonCatalogCommand: PythonCatalogCommand{Argv: []string{python, "-m", "pytest", "checks/second.py"}}, RunnerSuite: "feature", RunnerInvocation: 1, EnvironmentHash: "fixed"}
			err := CollectPythonCICommand(t.Context(), root, PythonCIJob{}, &command)
			if sdk == "4.14.0" {
				require.ErrorContains(t, err, "full command discovery requires ddtrace >= 4.17.0")
				require.Empty(t, command.DiscoveredTests)
			} else {
				require.NoError(t, err)
				require.Len(t, command.DiscoveredTests, 1)
				require.NotContains(t, command.Configurations, "_ddtest.ddtrace_version")
			}
		})
	}
}
