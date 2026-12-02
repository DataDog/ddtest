package framework

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/DataDog/ddtest/internal/ext"
	"github.com/stretchr/testify/require"
)

func TestRubyCommandDiscovery(t *testing.T) {
	for _, scenario := range []struct {
		name  string
		argv  []string
		build func(PlatformEnvironment, ext.CommandExecutor) Framework
	}{
		{"rspec", []string{"bundle", "exec", "rspec", "--options", "alternate.rspec", "spec/selected_spec.rb"}, func(p PlatformEnvironment, e ext.CommandExecutor) Framework { return &RSpec{platform: p, executor: e} }},
		{"minitest", []string{"bundle", "exec", "rake", "test", "TEST=test/selected_test.rb"}, func(p PlatformEnvironment, e ext.CommandExecutor) Framework {
			return &Minitest{platform: p, executor: e}
		}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			for _, mode := range []struct {
				name string
				err  error
			}{
				{name: "collect"},
				{name: "missing prerequisite", err: errors.New("datadog-ci is unavailable")},
			} {
				t.Run(mode.name, func(t *testing.T) {
					t.Chdir(t.TempDir())
					p := &testPlatform{env: map[string]string{"RUBYOPT": "-rproject_loader", "TEST": "customer-selection"}}
					p.discoveryErr = mode.err
					options := RuntimeOptions{Env: map[string]string{"CUSTOM_WORKER": "selected"}}
					executor := &jestCommandExecutor{}
					report := ""
					executor.onExecution = func(name string, args []string) {
						require.NoError(t, mode.err, "command ran after a prerequisite failure")
						require.Equal(t, scenario.argv[0], name)
						require.Equal(t, scenario.argv[1:], args)
						env := executor.capturedEnvMap
						require.Equal(t, "-rproject_loader", env["RUBYOPT"])
						require.Equal(t, "customer-selection", env["TEST"])
						require.Equal(t, "selected", env["CUSTOM_WORKER"])
						report = env["DD_TEST_OPTIMIZATION_DISCOVERY_FILE"]
						require.NoError(t, os.WriteFile(report, []byte(`{"module":"framework","suite":"Selected","name":"example","suiteSourceFile":"checks/selected.rb"}`), 0644))
					}
					collector, ok := scenario.build(p, executor).(CommandDiscoverer)
					require.True(t, ok, "framework must support command discovery")
					tests, err := collector.DiscoverCommand(t.Context(), scenario.argv, options)
					if mode.err != nil {
						require.ErrorIs(t, err, mode.err)
						require.Empty(t, tests)
						require.NoDirExists(t, ".testoptimization")
						return
					}
					require.NoError(t, err)
					require.Len(t, tests, 1)
					require.Equal(t, "checks/selected.rb", tests[0].SuiteSourceFile)
					require.NoDirExists(t, filepath.Dir(report))
					expected := options
					expected.Command = scenario.argv
					require.Equal(t, expected, p.discoveryOptions)
					require.Equal(t, map[string]string{"CUSTOM_WORKER": "selected"}, options.Env)
					require.Equal(t, map[string]string{"RUBYOPT": "-rproject_loader", "TEST": "customer-selection"}, p.env)
				})
			}
		})
	}
}
