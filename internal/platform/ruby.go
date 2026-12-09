package platform

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/DataDog/ddtest/internal/constants"
	"github.com/DataDog/ddtest/internal/ext"
	"github.com/DataDog/ddtest/internal/framework"
	"github.com/DataDog/ddtest/internal/settings"
	"github.com/DataDog/ddtest/internal/version"
)

//go:embed scripts/ruby_env.rb
var rubyEnvScript string

const (
	requiredGemName       = "datadog-ci"
	requiredGemMinVersion = "1.31.0"
	rubyOptEnvVar         = "RUBYOPT"
	rubyOptDefaultValue   = "-rbundler/setup -rdatadog/ci/auto_instrument"
)

type Ruby struct {
	frameworkEnv      map[string]string
	executor          commandExecutor
	testSkippingLevel settings.TestSkippingLevel
}

func NewRuby(testSkippingLevel settings.TestSkippingLevel) *Ruby {
	return &Ruby{
		executor:          &ext.DefaultCommandExecutor{},
		testSkippingLevel: testSkippingLevel,
	}
}

func (r *Ruby) Name() string {
	return "ruby"
}

func (r *Ruby) Detect(repositoryRoot string) (bool, error) {
	gemfile := rubyGemfile(repositoryRoot)
	return detectAnyFile(filepath.Dir(gemfile), filepath.Base(gemfile))
}

func rubyGemfile(root string) string {
	gemfile := os.Getenv("BUNDLE_GEMFILE")
	if gemfile == "" {
		gemfile = "Gemfile"
	}
	if filepath.IsAbs(gemfile) {
		return gemfile
	}
	return filepath.Join(root, gemfile)
}

func (r *Ruby) DetectFramework() (framework.Framework, error) {
	root := "."
	hint := settings.GetFramework()
	candidates := []framework.Framework{framework.NewRSpec(r), framework.NewMinitest(r)}
	if hint == "" {
		candidates = nil
		gemfile, err := os.ReadFile(rubyGemfile(root))
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		rspec, err := detectAnyFile(root, ".rspec")
		if err != nil {
			return nil, err
		}
		if rspec || strings.Contains(string(gemfile), "rspec") {
			candidates = append(candidates, framework.NewRSpec(r))
		}
		tests, err := os.Stat(filepath.Join(root, "test"))
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		if err == nil && tests.IsDir() || strings.Contains(string(gemfile), "minitest") {
			candidates = append(candidates, framework.NewMinitest(r))
		}
	}
	fw, err := selectFramework(r.Name(), hint, candidates)
	if err != nil {
		return nil, err
	}
	r.frameworkEnv = r.baseEnv()
	return fw, nil
}

func (r *Ruby) TestSkippingLevel() settings.TestSkippingLevel {
	return r.testSkippingLevel
}

// ReachesAgentOnUnixSocket is false: datadog-ci 1.42.0's transport opens a TCP
// connection to the agent's host and port, which a unix:// URL doesn't have,
// and the test run fails (fixed in DataDog/datadog-ci-rb#678).
func (r *Ruby) ReachesAgentOnUnixSocket() bool { return false }

// baseEnv returns environment variables required for Ruby commands.
// It sets RUBYOPT to auto-instrument with datadog-ci if not already set.
func (r *Ruby) baseEnv() map[string]string {
	envMap := make(map[string]string)

	// Check if RUBYOPT is already set in the environment
	if _, exists := os.LookupEnv(rubyOptEnvVar); !exists {
		slog.Debug("Setting RUBYOPT to auto-instrument with datadog-ci", "rubyOpt", rubyOptDefaultValue)

		envMap[rubyOptEnvVar] = rubyOptDefaultValue
	}

	return envMap
}

func (r *Ruby) CreateTagsMap(ctx context.Context) (map[string]string, error) {
	tags := make(map[string]string)
	tags["language"] = r.Name()

	// Create plan directory if it doesn't exist
	if err := os.MkdirAll(constants.PlanDirectory, 0755); err != nil {
		return nil, fmt.Errorf("failed to create plan directory: %w", err)
	}

	// Create a temporary file for the Ruby script output
	tempFile := constants.RubyEnvOutputPath
	defer func() { _ = os.Remove(tempFile) }()

	// Execute the embedded Ruby script to get runtime tags
	args := []string{"exec", "ruby", "-e", rubyEnvScript, tempFile}
	if output, err := r.executor.CombinedOutput(ctx, "bundle", args, nil); err != nil {
		return nil, runtimeTagProbeError("failed to execute Ruby script", output, err)
	}

	// Read the JSON output from the temp file
	fileContent, err := os.ReadFile(tempFile)
	if err != nil {
		return nil, fmt.Errorf("failed to read Ruby script output file: %w", err)
	}

	// Parse the JSON output
	var rubyTags map[string]string
	if err := json.Unmarshal(fileContent, &rubyTags); err != nil {
		return nil, fmt.Errorf("failed to parse runtime tags JSON: %w, tried to parse: %s", err, string(fileContent))
	}

	// Merge the tags from the Ruby output
	maps.Copy(tags, rubyTags)

	return tags, nil
}

