package platform

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DataDog/ddtest/internal/constants"
	"github.com/DataDog/ddtest/internal/settings"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

type mockCommandExecutor struct {
	runErr            error
	combinedOutput    []byte
	combinedOutputErr error
	combinedOutputCtx []context.Context
	onRun             func(name string, args []string, envMap map[string]string)
	onCombinedOutput  func(name string, args []string, envMap map[string]string)
}

func (m *mockCommandExecutor) CombinedOutput(ctx context.Context, name string, args []string, envMap map[string]string) ([]byte, error) {
	m.combinedOutputCtx = append(m.combinedOutputCtx, ctx)
	if m.onCombinedOutput != nil {
		m.onCombinedOutput(name, args, envMap)
	}
	return m.combinedOutput, m.combinedOutputErr
}

func (m *mockCommandExecutor) Run(ctx context.Context, name string, args []string, envMap map[string]string) error {
	if m.onRun != nil {
		m.onRun(name, args, envMap)
	}
	return m.runErr
}

func newTestRuby() *Ruby {
	return NewRuby(settings.TestSkippingLevelTest)
}

func TestRubySelectedGemfile(t *testing.T) {
	for _, fw := range []string{"rspec", "minitest"} {
		for _, tc := range []struct {
			name     string
			selected string
			absolute bool
			rootGem  bool
			missing  bool
		}{
			{name: "default", rootGem: true},
			{name: "relative", selected: "config/Gemfile.test"},
			{name: "absolute", selected: "config/Gemfile.test", absolute: true},
			{name: "relative overrides root", selected: "config/Gemfile.test", rootGem: true},
			{name: "absolute overrides root", selected: "config/Gemfile.test", absolute: true, rootGem: true},
			{name: "missing does not fall back", selected: "config/Gemfile.test", rootGem: true, missing: true},
		} {
			t.Run(fw+"/"+tc.name, func(t *testing.T) {
				resetDetectionSettings(t)
				root := t.TempDir()
				t.Chdir(root)
				selected := tc.selected
				if tc.absolute {
					selected = filepath.Join(root, selected)
				}
				t.Setenv("BUNDLE_GEMFILE", selected)
				if tc.rootGem {
					gem := fw
					if selected != "" {
						gem = "rspec"
						if fw == gem {
							gem = "minitest"
						}
					}
					require.NoError(t, os.WriteFile("Gemfile", []byte("gem '"+gem+"'\n"), 0644))
				}
				if selected != "" && !tc.missing {
					require.NoError(t, os.MkdirAll(filepath.Dir(selected), 0755))
					require.NoError(t, os.WriteFile(selected, []byte("gem '"+fw+"'\n"), 0644))
				}
				p, err := DetectPlatform()
				if tc.missing {
					require.ErrorContains(t, err, "could not detect a supported platform")
					_, err = newTestRuby().DetectFramework()
					require.ErrorContains(t, err, "could not detect a supported ruby test framework")
					return
				}
				require.NoError(t, err)
				require.Equal(t, "ruby", p.Name())
				selectedFramework, err := p.DetectFramework()
				require.NoError(t, err)
				require.Equal(t, fw, selectedFramework.Name())
			})
		}
	}
}

func TestRuby_Name(t *testing.T) {
	ruby := newTestRuby()
	expected := "ruby"
	actual := ruby.Name()

	if actual != expected {
		t.Errorf("expected %q, got %q", expected, actual)
	}
}

