package platform

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/spf13/viper"

	"github.com/DataDog/ddtest/internal/settings"
	"github.com/stretchr/testify/require"
)

func TestPythonInheritedTestSkippingLevel(t *testing.T) {
	for _, fallback := range []settings.TestSkippingLevel{settings.TestSkippingLevelTest, settings.TestSkippingLevelSuite} {
		t.Run(fallback.String(), func(t *testing.T) {
			python := &Python{testSkippingLevel: fallback}
			for _, tc := range []struct {
				name, value string
				unset       bool
				want        settings.TestSkippingLevel
			}{
				{name: "unset", unset: true, want: fallback},
				{name: "true", value: "true", want: settings.TestSkippingLevelSuite},
				{name: "mixed case", value: "TrUe", want: settings.TestSkippingLevelSuite},
				{name: "one", value: "1", want: settings.TestSkippingLevelSuite},
				{name: "false", value: "false", want: settings.TestSkippingLevelTest},
				{name: "zero", value: "0", want: settings.TestSkippingLevelTest},
				{name: "empty", want: settings.TestSkippingLevelTest},
				{name: "invalid", value: "invalid", want: settings.TestSkippingLevelTest},
			} {
				t.Run(tc.name, func(t *testing.T) {
					t.Setenv("_DD_CIVISIBILITY_ITR_SUITE_MODE", tc.value)
					if tc.unset {
						require.NoError(t, os.Unsetenv("_DD_CIVISIBILITY_ITR_SUITE_MODE"))
					}
					require.Equal(t, tc.want, python.InheritedTestSkippingLevel())
					require.Equal(t, fallback, python.TestSkippingLevel())
				})
			}
		})
	}
}

func TestPythonCommandEnvironmentName(t *testing.T) {
	for _, tc := range []struct {
		name, environment, override, want string
		unset                             bool
	}{
		{name: "default", unset: true, want: "none"},
		{name: "configured", environment: "ci", unset: true, want: "ci"},
		{name: "override", environment: "ci", override: "worker-ci", want: "worker-ci"},
		{name: "empty override", environment: "ci", want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DD_ENV", tc.environment)
			t.Setenv("_CI_DD_ENV", tc.override)
			if tc.unset {
				require.NoError(t, os.Unsetenv("_CI_DD_ENV"))
			}
			require.Equal(t, tc.want, NewPython().CommandEnvironmentName())
		})
	}
}

func TestPythonCommandConfigurationsUsesSelectedInterpreter(t *testing.T) {
	viper.Reset()
	settings.Init()
	t.Cleanup(func() { viper.Reset(); settings.Init() })
	t.Chdir(t.TempDir())
	python := &Python{executor: &mockCommandExecutor{onCombinedOutput: func(name string, args []string, _ map[string]string) {
		require.Equal(t, "worker/python", name)
		require.NoError(t, os.WriteFile(args[len(args)-1], []byte(`{"runtime.name":"CPython","runtime.version":"3.13.4","os.platform":"Linux","os.architecture":"x86_64","os.version":"worker"}`), 0644))
	}}}
	t.Setenv("DD_TAGS", "test.configuration.variant:worker")
	tags, err := python.CommandConfigurations(t.Context(), []string{"worker/python", "-m", "pytest"})
	require.NoError(t, err)
	require.Equal(t, "3.13.4", tags["runtime.version"])
	require.Equal(t, "worker", tags["test.configuration.variant"])
	viper.Set("runtime_tags", `{"runtime.name":"CPython"}`)
	settings.Init()
	_, err = python.CommandConfigurations(t.Context(), []string{"worker/python", "-m", "pytest"})
	require.ErrorContains(t, err, "missing runtime.version")
}

func TestPythonCommandConfigurationsRequiresTagsForEntryPoint(t *testing.T) {
	viper.Reset()
	settings.Init()
	t.Cleanup(func() { viper.Reset(); settings.Init() })
	for _, argv := range [][]string{{"tox", "-e", "py312"}, {"uv", "run", "--with", "pytest", "pytest"}, {}} {
		_, err := NewPython().CommandConfigurations(t.Context(), argv)
		require.ErrorContains(t, err, "--runtime-tags", argv)
	}
}

