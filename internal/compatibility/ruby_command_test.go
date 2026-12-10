package compatibility

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/DataDog/ddtest/internal/constants"
	"github.com/DataDog/ddtest/internal/errcode"
	"github.com/DataDog/ddtest/internal/framework"
	"github.com/DataDog/ddtest/internal/platform"
	"github.com/DataDog/ddtest/internal/runner"
	"github.com/DataDog/ddtest/internal/settings"
	"github.com/stretchr/testify/require"
)

func TestRSpecCommandDiscovery(t *testing.T) {
	version := requireEnv(t, "DDTEST_RSPEC_VERSION")
	root := rubyCommandFixture(t, "rspec", version)
	writeFixture(t, root, ".rspec", "--require ./support/setup.rb\n")
	writeFixture(t, root, "support/setup.rb", "COMMAND_SETUP_LOADED = true\n")
	writeFixture(t, root, "support/alternate.rb", "ALTERNATE_SETUP_LOADED = true\n")
	writeFixture(t, root, "checks/selected_spec.rb", `raise "project configuration was not loaded" unless COMMAND_SETUP_LOADED
raise "alternate configuration was not loaded" if ENV["CHECK_ALTERNATE"] && !defined?(ALTERNATE_SETUP_LOADED)
RSpec.describe "selected" do
  it "discovers the supplied command" do
    File.write("test-body-executed", "yes")
    raise "discovery executed a test body"
  end
end
`)
	writeFixture(t, root, "spec/unselected_spec.rb", "raise 'unselected file was loaded'\n")
	writeFixture(t, root, "alternate.rspec", "--require ./support/setup.rb\n--require ./support/alternate.rb\n")
	collector := framework.NewRSpec(platform.NewRuby(settings.TestSkippingLevelTest))
	for _, scenario := range []struct {
		argv    []string
		options framework.RuntimeOptions
	}{
		{[]string{"bundle", "exec", "rspec", "checks/selected_spec.rb"}, framework.RuntimeOptions{}},
		{[]string{"bundle", "exec", "rspec", "--options", "alternate.rspec", "checks/selected_spec.rb"}, framework.RuntimeOptions{Env: map[string]string{"CHECK_ALTERNATE": "1"}}},
	} {
		verifyRubyCommand(t, root, collector, scenario.argv, scenario.options, "checks/selected_spec.rb")
	}

	verifyRubyCommandWorkerBundle(t, root, collector, []string{"bundle", "exec", "rspec", "checks/selected_spec.rb"}, "checks/selected_spec.rb")

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	_, err := collector.DiscoverCommand(ctx, []string{"bundle", "exec", "rspec", "--unknown-discovery-option"}, framework.RuntimeOptions{})
	require.Error(t, err)
	assertRubyCommandState(t, root)
}

func TestMinitestCommandDiscovery(t *testing.T) {
	version := requireEnv(t, "DDTEST_MINITEST_VERSION")
	root := rubyCommandFixture(t, "minitest", version)
	writeFixture(t, root, "Rakefile", `require "rake/testtask"
Rake::TestTask.new(:test) do |test|
  test.pattern = "test/**/*_test.rb"
end
`)
	writeFixture(t, root, "checks/selected_test.rb", `require "minitest/autorun"
class SelectedTest < Minitest::Test
  def test_discovers_the_supplied_command
    File.write("test-body-executed", "yes")
    raise "discovery executed a test body"
  end
end
`)
	writeFixture(t, root, "test/unselected_test.rb", "raise 'unselected file was loaded'\n")
	collector := framework.NewMinitest(platform.NewRuby(settings.TestSkippingLevelTest))
	for _, scenario := range []struct {
		argv    []string
		options framework.RuntimeOptions
	}{
		{[]string{"bundle", "exec", "ruby", "checks/selected_test.rb"}, framework.RuntimeOptions{}},
		{[]string{"bundle", "exec", "rake", "test", "TEST=checks/selected_test.rb"}, framework.RuntimeOptions{}},
		{[]string{"bundle", "exec", "rake", "test"}, framework.RuntimeOptions{Env: map[string]string{"TEST": "checks/selected_test.rb"}}},
	} {
		verifyRubyCommand(t, root, collector, scenario.argv, scenario.options, "checks/selected_test.rb")
	}
	verifyRubyCommandWorkerBundle(t, root, collector, []string{"bundle", "exec", "ruby", "checks/selected_test.rb"}, "checks/selected_test.rb")

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	_, err := collector.DiscoverCommand(ctx, []string{"bundle", "exec", "ruby", "checks/missing_test.rb"}, framework.RuntimeOptions{})
	require.Error(t, err)
	assertRubyCommandState(t, root)
}

func rubyCommandFixture(t *testing.T, name, version string) string {
	t.Helper()
	datadogVersion := requireEnv(t, "DDTEST_DATADOG_CI_VERSION")
	root := t.TempDir()
	gemfile := fmt.Sprintf("source \"https://rubygems.org\"\ngem \"datadog-ci\", %q\ngem %q, %q\n", datadogVersion, name, version)
	if name == "minitest" {
		gemfile += "gem \"rake\", \"13.2.1\"\n"
	}
	writeFixture(t, root, "Gemfile", gemfile)
	writeFixture(t, root, ".testoptimization/tests-discovery/tests.json", "saved discovery report")
	writeFixture(t, root, ".testoptimization/runner/parallel-runners.txt", "saved worker plan")
	t.Chdir(root)
	t.Setenv("BUNDLE_GEMFILE", filepath.Join(root, "Gemfile"))
	t.Setenv("RUBYOPT", "-rbundler/setup -rdatadog/ci/auto_instrument")
	t.Setenv("DD_INSTRUMENTATION_TELEMETRY_ENABLED", "false")
	return root
}

