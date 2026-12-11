// Package selection decides which CI test commands can skip. It collects each
// command as CI runs it into an inventory, and decides from inventories with
// suite-level or test-level Test Impact Analysis, in the same process or another one.
package selection

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/DataDog/ddtest/internal/framework"
	"github.com/DataDog/ddtest/internal/platform"
	"github.com/DataDog/ddtest/internal/settings"
	"github.com/DataDog/ddtest/internal/telemetry"
	"github.com/DataDog/ddtest/internal/utils"
)

// staleInventory marks a command, and its job, that runs because a file changed since its inventory's commit can
// change what the command collects. The inventory's keys still match, so the caller collects it again.
const staleInventory = "stale"

type commandSelection struct {
	CatalogCommand
	Job               string   `json:"job"`
	Decision          string   `json:"decision"`
	Reason            string   `json:"reason"`
	RunnableFiles     []string `json:"runnable_files"`
	UnskippableSuites int      `json:"unskippable_suites,omitempty"`
	// Inventory is staleInventory when the command's inventory is stale, or empty.
	Inventory string `json:"inventory,omitempty"`
}

type jobSelection struct {
	CICommandJob
	Decision string   `json:"decision"`
	Reason   string   `json:"reason"`
	Commands []string `json:"commands"`
	// Inventory is staleInventory when the inventory of one of the job's commands is stale, or empty.
	Inventory string `json:"inventory,omitempty"`
}

type catalogSelection struct {
	SchemaVersion int                `json:"schema_version"`
	RepositoryURL string             `json:"repository_url"`
	SHA           string             `json:"sha"`
	TestLevel     string             `json:"test_level"`
	Commands      []commandSelection `json:"commands"`
	Jobs          []jobSelection     `json:"jobs"`
	Unresolved    []string           `json:"unresolved,omitempty"`
}

// Options configures one selection or collection.
type Options struct {
	// Output is the file that receives the decisions, or the inventory.
	Output string
	// TestSkippingLevel is an explicit skipping level, or empty to use the command's environment.
	TestSkippingLevel settings.TestSkippingLevel
	// Job names the collected job and its command, or empty to name both after the framework.
	Job string
	// EnvHash is the CI job's environment hash, such as the one a test matrix runner computes, or empty.
	EnvHash string
	// LockFiles are the lock files the job installs from, or empty to detect the platform's lock files.
	LockFiles []string
	// Image is the digest of the image the job runs in, or empty to read it from the CI provider.
	Image string
}

// Selector collects the commands of a project and decides which can skip.
type Selector struct {
	platform        platform.Platform
	framework       framework.Framework
	telemetryClient telemetry.Client
}

// New returns a Selector for the selected platform and framework.
func New(p platform.Platform, fw framework.Framework, telemetryClient telemetry.Client) *Selector {
	return &Selector{platform: p, framework: fw, telemetryClient: telemetryClient}
}

// Select collects the project's test command, decides whether it can skip, and writes the decisions to
// options.Output and to out. It decides from the same inventory that Collect writes. A failure leaves an existing
// output file unchanged.
func (s *Selector) Select(ctx context.Context, options Options, out io.Writer) error {
	inventory, err := s.collectCommand(ctx, options, s.projectCommand(options), collectionEnviron())
	if err != nil {
		return err
	}
	selection, err := decideInventories(ctx, []Inventory{inventory}, true, nil, nil, s.telemetryClient)
	if err != nil {
		return err
	}
	return write(out, options.Output, selection)
}

// SelectCommands collects every command of a commands file, each with its job's env, decides which can skip, and
// writes the decisions to options.Output and to out. A job skips only when all its commands can. A failure leaves
// an existing output file unchanged.
func (s *Selector) SelectCommands(ctx context.Context, options Options, commands []CallerCommand, out io.Writer) error {
	environ := collectionEnviron()
	inventories := make([]Inventory, 0, len(commands))
	for _, command := range commands {
		inventory, err := s.callerCommandInventory(ctx, options, command, environ, s.collectCommand)
		if err != nil {
			return fmt.Errorf("command %q: %w", command.ID, err)
		}
		inventories = append(inventories, inventory)
	}
	selection, err := decideInventories(ctx, inventories, true, nil, nil, s.telemetryClient)
	if err != nil {
		return err
	}
	return write(out, options.Output, selection)
}

// CollectedCommand names one inventory CollectCommands wrote.
type CollectedCommand struct {
	ID   string        `json:"id"`
	Job  string        `json:"job"`
	File string        `json:"file"`
	Keys InventoryKeys `json:"keys"`
}

// CollectCommands collects every command of a commands file, each with its job's env, and writes one gzipped
// inventory per command to outputDir as <id>.json.gz. It writes the list of inventories and their keys to out. It
// uploads git metadata as Collect does. A failure writes no inventory.
func (s *Selector) CollectCommands(ctx context.Context, options Options, commands []CallerCommand, outputDir string, out io.Writer) error {
	environ := collectionEnviron()
	uploaded, restore := startGitMetadataUpload()
	defer restore()
	inventories := make([]Inventory, 0, len(commands))
	for _, command := range commands {
		inventory, err := s.callerCommandInventory(ctx, options, command, environ, s.collectCommand)
		if err != nil {
			waitGitMetadataUpload(uploaded)
			return fmt.Errorf("command %q: %w", command.ID, err)
		}
		inventories = append(inventories, inventory)
	}
	waitGitMetadataUpload(uploaded)
	collected := make([]CollectedCommand, 0, len(inventories))
	for _, inventory := range inventories {
		file := filepath.Join(outputDir, inventory.CommandID+".json.gz")
		if err := writeInventory(file, inventory); err != nil {
			return err
		}
		collected = append(collected, CollectedCommand{ID: inventory.CommandID, Job: inventory.Identity.Job, File: file, Keys: inventory.Keys})
	}
	return write(out, "", collected)
}