func TestPythonCommandConfigurationsProbesTheCommandsPython(t *testing.T) {
	viper.Reset()
	settings.Init()
	t.Cleanup(func() { viper.Reset(); settings.Init() })
	t.Chdir(t.TempDir())
	writeScript := func(path, contents string) {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0755))
		require.NoError(t, os.WriteFile(path, []byte(contents), 0755))
	}
	writeScript(".venv/bin/pytest", "#!/work/.venv/bin/python3.12\nimport pytest\n")
	// A shared bin directory can link to another environment's pytest, which runs that environment's Python.
	writeScript("other/bin/pytest", "#!/opt/other/bin/python3.13\nimport pytest\n")
	require.NoError(t, os.MkdirAll("shared/bin", 0755))
	require.NoError(t, os.Symlink(filepath.Join("..", "..", "other", "bin", "pytest"), "shared/bin/pytest"))
	writeScript("env/bin/pytest", "#!/usr/bin/env python3\nimport pytest\n")
	writeScript("long/bin/pytest", "#!/bin/sh\n'''exec' \"/very/long/path/bin/python3.12\" \"$0\" \"$@\"\n' '''\nimport pytest\n")
	for _, scenario := range []struct {
		argv        []string
		interpreter string
		prefix      []string
	}{
		{[]string{".venv/bin/pytest", "tests"}, "/work/.venv/bin/python3.12", nil},
		{[]string{"shared/bin/pytest"}, "/opt/other/bin/python3.13", nil},
		{[]string{"env/bin/pytest"}, "python3", nil},
		{[]string{"long/bin/pytest"}, "/very/long/path/bin/python3.12", nil},
		{[]string{"uv", "run", "pytest", "tests"}, "uv", []string{"run", "--no-sync", "python"}},
		{[]string{"uv", "run", "--python", "3.13", "pytest"}, "uv", []string{"run", "--no-sync", "--python", "3.13", "python"}},
		{[]string{"poetry", "run", "pytest"}, "poetry", []string{"run", "python"}},
		{[]string{"python3.12", "-m", "pytest"}, "python3.12", nil},
	} {
		python := &Python{executor: &mockCommandExecutor{onCombinedOutput: func(name string, args []string, _ map[string]string) {
			require.Equal(t, scenario.interpreter, name)
			if scenario.prefix == nil {
				require.Empty(t, args[:len(args)-3])
			} else {
				require.Equal(t, scenario.prefix, args[:len(args)-3])
			}
			require.NoError(t, os.WriteFile(args[len(args)-1], []byte(`{"runtime.name":"CPython","runtime.version":"3.12.9","os.platform":"Linux","os.architecture":"x86_64","os.version":"worker"}`), 0644))
		}}}
		tags, err := python.CommandConfigurations(t.Context(), scenario.argv)
		require.NoError(t, err, scenario.argv)
		require.Equal(t, "3.12.9", tags["runtime.version"])
	}
	writeScript("unknown/bin/pytest", "#!/bin/sh\nexec something-else \"$@\"\n")
	for _, argv := range [][]string{{"missing/bin/pytest"}, {"unknown/bin/pytest"}} {
		_, err := NewPython().CommandConfigurations(t.Context(), argv)
		require.ErrorContains(t, err, "--runtime-tags", argv)
	}
}

func TestPythonCommandConfigurationsChecksRuntimeTagsAgainstTheCommandsPython(t *testing.T) {
	viper.Reset()
	viper.Set("runtime_tags", `{"runtime.name":"CPython","runtime.version":"3.12.9","os.platform":"Linux","os.architecture":"x86_64","os.version":"worker"}`)
	settings.Init()
	t.Cleanup(func() { viper.Reset(); settings.Init() })
	t.Chdir(t.TempDir())
	for collecting, wantErr := range map[string]bool{"3.12.4": false, "3.13.1": true} {
		python := &Python{executor: &mockCommandExecutor{onCombinedOutput: func(name string, args []string, _ map[string]string) {
			require.Equal(t, "worker/python", name)
			require.NoError(t, os.WriteFile(args[len(args)-1], []byte(`{"runtime.name":"CPython","runtime.version":"`+collecting+`","os.platform":"Linux","os.architecture":"x86_64","os.version":"host"}`), 0644))
		}}}
		tags, err := python.CommandConfigurations(t.Context(), []string{"worker/python", "-m", "pytest"})
		if wantErr {
			require.ErrorContains(t, err, "but the command collects with Python 3.13.1")
			continue
		}
		require.NoError(t, err)
		require.Equal(t, "3.12.9", tags["runtime.version"])
		require.Equal(t, "worker", tags["os.version"])
	}
	_, err := NewPython().CommandConfigurations(t.Context(), []string{"tox", "-e", "py312"})
	require.NoError(t, err, "a launcher that names no Python cannot be probed, so its runtime tags are used as given")
}

