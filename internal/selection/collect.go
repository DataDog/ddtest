package selection

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/DataDog/ddtest/internal/buildinfo"
	"github.com/DataDog/ddtest/internal/constants"
	"github.com/DataDog/ddtest/internal/environment"
	"github.com/DataDog/ddtest/internal/framework"
	"github.com/DataDog/ddtest/internal/git"
	"github.com/DataDog/ddtest/internal/platform"
	"github.com/DataDog/ddtest/internal/runmetadata"
	"github.com/DataDog/ddtest/internal/settings"
	"github.com/DataDog/ddtest/internal/telemetry"
	"github.com/DataDog/ddtest/internal/testoptimization"
)

// CommandPlatform is what a platform provides so select can collect its test commands: whether a command runs
// a framework, the environment name and skipping level the command's workers report, and the runtime tags of the
// interpreter the command runs. Python implements it; another platform joins select by implementing it.
type CommandPlatform interface {
	platform.Platform
	CommandEnvironmentName() string
	CommandTestSkippingLevel(override settings.TestSkippingLevel) settings.TestSkippingLevel
	CommandConfigurations(ctx context.Context, argv []string) (map[string]string, error)
	RunsFramework(name string, argv []string) bool
}

// CommandFramework is what a framework provides so select can collect its commands: it collects the tests a
// command runs without running them. A framework that implements it must also be listed in decisionFramework.
type CommandFramework interface {
	framework.Framework
	framework.CommandDiscoverer
}

func (s *Selector) collectProjectCommand(ctx context.Context, options Options) (Inventory, error) {
	mode := options.TestSkippingLevel
	commandPlatform, ok := s.platform.(CommandPlatform)
	if !ok {
		return Inventory{}, fmt.Errorf("select does not support platform %q", s.platform.Name())
	}
	collector, ok := s.framework.(CommandFramework)
	if !ok {
		return Inventory{}, fmt.Errorf("select does not support framework %q", s.framework.Name())
	}
	fw := s.framework
	telemetry.RecordCLICommandAttributes(s.telemetryClient, telemetry.CLICommandAttributes{
		Platform:         s.platform.Name(),
		Framework:        fw.Name(),
		TestSkippingMode: commandPlatform.CommandTestSkippingLevel(mode).String(),
	})
	checkout, err := repositoryCheckout()
	if err != nil {
		return Inventory{}, err
	}
	executable, args := fw.Command()
	argv := append([]string{executable}, args...)
	identity := collectionIdentity()
	job := options.Job
	if job == "" {
		job = fw.Name()
	}
	command := InventoryCommand{ID: job, Argv: argv, Cwd: ".", Framework: fw.Name(),
		Service: runmetadata.ResolveServiceName(checkout.RepositoryURL), Env: commandPlatform.CommandEnvironmentName(),
		TestLevel: commandPlatform.CommandTestSkippingLevel(mode).String(), Identity: identity, Errors: []string{}}
	if !commandPlatform.RunsFramework(fw.Name(), argv) {
		command.Errors = append(command.Errors, "command planning requires a "+fw.Name()+" invocation")
	} else if reason := suitePlanningPolicy(identity); reason != "" {
		command.Errors = append(command.Errors, reason)
	} else {
		collected, collectErr := collector.DiscoverCommand(ctx, argv, framework.RuntimeOptions{})
		if collectErr != nil {
			if settings.GetStrictDiscovery() {
				return Inventory{}, fmt.Errorf("full discovery failed: %w", collectErr)
			}
			command.Errors = append(command.Errors, "full discovery failed: "+collectErr.Error())
		} else {
			tags, configErr := commandPlatform.CommandConfigurations(ctx, argv)
			if configErr != nil {
				command.Errors = append(command.Errors, "runtime configuration unavailable: "+configErr.Error())
			}
			command.Configurations = tags
			command.Tests = collected
			if len(collected) == 0 {
				command.Errors = append(command.Errors, "full discovery returned no tests")
			}
			command.UnskippableFiles = unskippableFiles(fw, candidateTestFiles(collected))
			if settings.GetStrictDiscovery() && len(command.Errors) > 0 {
				return Inventory{}, fmt.Errorf("%s", strings.Join(command.Errors, "; "))
			}
		}
	}
	command.Complete = len(command.Errors) == 0
	return Inventory{
		SchemaVersion: InventorySchemaVersion,
		Producer:      InventoryProducer{Name: "ddtest", Version: buildinfo.CurrentVersion(), CreatedAt: time.Now().UTC().Format(time.RFC3339)},
		Source:        "project",
		Git:           checkout.Tags,
		Jobs:          []InventoryJob{{Name: job, Unresolved: []string{}, Commands: []InventoryCommand{command}}},
	}, ctx.Err()
}