// FingerprintedCommand names the keys of one command FingerprintCommands fingerprinted.
type FingerprintedCommand struct {
	ID   string        `json:"id"`
	Job  string        `json:"job"`
	Keys InventoryKeys `json:"keys"`
}

// Fingerprint computes the keys of the inventory Collect writes for the project's test command, in the same
// environment, and writes them to out. It runs the probes and reads the files Collect hashes, but not the command,
// so it collects no tests. It fails where the keys could differ from collect's: when a probe fails, or the command
// would install its environment as it starts. It writes no file and sends nothing to Datadog, and the probes never
// see DD_API_KEY.
func (s *Selector) Fingerprint(ctx context.Context, options Options, out io.Writer) error {
	defer withoutAPIKey()()
	inventory, err := s.fingerprintCommand(ctx, options, s.projectCommand(options), collectionEnviron())
	if err != nil {
		return err
	}
	return write(out, "", inventory.Keys)
}

// FingerprintCommands computes the keys of the inventories CollectCommands writes for every command of a commands
// file, each with its job's env, and writes the list to out. It fails as Fingerprint does, for any command. It
// writes no file and sends nothing to Datadog, and the probes never see DD_API_KEY.
func (s *Selector) FingerprintCommands(ctx context.Context, options Options, commands []CallerCommand, out io.Writer) error {
	defer withoutAPIKey()()
	environ := collectionEnviron()
	fingerprinted := make([]FingerprintedCommand, 0, len(commands))
	for _, command := range commands {
		inventory, err := s.callerCommandInventory(ctx, options, command, environ, s.fingerprintCommand)
		if err != nil {
			return fmt.Errorf("command %q: %w", command.ID, err)
		}
		fingerprinted = append(fingerprinted, FingerprintedCommand{ID: inventory.CommandID, Job: inventory.Identity.Job, Keys: inventory.Keys})
	}
	return write(out, "", fingerprinted)
}

// Collect collects the project's test command, writes its inventory to options.Output as gzipped JSON, and
// writes the inventory's keys to out. With a Datadog API key, it also uploads the checkout's git metadata, which
// select needs and can't upload without the checkout; the collected command never gets the key. Without one, it
// sends nothing to Datadog. A failure leaves an existing inventory unchanged.
func (s *Selector) Collect(ctx context.Context, options Options, out io.Writer) error {
	environ := collectionEnviron()
	uploaded, restore := startGitMetadataUpload()
	defer restore()
	inventory, err := s.collectCommand(ctx, options, s.projectCommand(options), environ)
	waitGitMetadataUpload(uploaded)
	if err != nil {
		return err
	}
	if err := writeInventory(options.Output, inventory); err != nil {
		return err
	}
	return write(out, "", inventory.Keys)
}

// InventoryOptions configures a selection from inventories.
type InventoryOptions struct {
	// Inventories are the inventory files that collect wrote.
	Inventories []string
	// Output is the file that receives the decisions.
	Output string
	// ChangedFiles is a file that lists the paths changed between the inventories' commits and the selected
	// commit, one per line, or empty when the changes are unknown; an earlier commit's inventory then can't skip.
	ChangedFiles string
}

// SelectInventories decides from inventories that collect wrote, without a checkout, and writes the decisions to
// options.Output and to out. An inconsistent inventory is an error, and an existing output file is left unchanged.
func SelectInventories(ctx context.Context, options InventoryOptions, out io.Writer, telemetryClient telemetry.Client) error {
	// Inventory paths are relative to the collected repository's root, wherever this process runs.
	utils.IgnoreCwdSubdirPrefix()
	read, unknownJobs, err := readInventories(options.Inventories)
	if err != nil {
		return err
	}
	changed, err := readChangedFiles(options.ChangedFiles)
	if err != nil {
		return err
	}
	selection, err := decideInventories(ctx, read, false, changed, unknownJobs, telemetryClient)
	if err != nil {
		return err
	}
	return write(out, options.Output, selection)
}

// readChangedFiles reads the changed paths listed in file, separated by NUL bytes as git diff --name-only -z writes
// them, or else one per line. Without -z, git quotes a path with unusual characters, so a quoted line is decoded;
// with it, paths are as they are, newlines included. It returns nil without a file, when the changes are unknown.
func readChangedFiles(file string) ([]string, error) {
	if file == "" {
		return nil, nil
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("read changed files: %w", err)
	}
	content, delimiter := string(data), "\n"
	nulDelimited := strings.ContainsRune(content, 0)
	if nulDelimited {
		delimiter = "\x00"
	}
	changed := []string{}
	for _, line := range strings.Split(content, delimiter) {
		if !nulDelimited {
			line = strings.TrimSuffix(line, "\r")
			if strings.HasPrefix(line, `"`) {
				unquoted, err := strconv.Unquote(line)
				if err != nil {
					return nil, fmt.Errorf("read changed files: decode %s: %w", line, err)
				}
				line = unquoted
			}
		}
		if path := utils.NormalizePath(line); path != "" {
			changed = append(changed, path)
		}
	}
	return changed, nil
}

func write(out io.Writer, output string, selection any) error {
	data, err := json.MarshalIndent(selection, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if output != "" {
		if err := os.MkdirAll(filepath.Dir(output), 0755); err != nil {
			return err
		}
		if err := os.WriteFile(output, data, 0644); err != nil {
			return err
		}
	}
	_, err = out.Write(data)
	return err
}