func TestPythonFrameworkArguments(t *testing.T) {
	python := NewPython()
	for _, argv := range [][]string{
		{"pytest", "tests"}, {"python", "-m", "pytest"}, {"python3.12", "-I", "-m", "pytest"}, {".venv/bin/pytest"},
		{".venv/bin/pytest", "--config-file=alternate.ini"}, {`C:\worker\pytest.exe`, "tests"}, {"python3.12", "-mpytest", "tests"},
		{"worker/python3.12", "-m", "pytest"}, {"python3.14t", "-m", "pytest"}, {`C:\worker\python.exe`, "-m", "pytest"},
		{"uv", "run", "pytest", "tests"}, {"uv", "run", "--no-sync", "python", "-m", "pytest"}, {"poetry", "run", "pytest"},
	} {
		_, ok := python.FrameworkArguments("pytest", argv)
		require.True(t, ok, argv)
	}
	for _, argv := range [][]string{
		{"uv", "run"}, {"uv", "run", "tox"}, {"poetry", "install"}, {"tox", "-e", "py312"}, {}, nil, {""},
		{"python", "tests/smoke_test.py"}, {"python", "helper.py", "pytest"}, {"bash", "-c", "pytest"},
		{"python-helper", "-m", "pytest"}, {"python3..12", "-m", "pytest"}, {"python.py", "-m", "pytest"}, {"python", "-m", "other_module"},
	} {
		_, ok := python.FrameworkArguments("pytest", argv)
		require.False(t, ok, argv)
	}
}

func TestPythonModuleNormalizesClusteredInterpreterFlags(t *testing.T) {
	for _, tc := range []struct {
		args, options []string
	}{
		{[]string{"-Im", "pytest"}, []string{"-I"}},
		{[]string{"-IBu", "-m", "pytest"}, []string{"-I", "-B", "-u"}},
		{[]string{"-X", "dev", "-Werror", "-mpytest"}, []string{"-X", "dev", "-W", "error"}},
		{[]string{"-bW", "ignore", "-Ximporttime", "-Em", "pytest"}, []string{"-b", "-W", "ignore", "-X", "importtime", "-E"}},
	} {
		options, ok := PythonInterpreterOptions(tc.args)
		require.True(t, ok, "%v", tc.args)
		require.Equal(t, tc.options, options, "%v", tc.args)
		_, module := PythonModule(tc.args)
		require.Equal(t, "pytest", module[0], "%v", tc.args)
	}
}

func TestPythonProbePreservesEnvironmentSelectors(t *testing.T) {
	for _, tc := range []struct {
		command      string
		args, prefix []string
	}{
		{"uv", []string{"run", "--no-sync", "python", "-m", "pytest"}, []string{"run", "--no-sync", "python"}},
		{"uv", []string{"run", "--project", "project space", "--python", "python3.13", "--package=member", "pytest", "-k", "example"}, []string{"run", "--no-sync", "--project", "project space", "--python", "python3.13", "--package=member", "python"}},
		{"uv", []string{"run", "--locked", "--", "python", "-m", "pytest"}, []string{"run", "--no-sync", "--locked", "--", "python"}},
		{"uv", []string{"run", "--no-default-groups", "--group", "dev", "python", "-m", "pytest"}, []string{"run", "--no-sync", "--no-default-groups", "--group", "dev", "python"}},
		{"python3.13", []string{"-W", "error", "-m", "pytest"}, []string{"-W", "error"}},
		{"python3.13t", []string{"-m", "pytest"}, []string{}},
		{"python3.13d", []string{"-W", "error", "-m", "pytest"}, []string{"-W", "error"}},
		{"uv", []string{"run", "python3.13d", "-m", "pytest"}, []string{"run", "--no-sync", "python3.13d"}},
		{"python_d.exe", []string{"-m", "pytest"}, []string{}},
		{"python3", []string{"-Im", "pytest"}, []string{"-I"}},
		{"python3", []string{"-X", "dev", "-IBu", "-m", "pytest"}, []string{"-X", "dev", "-I", "-B", "-u"}},
		{"uv", []string{"run", "python", "-Im", "pytest"}, []string{"run", "--no-sync", "python", "-I"}},
		{"uv", []string{"run", "--only-group", "test", "--all-groups", "--no-group=docs", "--no-dev", "--all-extras", "--no-extra", "slow", "pytest"}, []string{"run", "--no-sync", "--only-group", "test", "--all-groups", "--no-group=docs", "--no-dev", "--all-extras", "--no-extra", "slow", "python"}},
		{"poetry", []string{"run", "python", "-m", "pytest"}, []string{"run", "python"}},
	} {
		command, prefix, err := PythonProbeCommand(tc.command, tc.args)
		require.NoError(t, err)
		require.Equal(t, tc.command, command)
		require.Equal(t, tc.prefix, prefix)
	}
	_, _, err := PythonProbeCommand("uv", []string{"run", "--with", "pytest", "pytest"})
	require.ErrorContains(t, err, "--with")
	_, _, err = PythonProbeCommand("python-wrapper", []string{"-m", "pytest"})
	require.ErrorContains(t, err, "cannot identify a Python interpreter")
	_, _, err = PythonProbeCommand("uv", []string{"run", "python-wrapper", "-m", "pytest"})
	require.ErrorContains(t, err, "python-wrapper")
}

