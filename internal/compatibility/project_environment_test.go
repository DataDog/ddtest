package compatibility

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/DataDog/ddtest/internal/discovery"
	"github.com/DataDog/ddtest/internal/framework"
	"github.com/DataDog/ddtest/internal/platform"
	"github.com/DataDog/ddtest/internal/settings"
	"github.com/DataDog/ddtest/internal/testdrive"
	"github.com/stretchr/testify/require"
)

// These fixtures use real runtimes and package resolution, with no downloaded
// tracer or mocked command output. CI installs all four prerequisite commands.
func requireRuntime(t *testing.T, name string) {
	t.Helper()
	if _, err := exec.LookPath(name); err != nil {
		if os.Getenv("DDTEST_REQUIRE_PROJECT_RUNTIMES") == "1" {
			t.Fatalf("missing required regression-test runtime %s: %v", name, err)
		}
		t.Skipf("%s is required for the project environment regression test: %v", name, err)
	}
}

func runFixtureCommand(t *testing.T, ctx context.Context, name string, args ...string) {
	t.Helper()
	output, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	require.NoError(t, err, "%s: %s", name, output)
}

func TestJavaScriptProjectEnvironment(t *testing.T) {
	requireRuntime(t, "node")
	requireRuntime(t, "yarn")
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	root := filepath.Join(t.TempDir(), "project with spaces")
	writeFixture(t, root, "package.json", `{"name":"pnp-regression","private":true,"scripts":{"test":"jest"},"dependencies":{"dd-trace":"file:./tracer"}}`)
	writeFixture(t, root, "tracer/package.json", `{"name":"dd-trace","version":"6.18.0","engines":{"node":">=18"},"dependencies":{"pnp-tracer-helper":"file:../helper"}}`)
	writeFixture(t, root, "helper/package.json", `{"name":"pnp-tracer-helper","version":"1.0.0","main":"index.js"}`)
	writeFixture(t, root, "helper/index.js", "module.exports = 'loaded through PnP';\n")
	writeFixture(t, root, "tracer/ci/init.js", "global.ddtestTracer = require('pnp-tracer-helper');\n")
	t.Chdir(root)
	t.Setenv("NODE_OPTIONS", "")
	t.Setenv("NODE_PATH", "")
	runFixtureCommand(t, ctx, "yarn", "install", "--enable-pnp", "--offline", "--ignore-scripts", "--cache-folder", filepath.Join(root, "cache"))
	require.NoDirExists(t, filepath.Join(root, "node_modules"))
	loader := filepath.Join(root, ".pnp.js") // Yarn Classic's PnP loader.
	require.FileExists(t, loader)
	writeFixture(t, root, "noisy-preload.cjs", `process.stdout.write('startup log without newline');
console.error('startup stderr');
process.on('exit', () => {
  process.stdout.write('shutdown log without newline');
  console.error('shutdown stderr');
});
`)
	javascript := platform.NewJavaScript()
	// Prove the fixture cannot pass through ordinary node_modules resolution.
	_, err := javascript.DetectTracer(ctx, platform.TracerOptions{})
	require.ErrorContains(t, err, "Cannot find module 'dd-trace/ci/init'")
	tags, err := javascript.CreateTagsMap(ctx)
	require.NoError(t, err, "planning tags must not require an installed tracer")
	requireRuntimeTags(t, tags, "javascript")
	t.Setenv("NODE_OPTIONS", "--require "+strconv.Quote(loader)+" --require "+strconv.Quote(filepath.Join(root, "noisy-preload.cjs"))+" --max-old-space-size=256")
	require.NoError(t, javascript.SanityCheck(ctx, nil))
	path, err := javascript.DetectTracer(ctx, platform.TracerOptions{})
	require.NoError(t, err)
	require.FileExists(t, path)
	// Reusing the project must not fall back to a network installation.
	installation, err := javascript.InstallTestdriveTracer(ctx, platform.TracerOptions{Directory: t.TempDir(), Version: "git:must-not-install"})
	require.NoError(t, err)
	require.True(t, installation.Project)
	require.Equal(t, path, installation.Path)
	// Use the detected result as an actual preload; log-contaminated paths fail.
	runFixtureCommand(t, ctx, "node", "--require", path, "-e", "require('dd-trace/ci/init')")

	// Exercise the actual discovery/run adapters and testdrive worker startup.
	// The tracer's dependency also needs PnP when the tracer path is absolute.
	resetSettingsAfterTest(t)
	writeFixture(t, root, "example.test.js", "// Worker-startup fixture.\n")
	writeFixture(t, root, "worker.cjs", `const assert = require('assert');
const fs = require('fs');
if (process.argv.includes('--showConfig')) {
  // This synthetic runner implements the runtime snapshot produced by the Jest entry-point probe.
  if (process.env.DDTEST_JEST_PREFLIGHT) fs.writeFileSync(process.env.DDTEST_JEST_PREFLIGHT, JSON.stringify({node:process.version, executable:process.execPath, arguments:process.argv.slice(2)}));
  assert.strictEqual(global.ddtestTracer, undefined);
  console.log(JSON.stringify({ version: '30.2.0', configs: [{ rootDir: process.cwd(), testRunner: 'jest-circus/runner' }] }));
} else if (process.argv.includes('--listTests')) {
  assert.strictEqual(global.ddtestTracer, undefined);
  assert(process.argv.includes('--json'));
  console.log(JSON.stringify([require('path').resolve('example.test.js')]));
} else if (process.argv.includes('--outputFile')) {
  const instrumented = process.env.DD_CIVISIBILITY_ENABLED === 'true';
  assert.strictEqual(global.ddtestTracer, instrumented ? 'loaded through PnP' : undefined);
  fs.appendFileSync('worker-ran', instrumented ? 'instrumented\n' : 'baseline\n');
  fs.writeFileSync(process.argv[process.argv.indexOf('--outputFile') + 1], JSON.stringify({
    testResults: [{ name: require('path').resolve('example.test.js'), assertionResults: [{ fullName: 'works', status: 'passed' }] }]
  }));
} else {
  assert.strictEqual(global.ddtestTracer, 'loaded through PnP');
  fs.writeFileSync('worker-ran', 'instrumented');
}
`)
	configureFramework(shellCommand("node", filepath.Join(root, "worker.cjs")), "")
	t.Run("discovery and execution", func(t *testing.T) {
		fw, err := javascript.DetectFramework()
		require.NoError(t, err)
		files, err := fw.DiscoverTestFiles(ctx, discovery.TestFileSet{Pattern: "**/*.test.js"})
		require.NoError(t, err)
		require.Len(t, files, 1)
		require.NoError(t, fw.RunTests(ctx, files, nil))
		require.FileExists(t, filepath.Join(root, "worker-ran"))
		require.NoError(t, os.Remove(filepath.Join(root, "worker-ran")))
	})
	t.Run("testdrive", func(t *testing.T) {
		drive, err := testdrive.Prepare(testdrive.PrepareOptions{TracerVersion: "git:must-not-install"})
		require.NoError(t, err)
		var output bytes.Buffer
		err = drive.Run(ctx, &output)
		// The fixture exercises both startup modes but emits no telemetry, so
		// successful worker startup must not produce a passing validation verdict.
		require.ErrorContains(t, err, "validation is incomplete", output.String())
		data, err := os.ReadFile(filepath.Join(root, "worker-ran"))
		require.NoError(t, err, output.String())
		require.Contains(t, string(data), "baseline\ninstrumented\n")
		data, err = os.ReadFile(filepath.Join(root, ".testoptimization", "testdrive.json"))
		require.NoError(t, err)
		var report struct {
			Success bool
			Runs    []struct {
				Name     string
				ExitCode *int `json:"exit_code"`
			}
		}
		require.NoError(t, json.Unmarshal(data, &report))
		require.False(t, report.Success)
		require.GreaterOrEqual(t, len(report.Runs), 2)
		for i, name := range []string{"baseline", "reporting-only"} {
			require.Equal(t, name, report.Runs[i].Name)
			require.NotNil(t, report.Runs[i].ExitCode)
			require.Zero(t, *report.Runs[i].ExitCode)
		}
	})
}

