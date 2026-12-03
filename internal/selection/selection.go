// Package selection decides which CI test commands can skip. It collects each
// command as CI runs it and asks suite-level Test Impact Analysis about the
// collected suites.
package selection

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"

	"github.com/DataDog/ddtest/internal/framework"
	"github.com/DataDog/ddtest/internal/platform"
	"github.com/DataDog/ddtest/internal/settings"
	"github.com/DataDog/ddtest/internal/telemetry"
)

type commandSelection struct {
	CatalogCommand
	Job               string   `json:"job"`
	Decision          string   `json:"decision"`
	Reason            string   `json:"reason"`
	RunnableFiles     []string `json:"runnable_files"`
	UnskippableSuites int      `json:"unskippable_suites,omitempty"`
}

type jobSelection struct {
	CICommandJob
	Decision string   `json:"decision"`
	Reason   string   `json:"reason"`
	Commands []string `json:"commands"`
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

// Options configures one selection.
type Options struct {
	// Output is the file that receives the decisions.
	Output string
	// TestSkippingLevel is an explicit skipping level, or empty to use the command's environment.
	TestSkippingLevel settings.TestSkippingLevel
	// CIProvider and CIConfig select the jobs of an expanded CI configuration instead of the project command.
	CIProvider string
	CIConfig   string
}

// Selector decides which commands of a project can skip.
type Selector struct {
	platform        platform.Platform
	framework       framework.Framework
	telemetryClient telemetry.Client
}

// New returns a Selector for the selected platform and framework. CI selection finds its own
// environments and takes nil for both.
func New(p platform.Platform, fw framework.Framework, telemetryClient telemetry.Client) *Selector {
	return &Selector{platform: p, framework: fw, telemetryClient: telemetryClient}
}

// Select collects the project's test command, or the CI configuration's commands, decides which
// can skip, and writes the decisions to options.Output and to out. A failure leaves an existing
// output file unchanged.
func (s *Selector) Select(ctx context.Context, options Options, out io.Writer) error {
	plannerEnv := plannerEnvironment()
	var catalog CommandCatalog
	var err error
	if options.CIConfig != "" {
		telemetry.RecordCLICommandAttributes(s.telemetryClient, telemetry.CLICommandAttributes{
			Platform: "python", Framework: "pytest", TestSkippingMode: "suite",
		})
		catalog, err = discoverCI(ctx, options.CIProvider, options.CIConfig)
		if err == nil {
			err = collectCICommands(ctx, &catalog, plannerEnv)
		}
	} else {
		catalog, err = s.collectProjectCommand(ctx, options.TestSkippingLevel)
	}
	if err != nil {
		return err
	}
	selection, err := selectCatalogCommands(ctx, catalog, plannerEnv, s.telemetryClient)
	if err != nil {
		return err
	}
	return write(out, options.Output, selection)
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
