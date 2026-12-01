package onboard

import (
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
	writeFile(t, root, "scripts/run-tests", `from dataclasses import dataclass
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
        self.environments={"feature": [Environment("fixed","3.12",(),(
            Run("pytest checks/first", (("RUN","first"),)),
            Run("pytest {cmdargs} checks/second", (("RUN","second"),("PYTHONPATH","worker-imports"),("PYTEST_PLUGINS","project_plugin"))),
        ))]}
    def run_tests(self,environments,test_args):
        assert len(environments)==1 and len(environments[0].runs)==1
        environment=environments[0]
        run=environment.runs[0]
        # environment.runs[0].command
        effective=dict(os.environ,**run.environment)
        with open("invocation.json","w") as stream:
            json.dump({"environment":environment.hash,"run":effective["RUN"],"pythonpath":effective["PYTHONPATH"],"plugins":effective["PYTEST_PLUGINS"],"arguments":test_args},stream)
        return subprocess.run(run.command.replace("{cmdargs}",shlex.join(test_args)),shell=True,env=effective).returncode==0
`)
	writeFile(t, root, "bin/pytest", "#!"+python+` 
import json,os,sys
assert "checks/first" not in sys.argv
with open(os.environ["DD_TEST_OPTIMIZATION_DISCOVERY_FILE"],"w") as stream:
    json.dump({"module":"checks","suite":"second.py","name":"test_case","suiteSourceFile":"checks/second.py"},stream)
`)
	require.NoError(t, os.Chmod("bin/pytest", 0755))
	writeFile(t, root, "bin/python", "#!/bin/sh\nexit 91\n")
	require.NoError(t, os.Chmod("bin/python", 0755))
	writeFile(t, root, "collection.py", pythonRunnerCollection)
	selection := map[string]any{"suite": "feature", "environment": "fixed", "invocation": 1, "arguments": []string{"-k", "selected case"}, "variables": map[string]string{"PYTHONPATH": "wrong-host-path"}, "runtime_file": "runtime.json", "interpreter": python}
	data, err := json.Marshal(selection)
	require.NoError(t, err)
	writeFile(t, root, "selection.json", string(data))
	t.Setenv("PATH", filepath.Join(root, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("DD_TEST_OPTIMIZATION_DISCOVERY_FILE", "tests.json")
	t.Setenv("DD_TEST_OPTIMIZATION_DISCOVERY_ENABLED", "1")
	t.Setenv("DD_TEST_OPTIMIZATION_DISCOVERY_PYTHONPATH", "collection-guard")
	output, err := exec.Command(python, "collection.py", "selection.json").CombinedOutput()
	require.NoError(t, err, string(output))
	data, err = os.ReadFile("invocation.json")
	require.NoError(t, err)
	var invocation struct {
		Environment, Run, Pythonpath, Plugins string
		Arguments                             []string
	}
	require.NoError(t, json.Unmarshal(data, &invocation))
	require.Equal(t, "fixed", invocation.Environment)
	require.Equal(t, "second", invocation.Run)
	require.Equal(t, "collection-guard"+string(os.PathListSeparator)+"worker-imports", invocation.Pythonpath)
	require.Equal(t, "ddtest_pytest_discovery_guard,project_plugin", invocation.Plugins)
	require.Equal(t, []string{"-k", "selected case"}, invocation.Arguments)
	data, err = os.ReadFile("runtime.json")
	require.NoError(t, err)
	var tags map[string]string
	require.NoError(t, json.Unmarshal(data, &tags))
	require.NotEmpty(t, tags["runtime.version"])
	require.NotEmpty(t, tags["os.platform"])
	require.FileExists(t, "tests.json")
}

func TestCollectCICommandDoesNotExecuteUnsupportedCommands(t *testing.T) {
	for _, argv := range [][]string{{"python", "script.py"}, {"pytest", "tests", "&&", "publish"}} {
		command := PythonCICommand{PythonCatalogCommand: PythonCatalogCommand{Argv: argv}, DiscoveryArgv: []string{"must-not-execute"}}
		err := CollectPythonCICommand(t.Context(), t.TempDir(), PythonCIJob{}, &command)
		require.Error(t, err)
		require.NotContains(t, err.Error(), "must-not-execute")
	}
}