// collectionIdentity reads the allowlisted variables of the collection environment.
func collectionIdentity() map[string]string {
	identity := map[string]string{}
	for _, key := range inventoryIdentityVariables {
		if value, exists := os.LookupEnv(key); exists {
			identity[key] = value
		}
	}
	return identity
}

func majorMinor(version string) string {
	parts := strings.Split(version, ".")
	if len(parts) >= 2 {
		return strings.Join(parts[:2], ".")
	}
	return version
}

// unskippableFiles runs the source checks for unskippable markers where the sources are, at collection.
func unskippableFiles(fw framework.Framework, files []string) []string {
	marked := []string{}
	for _, file := range files {
		if fw.HasUnskippableMarker(file) {
			marked = append(marked, file)
		}
	}
	return marked
}

// candidateTestFiles are the source files of the collected tests, sorted.
func candidateTestFiles(tests []testoptimization.Test) []string {
	files := map[string]bool{}
	for _, test := range tests {
		if test.SuiteSourceFile != "" {
			files[test.SuiteSourceFile] = true
		}
	}
	return append([]string{}, slices.Sorted(maps.Keys(files))...)
}

// collectedCheckout is the checkout a collection reads: its git values as requests send them.
type collectedCheckout struct {
	RepositoryURL string
	Tags          map[string]string
}

// repositoryCheckout reads the checkout identity requests use, and requires the repository root.
func repositoryCheckout() (collectedCheckout, error) {
	metadata, err := git.GetLocalGitData()
	if err != nil {
		return collectedCheckout{}, fmt.Errorf("read checkout metadata: %w", err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return collectedCheckout{}, err
	}
	sourceRoot, err := filepath.EvalSymlinks(metadata.SourceRoot)
	if err != nil {
		return collectedCheckout{}, err
	}
	cwd, err = filepath.EvalSymlinks(cwd)
	if err != nil {
		return collectedCheckout{}, err
	}
	if cwd != sourceRoot {
		return collectedCheckout{}, fmt.Errorf("run select from the repository root")
	}

	selected := environment.GetGitCheckoutTags()
	tags := map[string]string{}
	for _, key := range inventoryGitTags {
		tags[key] = selected[key]
	}
	return collectedCheckout{RepositoryURL: tags[constants.GitRepositoryURL], Tags: tags}, nil
}

// gitMetadataUploadTimeout bounds how long collection waits for the git metadata upload, as plan does.
const gitMetadataUploadTimeout = time.Minute

// startGitMetadataUpload uploads the checkout's git metadata, while collection runs, when a Datadog API key is set.
// The upload takes its connection first; then DD_API_KEY leaves the process environment, so the commands
// collection runs, which run repository code, never see the key. The returned channel closes when the upload ends,
// and restore puts DD_API_KEY back. A failed upload is a warning, as it is for plan.
func startGitMetadataUpload() (done <-chan struct{}, restore func()) {
	finished := make(chan struct{})
	apiKey, exists := os.LookupEnv(constants.APIKeyEnvironmentVariable)
	if apiKey == "" {
		slog.Debug("No Datadog API key; collect uploads no git metadata")
		close(finished)
		return finished, func() {}
	}
	client := testoptimization.NewTestOptimizationClient()
	connected := client.Connect()
	_ = os.Unsetenv(constants.APIKeyEnvironmentVariable)
	restore = func() {
		if exists {
			_ = os.Setenv(constants.APIKeyEnvironmentVariable, apiKey)
		}
	}
	if !connected {
		slog.Warn("Failed to upload git metadata: no Datadog connection")
		close(finished)
		return finished, restore
	}
	go func() {
		defer close(finished)
		bytes, err := client.UploadRepositoryChanges()
		if err != nil {
			slog.Warn("Failed to upload git metadata", "error", err)
			return
		}
		slog.Debug("Uploaded git metadata", "bytes", bytes)
	}()
	return finished, restore
}

func waitGitMetadataUpload(done <-chan struct{}) {
	select {
	case <-done:
	case <-time.After(gitMetadataUploadTimeout):
		slog.Warn("Timed out waiting for the git metadata upload")
	}
}