func TestPythonCommandPackages(t *testing.T) {
	t.Chdir(t.TempDir())
	var called []string
	python := &Python{executor: &mockCommandExecutor{onCombinedOutput: func(name string, args []string, _ map[string]string) {
		called = append([]string{name}, args...)
		require.NoError(t, os.WriteFile(args[slices.Index(args, "-c")+2], []byte(`{"distributions":["pytest==9.1.1"],"plugins":{"pytest":"9.1.1"}}`), 0644))
	}}}
	packages, err := python.CommandPackages(t.Context(), []string{"uv", "run", "python", "-m", "pytest"}, "pytest", "pytest11")
	require.NoError(t, err)
	require.Equal(t, CommandPackages{Distributions: []string{"pytest==9.1.1"}, Plugins: map[string]string{"pytest": "9.1.1"}}, packages)
	script := slices.Index(called, "-c")
	require.Equal(t, []string{"uv", "run", "--no-sync", "python"}, called[:script], "the probe runs the command's own Python")
	require.Equal(t, []string{"pytest11", "pytest"}, called[script+3:])

	python = &Python{executor: &mockCommandExecutor{onCombinedOutput: func(_ string, args []string, _ map[string]string) {
		require.NoError(t, os.WriteFile(args[2], []byte(`{"distributions":null}`), 0644))
	}}}
	_, err = python.CommandPackages(t.Context(), []string{"python", "-m", "pytest"}, "pytest", "pytest11")
	require.ErrorContains(t, err, "incomplete")
}

func TestPythonPackagesScriptListsDistributionsAndPlugins(t *testing.T) {
	interpreter, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("requires python3")
	}
	output := filepath.Join(t.TempDir(), "packages.json")
	combined, err := exec.Command(interpreter, "-I", "-c", pythonPackagesScript, output, "pytest11", "pip").CombinedOutput()
	require.NoError(t, err, string(combined))
	data, err := os.ReadFile(output)
	require.NoError(t, err)
	var packages CommandPackages
	require.NoError(t, json.Unmarshal(data, &packages))
	require.True(t, slices.IsSorted(packages.Distributions))
	require.NotNil(t, packages.Plugins)
	for _, distribution := range packages.Distributions {
		require.Contains(t, distribution, "==")
	}
}

func TestUVSyncCheckArguments(t *testing.T) {
	for _, tc := range []struct {
		argv  []string
		check []string
	}{
		{[]string{"uv", "run", "pytest", "tests"}, []string{"sync", "--check", "--inexact"}},
		{[]string{"uv", "run", "--frozen", "--no-dev", "--extra", "test", "--group=ci", "python", "-m", "pytest"},
			[]string{"sync", "--check", "--inexact", "--frozen", "--no-dev", "--extra", "test", "--group=ci"}},
		{[]string{"uv", "run", "--project", "sub", "--", "python", "-m", "pytest"}, []string{"sync", "--check", "--inexact", "--project", "sub"}},
	} {
		check, ok := UVSyncCheckArguments(tc.argv[0], tc.argv[1:])
		require.True(t, ok, tc.argv)
		require.Equal(t, tc.check, check, tc.argv)
	}
	for _, argv := range [][]string{
		{"uv", "run", "--no-sync", "python", "-m", "pytest"},
		{"uv", "run", "--with", "pytest-xdist", "pytest"},
		{"uv", "run", "tox"},
		{"poetry", "run", "pytest"},
		{".venv/bin/python", "-m", "pytest"},
		{"uv", "pip", "list"},
	} {
		_, ok := UVSyncCheckArguments(argv[0], argv[1:])
		require.False(t, ok, argv)
	}
}

