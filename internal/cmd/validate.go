package cmd

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/DataDog/ddtest/internal/constants"
	"github.com/DataDog/ddtest/internal/validate"
	"github.com/spf13/cobra"
)

const validateURLEnvironmentVariable = "DD_TEST_VALIDATE_URL"

var validateCmd = &cobra.Command{
	Use:   "validate",
	Short: "Validate the current working tree remotely, including uncommitted changes",
	Long: `Sends the repository's HEAD commit, a patch of all uncommitted changes
(staged, unstaged and untracked) and a task list to a remote validation
service, then waits for the result. The service decides which tasks to run;
tasks whose inputs already have a passing result can be reused instead of run
again. Exits 0 when every task passed or was reused.

The service URL comes from --url or ` + validateURLEnvironmentVariable + `. When ` + constants.APIKeyEnvironmentVariable + ` is set,
it is sent in the DD-API-KEY header.`,
	Args: cobra.NoArgs,
	RunE: runValidate,
}

func init() {
	validateCmd.Flags().String("config", ".ddtest/validate.yml", "task list file (relative paths resolve from the current directory)")
	validateCmd.Flags().String("url", os.Getenv(validateURLEnvironmentVariable), "validation service base URL (env "+validateURLEnvironmentVariable+")")
	validateCmd.Flags().Bool("no-wait", false, "submit and print the run link without waiting for the result")
	validateCmd.Flags().Duration("timeout", 30*time.Minute, "maximum time to wait for the run")
	rootCmd.AddCommand(validateCmd)
}

func runValidate(cmd *cobra.Command, _ []string) error {
	cmd.SilenceUsage = true
	out := cmd.OutOrStdout()
	configPath, _ := cmd.Flags().GetString("config")
	url, _ := cmd.Flags().GetString("url")
	noWait, _ := cmd.Flags().GetBool("no-wait")
	timeout, _ := cmd.Flags().GetDuration("timeout")

	if url == "" {
		return errors.New("no validation service: set --url or " + validateURLEnvironmentVariable)
	}
	config, err := os.ReadFile(configPath)
	if err != nil {
		return fmt.Errorf("read task list: %w", err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	source, err := validate.CollectSource(cwd)
	if err != nil {
		return err
	}
	changed := validate.ChangedFiles(source.Patch)
	_, _ = fmt.Fprintf(out, "Validating %s at %s", filepath.Base(source.Root), source.Commit[:12])
	if source.Branch != "" {
		_, _ = fmt.Fprintf(out, " (%s)", source.Branch)
	}
	if len(changed) > 0 {
		_, _ = fmt.Fprintf(out, " with %d uncommitted file(s):\n", len(changed))
		for _, f := range changed {
			_, _ = fmt.Fprintf(out, "  ~ %s\n", f)
		}
	} else {
		_, _ = fmt.Fprintln(out, ", clean working tree")
	}

	ctx := commandContext(cmd)
	client := validate.Client{
		BaseURL: url,
		APIKey:  os.Getenv(constants.APIKeyEnvironmentVariable),
		HTTP:    &http.Client{Timeout: 60 * time.Second, Transport: &http.Transport{Proxy: http.ProxyFromEnvironment}},
	}
	run, link, err := client.Submit(ctx, source, config)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(out, "Run %s: %s\n", run.ID, link)
	for _, t := range run.Tasks {
		switch {
		case t.Status == "cached":
			_, _ = fmt.Fprintf(out, "  ✓ %-16s reused passing result from run %s\n", t.Key, t.CachedFrom.RunID)
		case t.Status == "skipped" && t.Plan != nil:
			_, _ = fmt.Fprintf(out, "  ⤼ %-16s skipped by ddtest plan: %s\n", t.Key, t.Plan.Reason)
		case t.Plan != nil && t.Plan.Candidates > 0:
			_, _ = fmt.Fprintf(out, "  • %-16s scheduled: ddtest plan selected %d of %d test files\n", t.Key, len(t.Plan.RunnableFiles), t.Plan.Candidates)
		default:
			_, _ = fmt.Fprintf(out, "  • %-16s scheduled\n", t.Key)
		}
	}
	if noWait {
		return nil
	}
	if !validate.Terminal[run.Status] {
		waitCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		start := time.Now()
		run, err = client.Wait(waitCtx, run.ID, func(r validate.Run) {
			_, _ = fmt.Fprintf(out, "[%5.0fs] %s:", time.Since(start).Seconds(), r.Status)
			for _, t := range r.Tasks {
				_, _ = fmt.Fprintf(out, " %s=%s", t.Key, t.Status)
			}
			_, _ = fmt.Fprintln(out)
		})
		if err != nil {
			return err
		}
	}
	reused, skipped := 0, 0
	for _, t := range run.Tasks {
		switch t.Status {
		case "cached":
			reused++
		case "skipped":
			skipped++
		}
	}
	_, _ = fmt.Fprintf(out, "Result: %s (%d of %d task(s) reused, %d skipped by ddtest plan)\n", run.Status, reused, len(run.Tasks), skipped)
	if run.Error != "" {
		_, _ = fmt.Fprintln(out, "Error:", run.Error)
	}
	if run.Status != "success" && run.Status != "cached" {
		exitProcess(1)
	}
	return nil
}