func TestRuby_TestSkippingLevel(t *testing.T) {
	tests := []struct {
		name  string
		value settings.TestSkippingLevel
		want  settings.TestSkippingLevel
	}{
		{name: "test", value: "test", want: settings.TestSkippingLevelTest},
		{name: "suite", value: "suite", want: settings.TestSkippingLevelSuite},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := NewRuby(tt.value).TestSkippingLevel(); got != tt.want {
				t.Fatalf("TestSkippingLevel() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestRuby_SanityCheck_Passes(t *testing.T) {
	mockExecutor := &mockCommandExecutor{
		combinedOutput: []byte("  * datadog-ci (1.31.0 9d54a15)\n"),
		onCombinedOutput: func(name string, args []string, envMap map[string]string) {
			if name != "bundle" {
				t.Fatalf("expected command 'bundle', got %q", name)
			}
			if len(args) != 2 || args[0] != "info" || args[1] != "datadog-ci" {
				t.Fatalf("unexpected args: %v", args)
			}
		},
	}

	ruby := newTestRuby()
	ruby.executor = mockExecutor
	if err := ruby.SanityCheck(context.Background(), nil); err != nil {
		t.Fatalf("SanityCheck() unexpected error: %v", err)
	}
}

func TestRuby_SanityCheck_FailsWhenBundleInfoFails(t *testing.T) {
	mockExecutor := &mockCommandExecutor{
		combinedOutput:    []byte("Could not find gem 'datadog-ci'."),
		combinedOutputErr: &exec.ExitError{},
	}

	ruby := newTestRuby()
	ruby.executor = mockExecutor
	err := ruby.SanityCheck(context.Background(), nil)
	if err == nil {
		t.Fatal("SanityCheck() expected error when bundle info fails")
	}

	if !strings.Contains(err.Error(), "Could not find gem") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestRuby_SanityCheck_FailsWhenVersionTooLow(t *testing.T) {
	mockExecutor := &mockCommandExecutor{
		combinedOutput: []byte("  * datadog-ci (1.30.9)\n"),
	}

	ruby := newTestRuby()
	ruby.executor = mockExecutor
	err := ruby.SanityCheck(context.Background(), nil)
	if err == nil {
		t.Fatal("SanityCheck() expected error for outdated datadog-ci version")
	}

	if !strings.Contains(err.Error(), "1.30.9") {
		t.Fatalf("expected error to mention detected version, got: %v", err)
	}
	if !strings.Contains(err.Error(), "1.31.0") {
		t.Fatalf("expected error to mention required version, got: %v", err)
	}
}

func TestRuby_SanityCheck_FailsWhenVersionNotFound(t *testing.T) {
	mockExecutor := &mockCommandExecutor{
		combinedOutput: []byte("  * datadog-ci\n    Summary: Datadog Test Optimization for your ruby application\n"),
	}

	ruby := newTestRuby()
	ruby.executor = mockExecutor
	err := ruby.SanityCheck(context.Background(), nil)
	if err == nil {
		t.Fatal("SanityCheck() expected error when version is not found")
	}

	if !strings.Contains(err.Error(), "unable to find datadog-ci gem version") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestRuby_SanityCheck_SucceedsWithDebugLogs(t *testing.T) {
	// Debug logs from datadog tracing contain paths with gem name and parentheses
	// that could confuse the parser if not handled correctly
	output := `D, [2026-02-02T16:50:26.016240 #9457] DEBUG -- datadog: [datadog] (/path/to/datadog-ci-rb/lib/datadog/ci/contrib/instrumentation.rb:27:in 'auto_instrument') Auto instrumenting all integrations...
  * datadog-ci (1.31.2 e11ecfb)
        Summary: Datadog Test Optimization for your ruby application
        Homepage: https://github.com/DataDog/datadog-ci-rb
        Path: /Users/user/.rbenv/versions/3.3.5/lib/ruby/gems/3.3.0/bundler/gems/datadog-ci-rb-e11ecfbf06ad
`
	mockExecutor := &mockCommandExecutor{
		combinedOutput: []byte(output),
	}

	ruby := newTestRuby()
	ruby.executor = mockExecutor
	if err := ruby.SanityCheck(context.Background(), nil); err != nil {
		t.Fatalf("SanityCheck() unexpected error: %v", err)
	}
}

func TestRuby_DetectFramework_RSpec(t *testing.T) {
	viper.Reset()
	viper.Set("framework", "rspec")
	settings.Init()
	t.Cleanup(func() { viper.Reset(); settings.Init() })

	ruby := newTestRuby()
	fw, err := ruby.DetectFramework()

	if err != nil {
		t.Fatalf("DetectFramework failed: %v", err)
	}

	if fw == nil {
		t.Error("expected framework to be non-nil")
	}

	if fw.Name() != "rspec" {
		t.Errorf("expected framework name to be 'rspec', got %q", fw.Name())
	}

	if fw.Name() != "rspec" {
		t.Error("expected framework to be RSpec")
	}
}

func TestRuby_DetectFramework_Minitest(t *testing.T) {
	viper.Reset()
	viper.Set("framework", "minitest")
	settings.Init()
	defer func() {
		viper.Reset()
		settings.Init()
	}()

	ruby := newTestRuby()
	fw, err := ruby.DetectFramework()

	if err != nil {
		t.Fatalf("DetectFramework failed: %v", err)
	}

	if fw == nil {
		t.Error("expected framework to be non-nil")
	}

	if fw.Name() != "minitest" {
		t.Errorf("expected framework name to be 'minitest', got %q", fw.Name())
	}
}

func TestRuby_DetectFramework_Unsupported(t *testing.T) {
	viper.Reset()
	viper.Set("framework", "cucumber")
	settings.Init()
	defer func() {
		viper.Reset()
		settings.Init()
	}()

	ruby := newTestRuby()
	fw, err := ruby.DetectFramework()

	if err == nil {
		t.Errorf("expected error for unsupported framework, but got framework: %v", fw)
		return
	}

	if fw != nil {
		t.Error("expected nil framework for unsupported framework")
	}

	expectedError := "framework 'cucumber' is not supported by platform 'ruby'"
	if err.Error() != expectedError {
		t.Errorf("expected error %q, got %q", expectedError, err.Error())
	}
}

func TestRuby_CreateTagsMap_Success(t *testing.T) {
	testDir := constants.PlanDirectory
	defer func() {
		_ = os.RemoveAll(testDir)
	}()

	expectedRubyTags := map[string]string{
		"os.platform":     "darwin",
		"os.version":      "24.5.0",
		"runtime.name":    "ruby",
		"runtime.version": "3.3.0",
	}

	// Prepare expected JSON output
	expectedOutput, err := json.Marshal(expectedRubyTags)
	if err != nil {
		t.Fatalf("failed to marshal expected tags: %v", err)
	}

	mockExecutor := &mockCommandExecutor{
		onCombinedOutput: func(name string, args []string, envMap map[string]string) {
			// Verify the command is correct
			if name != "bundle" {
				t.Errorf("expected command to be 'bundle', got %q", name)
			}

			if len(args) < 5 {
				t.Errorf("expected at least 5 args, got %d", len(args))
				return
			}

			// Check the base command args
			expectedArgs := []string{"exec", "ruby", "-e"}
			for i, expected := range expectedArgs {
				if args[i] != expected {
					t.Errorf("expected arg[%d] to be %q, got %q", i, expected, args[i])
				}
			}

			// Verify the script is not empty
			if args[3] == "" {
				t.Error("ruby script should not be empty")
			}

			// The last argument should be the temp file path
			tempFile := args[4]
			if tempFile == "" {
				t.Error("temp file path should not be empty")
			}

			// Write the expected output to the temp file
			if err := os.WriteFile(tempFile, expectedOutput, 0644); err != nil {
				t.Errorf("failed to write temp file: %v", err)
			}
		},
	}

	// Create a testable Ruby instance with mocked executor
	ruby := &Ruby{
		executor: mockExecutor,
	}

	tags, err := ruby.CreateTagsMap(context.Background())
	if err != nil {
		t.Fatalf("CreateTagsMap failed: %v", err)
	}

	// Verify basic language tag is set
	if tags["language"] != "ruby" {
		t.Errorf("expected language tag to be 'ruby', got %q", tags["language"])
	}

	// Verify Ruby-specific tags are merged
	for key, expectedValue := range expectedRubyTags {
		if actualValue, exists := tags[key]; !exists {
			t.Errorf("expected tag %q to exist", key)
		} else if actualValue != expectedValue {
			t.Errorf("expected tag %q to be %q, got %q", key, expectedValue, actualValue)
		}
	}
}

func TestRuby_CreateTagsMap_CommandFailure(t *testing.T) {
	defer func() {
		_ = os.RemoveAll(constants.PlanDirectory)
	}()

	probeErr := errors.New("probe failed")
	mockExecutor := &mockCommandExecutor{
		combinedOutput:    []byte(" Bundler setup failed\n"),
		combinedOutputErr: probeErr,
		onCombinedOutput: func(name string, args []string, envMap map[string]string) {
			// Command fails, don't create any file
		},
	}

	ruby := &Ruby{
		executor: mockExecutor,
	}

	tags, err := ruby.CreateTagsMap(context.Background())
	if err == nil {
		t.Error("expected error when ruby command fails")
	}

	if tags != nil {
		t.Error("expected nil tags when command fails")
	}

	expectedErrorMsg := "failed to execute Ruby script"
	if err == nil || len(err.Error()) < len(expectedErrorMsg) || err.Error()[:len(expectedErrorMsg)] != expectedErrorMsg {
		t.Errorf("expected error to start with %q, got %q", expectedErrorMsg, err.Error())
	}
	if !strings.Contains(err.Error(), "Bundler setup failed") {
		t.Errorf("expected error to include probe output, got %q", err.Error())
	}
	if !errors.Is(err, probeErr) {
		t.Errorf("expected error to wrap probe failure, got %v", err)
	}
}

func TestRuby_CreateTagsMap_InvalidJSON(t *testing.T) {
	testDir := constants.PlanDirectory
	defer func() {
		_ = os.RemoveAll(testDir)
	}()

	invalidJSON := `{invalid json}`
	mockExecutor := &mockCommandExecutor{
		onCombinedOutput: func(name string, args []string, envMap map[string]string) {
			// Get the temp file path from the last argument
			if len(args) < 5 {
				t.Errorf("expected at least 5 args, got %d", len(args))
				return
			}
			tempFile := args[4]

			// Write invalid JSON to the temp file
			if err := os.WriteFile(tempFile, []byte(invalidJSON), 0644); err != nil {
				t.Errorf("failed to write temp file: %v", err)
			}
		},
	}

	ruby := &Ruby{
		executor: mockExecutor,
	}

	tags, err := ruby.CreateTagsMap(context.Background())
	if err == nil {
		t.Error("expected error when JSON is invalid")
	}

	if tags != nil {
		t.Error("expected nil tags when JSON parsing fails")
	}

	expectedErrorMsg := "failed to parse runtime tags JSON"
	if err == nil || !strings.Contains(err.Error(), expectedErrorMsg) {
		t.Errorf("expected error to contain %q, got %q", expectedErrorMsg, err.Error())
	}
}

func TestRuby_EmbeddedScript(t *testing.T) {
	// Test that the embedded script is not empty and contains expected content
	if rubyEnvScript == "" {
		t.Error("embedded Ruby script should not be empty")
	}

	// Check for key components that should be in the script
	expectedContent := []string{
		"require \"json\"",
		"tags_map",
		"output_file = ARGV[0]",
		"File.write(output_file, tags_map.to_json)",
	}

	for _, expected := range expectedContent {
		if !strings.Contains(rubyEnvScript, expected) {
			t.Errorf("expected Ruby script to contain %q", expected)
		}
	}
}

func TestDetectPlatform_Ruby(t *testing.T) {
	// Save original settings
	viper.Reset()
	viper.Set("platform", "ruby")
	settings.Init()
	t.Cleanup(func() { viper.Reset(); settings.Init() })

	t.Setenv("PATH", t.TempDir())
	platform, err := DetectPlatform()
	if err != nil {
		t.Fatal(err)
	}
	if platform.Name() != "ruby" {
		t.Fatalf("expected ruby, got %q", platform.Name())
	}

}

func TestDetectPlatform_Unsupported(t *testing.T) {
	viper.Reset()
	viper.Set("platform", "go") // Set BEFORE Init
	settings.Init()             // Re-initialize to set defaults
	defer func() {
		viper.Reset()
		settings.Init()
	}()

	platform, err := DetectPlatform()
	if err == nil {
		t.Errorf("expected error for unsupported platform, but got platform: %v", platform)
		return
	}

	if platform != nil {
		t.Error("expected nil platform for unsupported platform")
	}

	expectedError := "unsupported platform: go; supported platforms: javascript, python, ruby, java. --platform selects the language of the tests; select a CI provider with --ci-provider."
	if err.Error() != expectedError {
		t.Errorf("expected error %q, got %q", expectedError, err.Error())
	}
}

func TestRuby_baseEnv_SetsRUBYOPT_WhenNotSet(t *testing.T) {
	// Ensure RUBYOPT is not set
	originalValue, existed := os.LookupEnv("RUBYOPT")
	if existed {
		_ = os.Unsetenv("RUBYOPT")
		defer func() { _ = os.Setenv("RUBYOPT", originalValue) }()
	}

	ruby := newTestRuby()
	envMap := ruby.baseEnv()

	expectedValue := "-rbundler/setup -rdatadog/ci/auto_instrument"
	if envMap["RUBYOPT"] != expectedValue {
		t.Errorf("expected RUBYOPT to be %q, got %q", expectedValue, envMap["RUBYOPT"])
	}
}

func TestRuby_baseEnv_DoesNotOverride_WhenAlreadySet(t *testing.T) {
	// Set RUBYOPT to a custom value
	originalValue, existed := os.LookupEnv("RUBYOPT")
	customValue := "-rbundler/setup -rsome_other_require"
	_ = os.Setenv("RUBYOPT", customValue)
	defer func() {
		if existed {
			_ = os.Setenv("RUBYOPT", originalValue)
		} else {
			_ = os.Unsetenv("RUBYOPT")
		}
	}()

	ruby := newTestRuby()
	envMap := ruby.baseEnv()

	// When RUBYOPT is already set, baseEnv should not include it
	if _, exists := envMap["RUBYOPT"]; exists {
		t.Error("expected RUBYOPT to not be in envMap when it's already set in environment")
	}
}

func TestRuby_DetectFramework_SetsPlatformEnv(t *testing.T) {
	// Ensure RUBYOPT is not set so we can verify it gets set
	originalValue, existed := os.LookupEnv("RUBYOPT")
	if existed {
		_ = os.Unsetenv("RUBYOPT")
		defer func() { _ = os.Setenv("RUBYOPT", originalValue) }()
	}

	viper.Reset()
	viper.Set("framework", "rspec")
	settings.Init()
	t.Cleanup(func() { viper.Reset(); settings.Init() })

	ruby := newTestRuby()
	fw, err := ruby.DetectFramework()

	if err != nil {
		t.Fatalf("DetectFramework failed: %v", err)
	}

	if fw == nil {
		t.Fatal("expected framework to be non-nil")
	}

	// Verify the framework received the correct platform env
	frameworkPlatformEnv := frameworkRunEnv(t, fw)
	expectedRubyOpt := "-rbundler/setup -rdatadog/ci/auto_instrument"
	if frameworkPlatformEnv["RUBYOPT"] != expectedRubyOpt {
		t.Errorf("expected framework platformEnv RUBYOPT=%q, got %q", expectedRubyOpt, frameworkPlatformEnv["RUBYOPT"])
	}
}

func (m *mockCommandExecutor) Output(ctx context.Context, name string, args []string, env map[string]string) ([]byte, []byte, error) {
	output, err := m.CombinedOutput(ctx, name, args, env)
	if err != nil {
		return nil, output, err
	}
	return output, nil, writeMockProbeResult(args, output)
}

func TestRubyTracerVersions(t *testing.T) {
	for _, tc := range []struct {
		version string
		args    []string
	}{
		{"", []string{"add", "datadog-ci"}},
		{"latest", []string{"add", "datadog-ci"}},
		{"1.39.0", []string{"add", "datadog-ci", "--version", "1.39.0"}},
		{"1.40.0.pre.1", []string{"add", "datadog-ci", "--version", "1.40.0.pre.1"}},
		{"git:abc1234", []string{"add", "datadog-ci", "--git", "https://github.com/DataDog/datadog-ci-rb.git", "--ref", "abc1234"}},
	} {
		t.Run(tc.version, func(t *testing.T) {
			t.Setenv("BUNDLE_GEMFILE", "config/Gemfile.test")
			t.Setenv("RUBYOPT", "-rbundler/setup -rdatadog/ci/auto_instrument")
			executor := &fakeCommandExecutor{responses: []commandResponse{{err: errors.New("tracer unavailable")}, {}}}
			directory := t.TempDir()
			result, err := (&Ruby{executor: executor}).InstallTestdriveTracer(t.Context(), TracerOptions{Directory: directory, Version: tc.version})
			require.NoError(t, err)
			require.Equal(t, TracerInstallation{}, result)
			require.Equal(t, command{name: "bundle", args: tc.args}, executor.commands[1])
			require.Equal(t, map[string]string{"BUNDLE_FROZEN": "true"}, executor.envs[0]) // Inherit project loaders without lockfile writes.
			require.Equal(t, map[string]string{"RUBYOPT": ""}, executor.envs[1])           // Clean preloads only for installation.
			entries, err := os.ReadDir(directory)
			require.NoError(t, err)
			require.Empty(t, entries)
		})
	}
	_, err := NewRuby(settings.TestSkippingLevelTest).InstallTestdriveTracer(t.Context(), TracerOptions{Version: "git:"})
	require.ErrorContains(t, err, "git ref must not be empty")
}

func TestRubyReusesProjectTracer(t *testing.T) {
	t.Setenv("BUNDLE_GEMFILE", "/project/custom.gemfile")
	for _, version := range []string{"latest", "1.39.0", "git:abc1234"} {
		t.Run(version, func(t *testing.T) {
			executor := &fakeCommandExecutor{responses: []commandResponse{{output: []byte("  * datadog-ci (1.31.0)\n")}}}
			installer := NewRuby(settings.TestSkippingLevelTest)
			installer.executor = executor
			directory := filepath.Join(t.TempDir(), "session with spaces")
			result, err := installer.InstallTestdriveTracer(t.Context(), TracerOptions{Directory: directory, Version: version})
			require.NoError(t, err)
			require.Equal(t, TracerInstallation{Project: true}, result)
			require.Len(t, executor.commands, 1)
			require.Equal(t, "bundle", executor.commands[0].name)
			require.Equal(t, []string{"info", "datadog-ci"}, executor.commands[0].args)
			require.NotContains(t, executor.envs[0], "BUNDLE_GEMFILE") // Inherit the selected project Gemfile.
			require.NoDirExists(t, directory)
			require.Empty(t, result.Env)
		})
	}
}

func TestRubyProbeFailureAttemptsInstall(t *testing.T) {
	executor := &fakeCommandExecutor{responses: []commandResponse{{err: errors.New("broken project Gemfile")}, {err: errors.New("bundle install failed")}}}
	installer := NewRuby(settings.TestSkippingLevelTest)
	installer.executor = executor
	_, err := installer.InstallTestdriveTracer(t.Context(), TracerOptions{Directory: t.TempDir(), Version: "latest"})
	require.ErrorContains(t, err, "bundle install failed")
	require.Len(t, executor.commands, 2)
	require.Equal(t, "bundle", executor.commands[1].name)
	require.Equal(t, []string{"add", "datadog-ci"}, executor.commands[1].args)
}

func TestRubyDetectTracerUsesSelectedBundleEnvironment(t *testing.T) {
	environment := map[string]string{"BUNDLE_GEMFILE": "gemfiles/selected.gemfile", "BUNDLE_FROZEN": "false", "APP_ENV": "test"}
	executor := &mockCommandExecutor{combinedOutput: []byte("  * datadog-ci (1.42.0)\n"), onCombinedOutput: func(name string, args []string, env map[string]string) {
		require.Equal(t, "gemfiles/selected.gemfile", env["BUNDLE_GEMFILE"])
		require.Equal(t, "true", env["BUNDLE_FROZEN"])
		require.Equal(t, "test", env["APP_ENV"])
	}}
	ruby := &Ruby{executor: executor}
	detected, err := ruby.DetectTracer(t.Context(), TracerOptions{Environment: environment})
	require.NoError(t, err)
	require.Contains(t, detected, "1.42.0")
	require.Equal(t, "false", environment["BUNDLE_FROZEN"], "do not modify the caller's environment")
}
