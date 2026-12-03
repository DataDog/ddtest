package selection

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

//go:embed scripts/python_runner_catalog.py
var pythonRunnerCatalog string

//go:embed scripts/python_runner_environment.py
var pythonRunnerEnvironment string

type catalogOutput struct {
	bytes.Buffer
	limit     int
	truncated bool
}

func (b *catalogOutput) Write(data []byte) (int, error) {
	n := len(data)
	remaining := b.limit - b.Len()
	if len(data) > remaining {
		data = data[:remaining]
		b.truncated = true
	}
	_, _ = b.Buffer.Write(data)
	return n, nil
}

// discoverPythonRunner lists a supported repository runner without executing its test commands.
func discoverPythonRunner(ctx context.Context, root string, jobs []CICommandJob) ([]byte, error) {
	source, err := os.ReadFile(filepath.Join(root, "scripts/run-tests"))
	if err != nil {
		return nil, fmt.Errorf("runner listing unavailable: %w", err)
	}
	executable := filepath.Join(root, "scripts/run-tests")
	args := []string{"--list", "--all-suites"}
	if bytes.Contains(source, []byte("class TestRunner")) && bytes.Contains(source, []byte("environment.runs[0].command")) {
		directory, err := os.MkdirTemp("", "ddtest-runner-catalog-")
		if err != nil {
			return nil, err
		}
		defer func() { _ = os.RemoveAll(directory) }()
		if err := os.WriteFile(filepath.Join(directory, "ddtest_runner_environment.py"), []byte(pythonRunnerEnvironment), 0600); err != nil {
			return nil, err
		}
		script := filepath.Join(directory, "catalog.py")
		if err := os.WriteFile(script, []byte(pythonRunnerCatalog), 0600); err != nil {
			return nil, err
		}
		executable = filepath.Join(root, "scripts/uv-run-script")
		args = []string{script}
	} else if !bytes.Contains(source, []byte("--list")) || !bytes.Contains(source, []byte("--all-suites")) {
		return nil, fmt.Errorf("runner listing unavailable: unsupported runner interface")
	}
	bounded, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	// no-dd-sa:go-security/command-injection
	cmd := exec.CommandContext(bounded, executable, args...)
	cmd.Dir = root
	input, err := json.Marshal(jobs)
	if err != nil {
		return nil, err
	}
	cmd.Stdin = bytes.NewReader(input)
	output, diagnostic := &catalogOutput{limit: 16 << 20}, &catalogOutput{limit: 64 << 10}
	cmd.Stdout, cmd.Stderr = output, diagnostic
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("runner listing unavailable: %s: %w", strings.TrimSpace(diagnostic.String()), err)
	}
	if output.truncated {
		return nil, fmt.Errorf("runner listing exceeds 16 MiB")
	}
	return output.Bytes(), nil
}
