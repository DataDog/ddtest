package platform

import (
	"github.com/spf13/viper"
	"os"
	"path/filepath"
	"testing"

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
	for _, argv := range [][]string{{"pytest", "tests"}, {"tox", "-e", "py312"}, {}} {
		_, err := NewPython().CommandConfigurations(t.Context(), argv)
		require.ErrorContains(t, err, "--runtime-tags", argv)
	}
}

func TestPythonCommandConfigurationsProbesTheCommandsPython(t *testing.T) {
	viper.Reset()
	settings.Init()
	t.Cleanup(func() { viper.Reset(); settings.Init() })
	t.Chdir(t.TempDir())
	for _, scenario := range []struct {
		argv        []string
		interpreter string
		prefix      []string
	}{
		{[]string{".venv/bin/pytest", "tests"}, filepath.Join(".venv/bin", "python"), nil},
		{[]string{"uv", "run", "pytest", "tests"}, "uv", []string{"run", "--no-sync", "python"}},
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
}