func TestRubyProjectEnvironment(t *testing.T) {
	requireRuntime(t, "bundle")
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	root := t.TempDir()
	writeFixture(t, root, "tracer/datadog-ci.gemspec", `Gem::Specification.new do |s|
  s.name = "datadog-ci"
  s.version = "1.31.0"
  s.summary = "Regression fixture"
  s.authors = ["DDTest"]
  s.files = []
end
`)
	writeFixture(t, root, "support/project_setup.rb", "puts 'startup log'\nwarn 'startup stderr'\nat_exit { puts 'shutdown log'; warn 'shutdown stderr' }\nPROJECT_TRACER_PATH = '../tracer'\n")
	writeFixture(t, root, "config/Gemfile.test", "gem 'datadog-ci', path: PROJECT_TRACER_PATH\n")
	t.Chdir(root)
	t.Setenv("BUNDLE_GEMFILE", filepath.Join(root, "config", "Gemfile.test"))
	t.Setenv("BUNDLE_USER_HOME", filepath.Join(root, "bundle-home"))
	t.Setenv("RUBYOPT", "-I./support -rproject_setup")
	runFixtureCommand(t, ctx, "bundle", "lock", "--local")
	ruby := platform.NewRuby(settings.TestSkippingLevelTest)
	t.Setenv("RUBYOPT", "")
	_, err := ruby.DetectTracer(ctx, platform.TracerOptions{})
	require.ErrorContains(t, err, "PROJECT_TRACER_PATH")
	t.Setenv("RUBYOPT", "-I./support -rproject_setup")
	require.NoError(t, ruby.SanityCheck(ctx, nil))
	version, err := ruby.DetectTracer(ctx, platform.TracerOptions{})
	require.NoError(t, err)
	require.Equal(t, "  * datadog-ci (1.31.0)", version)
	installation, err := ruby.InstallTestdriveTracer(ctx, platform.TracerOptions{Directory: t.TempDir(), Version: "git:must-not-install"})
	require.NoError(t, err)
	require.True(t, installation.Project)
}