// DetectTracer reads the project tracer's bundle information.
func (r *Ruby) DetectTracer(ctx context.Context, options TracerOptions) (string, error) {
	// Detection is also used by testdrive's read-only preparation. Bundler must
	// not resolve or write a customer lockfile before validation is approved.
	env := maps.Clone(options.Environment)
	if env == nil {
		env = map[string]string{}
	}
	env["BUNDLE_FROZEN"] = "true"
	gemVersion, err := r.detectTracerVersion(ctx, env)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("  * %s (%s)", requiredGemName, gemVersion.String()), nil
}

func (r *Ruby) InstallTestdriveTracer(ctx context.Context, options TracerOptions) (TracerInstallation, error) {
	command, args, err := r.TracerInstallCommand(options)
	if err != nil {
		return TracerInstallation{}, err
	}
	if project, err := r.DetectTracer(ctx, options); err == nil && project != "" {
		return TracerInstallation{Project: true}, nil
	}
	if output, err := boundedExecutor(r.executor, options.Timeout).CombinedOutput(ctx, command, args, map[string]string{"RUBYOPT": ""}); err != nil {
		return TracerInstallation{}, runtimeTagProbeError("bundle add datadog-ci", output, err)
	}
	return TracerInstallation{}, nil
}

func (r *Ruby) TracerInstallCommand(options TracerOptions) (string, []string, error) {
	args := []string{"add", requiredGemName}
	if ref, ok := strings.CutPrefix(options.Version, "git:"); ok {
		if ref == "" {
			return "", nil, fmt.Errorf("tracer git ref must not be empty")
		}
		args = append(args, "--git", "https://github.com/DataDog/datadog-ci-rb.git", "--ref", ref)
	} else if options.Version != "" && options.Version != "latest" {
		args = append(args, "--version", options.Version)
	}
	return "bundle", args, nil
}

func (r *Ruby) RunEnv(options framework.RuntimeOptions) (map[string]string, error) {
	if len(options.PreloadFiles) != 0 {
		return nil, fmt.Errorf("Ruby framework preloads are not supported")
	}
	env := maps.Clone(r.frameworkEnv)
	if env == nil {
		env = r.baseEnv()
	}
	maps.Copy(env, options.Env)
	return env, nil
}

func (r *Ruby) DiscoveryEnv(ctx context.Context, kind framework.DiscoveryKind, options framework.RuntimeOptions) (map[string]string, error) {
	switch kind {
	case framework.FileDiscovery:
		return maps.Clone(options.Env), nil
	case framework.FullDiscovery:
		if err := r.SanityCheck(ctx, options.Env); err != nil {
			return nil, fmt.Errorf("full test discovery requires datadog-ci: %w", err)
		}
		return r.RunEnv(options)
	default:
		return nil, fmt.Errorf("unknown discovery kind: %d", kind)
	}
}

// SanityCheck checks the prerequisite shared by Ruby execution and full discovery.
func (r *Ruby) SanityCheck(ctx context.Context, env map[string]string) error {
	gemVersion, err := r.detectTracerVersion(ctx, env)
	if err != nil {
		return err
	}
	requiredVersion, err := version.Parse(requiredGemMinVersion)
	if err != nil {
		return err
	}
	if gemVersion.Compare(requiredVersion) < 0 {
		return fmt.Errorf("datadog-ci gem version %s is lower than required >= %s", gemVersion.String(), requiredVersion.String())
	}
	return nil
}

// detectTracerVersion reads the tracer version from the project's bundle.
func (r *Ruby) detectTracerVersion(ctx context.Context, env map[string]string) (version.Version, error) {
	// Inherit project loaders without adding the instrumentation preload.
	output, err := r.executor.CombinedOutput(ctx, "bundle", []string{"info", requiredGemName}, env)
	if err != nil {
		return version.Version{}, fmt.Errorf("detect project tracer: %s: %w", strings.TrimSpace(string(output)), err)
	}
	return parseBundlerInfoVersion(string(output), requiredGemName)
}

// bundlerInfoRegex matches bundler info output format: "  * gem-name (version [hash])"
// Captures: 1=gem-name, 2=version
var bundlerInfoRegex = regexp.MustCompile(`^\s*\*\s+(\S+)\s+\((\d+\.\d+\.\d+)`)

func parseBundlerInfoVersion(output, gemName string) (version.Version, error) {
	for line := range strings.SplitSeq(output, "\n") {
		matches := bundlerInfoRegex.FindStringSubmatch(line)
		if matches == nil {
			continue
		}

		matchedGem := matches[1]
		if matchedGem != gemName {
			continue
		}

		versionString := matches[2]
		parsed, err := version.Parse(versionString)
		if err != nil {
			return version.Version{}, fmt.Errorf("failed to parse version from bundle info output: %w", err)
		}

		return parsed, nil
	}

	return version.Version{}, fmt.Errorf("unable to find datadog-ci gem version in bundle info output")
}