func TestPythonCheckCommandEnvironment(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile("pyproject.toml", []byte("[project]\nname = \"demo\"\n"), 0644))
	var calls [][]string
	executor := &mockCommandExecutor{onCombinedOutput: func(name string, args []string, _ map[string]string) {
		calls = append(calls, append([]string{name}, args...))
	}}
	python := &Python{executor: executor}
	argv := []string{"uv", "run", "--no-dev", "pytest", "tests"}

	require.NoError(t, python.CheckCommandEnvironment(t.Context(), argv))
	require.Equal(t, [][]string{{"uv", "sync", "--check", "--inexact", "--no-dev"}}, calls)

	executor.combinedOutput = []byte("Would install 1 package\n + iniconfig==2.3.1\nerror: The environment is outdated; run `uv sync` to update the environment\n")
	executor.combinedOutputErr = errors.New("exit status 1")
	err := python.CheckCommandEnvironment(t.Context(), argv)
	require.ErrorContains(t, err, "run uv sync first")
	require.ErrorContains(t, err, "The environment is outdated")
	require.NotContains(t, err.Error(), "iniconfig")

	calls = nil
	require.NoError(t, python.CheckCommandEnvironment(t.Context(), []string{"uv", "run", "--no-sync", "pytest"}))
	require.NoError(t, python.CheckCommandEnvironment(t.Context(), []string{".venv/bin/python", "-m", "pytest"}))
	t.Setenv("UV_NO_SYNC", "1")
	require.NoError(t, python.CheckCommandEnvironment(t.Context(), argv))
	t.Setenv("UV_NO_SYNC", "0")
	require.Error(t, python.CheckCommandEnvironment(t.Context(), argv), "UV_NO_SYNC=0 keeps the sync")
	require.NoError(t, os.Remove("pyproject.toml"))
	require.NoError(t, python.CheckCommandEnvironment(t.Context(), argv), "outside a uv project, uv run syncs nothing")
	require.Error(t, python.CheckCommandEnvironment(t.Context(), []string{"uv", "run", "--project", "sub", "pytest"}), "a named project is checked")
	require.Len(t, calls, 2)
}

func TestParseLauncherRun(t *testing.T) {
	for _, tc := range []struct {
		words []string
		run   launcherRun
	}{
		{[]string{"uv", "run", "pytest", "-k", "x"}, launcherRun{launcher: "uv", command: []string{"pytest", "-k", "x"}}},
		{[]string{"/usr/bin/uv", "run", "--frozen", "--group", "ci", "--extra=test", "python", "-m", "pytest"},
			launcherRun{launcher: "uv", options: []string{"--frozen", "--group", "ci", "--extra=test"}, command: []string{"python", "-m", "pytest"}}},
		{[]string{"uv", "run", "--no-sync", "--", "--odd-name", "tests"},
			launcherRun{launcher: "uv", options: []string{"--no-sync"}, separated: true, command: []string{"--odd-name", "tests"}}},
		{[]string{"poetry", "run", "pytest"}, launcherRun{launcher: "poetry", command: []string{"pytest"}}},
	} {
		run, ok, err := parseLauncherRun(tc.words)
		require.True(t, ok, tc.words)
		require.NoError(t, err, tc.words)
		require.Equal(t, tc.run, run, tc.words)
	}
	run, _, _ := parseLauncherRun([]string{"uv", "run", "--no-sync", "pytest"})
	require.True(t, run.noSync())
	for _, words := range [][]string{{"uv", "pip", "list"}, {"tox", "run", "pytest"}, {"uv", "run"}, {"pytest", "tests"}} {
		_, ok, _ := parseLauncherRun(words)
		require.False(t, ok, words)
	}
	_, ok, err := parseLauncherRun([]string{"uv", "run", "--with", "pytest-xdist", "pytest"})
	require.True(t, ok)
	require.ErrorContains(t, err, `cannot inspect uv option "--with"`)
}