func TestPythonProjectEnvironment(t *testing.T) {
	requireRuntime(t, "python")
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	root := t.TempDir()
	// A private venv prevents a globally installed ddtrace from hiding a failure
	// to preserve PYTHONPATH. Metadata alone suffices for the version probe.
	runFixtureCommand(t, ctx, "python", "-m", "venv", "--without-pip", filepath.Join(root, "venv"))
	writeFixture(t, root, "packages/ddtrace-4.11.0.dist-info/METADATA", "Metadata-Version: 2.1\nName: ddtrace\nVersion: 4.11.0\n")
	writeFixture(t, root, "packages/sitecustomize.py", `import atexit, sys
print('startup log', end='')
print('startup stderr', file=sys.stderr)
atexit.register(lambda: print('shutdown log', end=''))
atexit.register(lambda: print('shutdown stderr', file=sys.stderr))
`)
	t.Chdir(root)
	bin := "bin"
	if runtime.GOOS == "windows" {
		bin = "Scripts"
	}
	t.Setenv("PATH", filepath.Join(root, "venv", bin)+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("PYTHONPATH", "")
	python := platform.NewPython()
	_, err := python.DetectTracer(ctx, platform.TracerOptions{Command: "python"})
	require.ErrorContains(t, err, "PackageNotFoundError")
	tags, err := python.CreateTagsMap(ctx)
	require.NoError(t, err, "planning tags must not require an installed tracer")
	requireRuntimeTags(t, tags, "python")
	resetSettingsAfterTest(t)
	// A custom discovery command can supply the report without importing ddtrace.
	writeFixture(t, root, "discovery.py", `import json, os
from pathlib import Path
report = Path(os.environ["DD_TEST_OPTIMIZATION_DISCOVERY_FILE"])
report.parent.mkdir(parents=True, exist_ok=True)
report.write_text(json.dumps({"name": "test_example", "suite": "test_example.py", "suiteSourceFile": "test_example.py"}))
`)
	writeFixture(t, root, "test_example.py", "def test_example(): pass\n")
	configureFramework(shellCommand("python", filepath.Join(root, "discovery.py")), "")
	pytest := framework.NewPytest(python)
	files := discovery.TestFileSet{Pattern: "test_*.py"}
	report, err := pytest.DiscoverTests(ctx, files)
	require.NoError(t, err)
	require.Len(t, report.Tests, 1)
	require.Equal(t, "test_example", report.Tests[0].Name)
	require.Equal(t, "test_example.py", report.Tests[0].SuiteSourceFile)
	discovered, err := pytest.DiscoverTestFiles(ctx, files)
	require.NoError(t, err)
	require.Equal(t, []string{"test_example.py"}, discovered)

	t.Setenv("PYTHONPATH", filepath.Join(root, "packages"))
	require.NoError(t, python.SanityCheck(ctx, nil))
	version, err := python.DetectTracer(ctx, platform.TracerOptions{Command: "python"})
	require.NoError(t, err)
	require.Equal(t, "4.11.0", version)
}

func TestRubyTagsWithoutTracer(t *testing.T) {
	requireRuntime(t, "bundle")
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	root := t.TempDir()
	writeFixture(t, root, "Gemfile", "source 'https://rubygems.org'\n")
	t.Chdir(root)
	t.Setenv("BUNDLE_GEMFILE", filepath.Join(root, "Gemfile"))
	t.Setenv("BUNDLE_USER_HOME", filepath.Join(root, "bundle-home"))
	t.Setenv("RUBYOPT", "")
	runFixtureCommand(t, ctx, "bundle", "lock", "--local")
	ruby := platform.NewRuby(settings.TestSkippingLevelTest)
	_, err := ruby.DetectTracer(ctx, platform.TracerOptions{})
	require.Error(t, err, "the fixture must not have a tracer in its bundle")
	tags, err := ruby.CreateTagsMap(ctx)
	require.NoError(t, err)
	requireRuntimeTags(t, tags, "ruby")

	resetSettingsAfterTest(t)
	writeFixture(t, root, "discovery.rb", "File.write('discovery-ran', 'unexpected')\n")
	configureFramework(shellCommand("ruby", filepath.Join(root, "discovery.rb")), "")
	for _, fw := range []framework.Framework{framework.NewRSpec(platform.NewRuby(settings.TestSkippingLevelTest)), framework.NewMinitest(platform.NewRuby(settings.TestSkippingLevelTest))} {
		t.Run(fw.Name(), func(t *testing.T) {
			t.Cleanup(func() { _ = os.Remove(filepath.Join(root, "discovery-ran")) })
			writeFixture(t, root, "example_test.rb", "# File discovery needs no tracer.\n")
			files := discovery.TestFileSet{Pattern: "*_test.rb"}
			_, err := fw.DiscoverTests(ctx, files)
			require.NoFileExists(t, filepath.Join(root, "discovery-ran"), "full discovery must reject the missing library before starting the test command")
			require.ErrorContains(t, err, "full test discovery requires datadog-ci")
			discovered, err := fw.DiscoverTestFiles(ctx, files)
			require.NoError(t, err)
			require.Equal(t, []string{"example_test.rb"}, discovered)
		})
	}
}
