package platform

import (
	"os"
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

func TestPythonCreateTagsMapForCommand(t *testing.T) {
	for _, tc := range []struct {
		name, interpreter, want string
		argv                    []string
	}{
		{name: "entry point", argv: []string{"pytest", "tests"}, interpreter: "worker-python", want: "worker-python"},
		{name: "module interpreter", argv: []string{"worker/python", "-m", "pytest", "tests"}, want: "worker/python"},
		{name: "explicit override", argv: []string{"worker/python", "-m", "pytest"}, interpreter: "other-python", want: "other-python"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			probes := 0
			executor := &mockCommandExecutor{onCombinedOutput: func(name string, args []string, _ map[string]string) {
				probes++
				require.Equal(t, tc.want, name)
				require.NoError(t, os.WriteFile(args[2], []byte(`{"runtime.version":"3.12.9"}`), 0644))
			}}
			python := &Python{executor: executor}
			tags, err := python.CreateTagsMapForCommand(t.Context(), tc.interpreter, tc.argv)
			require.NoError(t, err)
			require.Equal(t, "3.12.9", tags["runtime.version"])
			require.Equal(t, 1, probes)
		})
	}
	python := &Python{executor: &mockCommandExecutor{onCombinedOutput: func(string, []string, map[string]string) {
		t.Fatal("must not probe an unspecified interpreter")
	}}}
	for _, argv := range [][]string{nil, {"pytest", "tests"}, {"worker/pytest", "tests"}} {
		_, err := python.CreateTagsMapForCommand(t.Context(), "", argv)
		require.ErrorContains(t, err, "--python or complete --runtime-tags")
	}
}