func verifyRubyCommand(t *testing.T, root string, collector framework.CommandDiscoverer, argv []string, options framework.RuntimeOptions, source string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	for range 2 {
		report, err := collector.DiscoverCommand(ctx, argv, options)
		tests := report.Tests
		require.NoError(t, err, "command: %v", argv)
		requireTestSources(t, tests, []string{source})
		require.NotEmpty(t, tests[0].Module)
		require.NotEmpty(t, tests[0].Suite)
		assertRubyCommandState(t, root)
	}
}

func assertRubyCommandState(t *testing.T, root string) {
	t.Helper()
	require.NoFileExists(t, filepath.Join(root, "test-body-executed"))
	for path, want := range map[string]string{
		".testoptimization/tests-discovery/tests.json":  "saved discovery report",
		".testoptimization/runner/parallel-runners.txt": "saved worker plan",
	} {
		data, err := os.ReadFile(filepath.Join(root, path))
		require.NoError(t, err)
		require.Equal(t, want, string(data))
	}
	files, err := filepath.Glob(filepath.Join(root, ".testoptimization/command-discovery-*"))
	require.NoError(t, err)
	require.Empty(t, files)
}

func verifyRubyCommandWorkerBundle(t *testing.T, root string, collector framework.CommandDiscoverer, argv []string, source string) {
	t.Helper()
	t.Run("worker bundle", func(t *testing.T) {
		writeFixture(t, root, "Gemfile.parent", "source \"https://rubygems.org\"\n")
		t.Setenv("BUNDLE_GEMFILE", filepath.Join(root, "Gemfile.parent"))
		t.Setenv("RUBYOPT", "-rbundler/setup")
		options := framework.RuntimeOptions{Env: map[string]string{
			"BUNDLE_GEMFILE": filepath.Join(root, "Gemfile"),
			"RUBYOPT":        "-rbundler/setup -rdatadog/ci/auto_instrument",
		}}
		verifyRubyCommand(t, root, collector, argv, options, source)
	})
}

func TestRubyExecutionUsesWorkerBundle(t *testing.T) {
	for _, name := range []string{"rspec", "minitest"} {
		for _, workerHasTracer := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/worker-tracer=%t", name, workerHasTracer), func(t *testing.T) {
				variable := "DDTEST_RSPEC_VERSION"
				if name == "minitest" {
					variable = "DDTEST_MINITEST_VERSION"
				}
				root := rubyCommandFixture(t, name, requireEnv(t, variable))
				goodGemfile, err := os.ReadFile(filepath.Join(root, "Gemfile"))
				require.NoError(t, err)
				emptyGemfile := "source \"https://rubygems.org\"\n"
				parentGemfile, workerGemfile := string(goodGemfile), emptyGemfile
				if workerHasTracer {
					parentGemfile, workerGemfile = emptyGemfile, string(goodGemfile)
				}
				writeFixture(t, root, "Gemfile.parent", parentGemfile)
				writeFixture(t, root, "Gemfile.worker_0_0", workerGemfile)
				t.Setenv("BUNDLE_GEMFILE", filepath.Join(root, "Gemfile.parent"))
				t.Setenv("RUBYOPT", "-rbundler/setup")
				t.Setenv("DD_CIVISIBILITY_ENABLED", "false")
				t.Setenv("DD_TRACE_ENABLED", "false")
				resetSettingsAfterTest(t)
				configureFramework("", "")
				settings.Get().WorkerEnv = "BUNDLE_GEMFILE=" + filepath.Join(root, "Gemfile.worker_{{nodeIndex}}_{{workerIndex}}") + ";RUBYOPT=-rbundler/setup"
				writeFixture(t, root, constants.ParallelRunnersOutputPath, "1")
				writeFixture(t, root, filepath.Join(constants.RunnerCacheDir, constants.TestOptimizationPlanCacheFile), "{}")
				ruby := platform.NewRuby(settings.TestSkippingLevelTest)
				var fw framework.Framework
				source := "spec/selected_spec.rb"
				if name == "rspec" {
					fw = framework.NewRSpec(ruby)
					writeFixture(t, root, source, `RSpec.describe "selected" do
  it("runs in the selected bundle") { File.write("test-body-executed", ENV.fetch("BUNDLE_GEMFILE")) }
end
`)
				} else {
					writeFixture(t, root, "Rakefile", `require "rake/testtask"
Rake::TestTask.new(:test) do |test|
  test.pattern = "test/**/*_test.rb"
end
`)
					fw = framework.NewMinitest(ruby)
					source = "test/selected_test.rb"
					writeFixture(t, root, source, `require "minitest/autorun"
class SelectedTest < Minitest::Test
  def test_runs_in_the_selected_bundle
    File.write("test-body-executed", ENV.fetch("BUNDLE_GEMFILE"))
  end
end
`)
				}
				writeFixture(t, root, constants.TestFilesOutputPath, source+"\n")
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				err = runner.New(ruby, fw).Run(ctx)
				if workerHasTracer {
					require.NoError(t, err)
					body, err := os.ReadFile(filepath.Join(root, "test-body-executed"))
					require.NoError(t, err)
					require.Equal(t, filepath.Join(root, "Gemfile.worker_0_0"), string(body))
				} else {
					require.ErrorContains(t, err, "datadog-ci")
					require.Equal(t, errcode.RunPlatformDetectionFailed, errcode.CodeOf(err))
					require.NoFileExists(t, filepath.Join(root, "test-body-executed"))
				}
			})
		}
	}
}
