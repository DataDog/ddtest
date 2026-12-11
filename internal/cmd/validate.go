package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/DataDog/ddtest/internal/constants"
	"github.com/DataDog/ddtest/internal/validate"
	"github.com/spf13/cobra"
)

const (
	validateURLEnvironmentVariable  = "DD_TEST_VALIDATE_URL"
	ddciURLEnvironmentVariable      = "DD_TEST_DDCI_URL"
	ddciTokenCmdEnvironmentVariable = "DD_TEST_DDCI_TOKEN_CMD"
)

var validateCmd = &cobra.Command{
	Use:   "validate",
	Short: "Validate the current working tree remotely, including uncommitted changes",
	Long: `Sends the repository's HEAD commit, a patch of all uncommitted changes
(staged, unstaged and untracked) and a task list to a remote validation
service, then waits for the result. The service decides which tasks to run;
tasks whose inputs already have a passing result can be reused instead of run
again. Exits 0 when every task passed or was reused.

The service URL comes from --url or ` + validateURLEnvironmentVariable + `. When ` + constants.APIKeyEnvironmentVariable + ` is set,
it is sent in the DD-API-KEY header.

With --ddci, the change goes to DDCI instead: change analysis picks the tasks
and every task engine runs, so --config is not used. DDCI reads commits from
the Git host, so HEAD plus the uncommitted changes is committed (without
touching your branch or index) and pushed to a temporary branch on origin. A
clean HEAD that is already the tip of its branch on origin is not pushed.
The DDCI MCP endpoint comes from --ddci-url or ` + ddciURLEnvironmentVariable + `, and the
bearer token from the command in --ddci-token-cmd or ` + ddciTokenCmdEnvironmentVariable + `.`,
	Args: cobra.NoArgs,
	RunE: runValidate,
}

func init() {
	validateCmd.Flags().String("config", ".ddtest/validate.yml", "task list file (relative paths resolve from the current directory)")
	validateCmd.Flags().String("url", os.Getenv(validateURLEnvironmentVariable), "validation service base URL (env "+validateURLEnvironmentVariable+")")
	validateCmd.Flags().Bool("no-wait", false, "submit and print the run link without waiting for the result")
	validateCmd.Flags().Duration("timeout", 30*time.Minute, "maximum time to wait for the run")
	validateCmd.Flags().Bool("ddci", false, "trigger a DDCI change request instead of using the validation service")
	validateCmd.Flags().String("ddci-url", os.Getenv(ddciURLEnvironmentVariable), "DDCI MCP endpoint (env "+ddciURLEnvironmentVariable+")")
	validateCmd.Flags().String("ddci-token-cmd", os.Getenv(ddciTokenCmdEnvironmentVariable), "shell command that prints a bearer token for --ddci-url (env "+ddciTokenCmdEnvironmentVariable+")")
	validateCmd.Flags().String("base", "", "with --ddci, base commit of the change (default: merge base with origin's default branch)")
	validateCmd.Flags().String("push-branch", "", "with --ddci, branch that receives the commit (default: ddtest-validate/<commit>)")
	rootCmd.AddCommand(validateCmd)
}

func runValidate(cmd *cobra.Command, _ []string) error {
	cmd.SilenceUsage = true
	out := cmd.OutOrStdout()
	configPath, _ := cmd.Flags().GetString("config")
	url, _ := cmd.Flags().GetString("url")
	noWait, _ := cmd.Flags().GetBool("no-wait")
	timeout, _ := cmd.Flags().GetDuration("timeout")
	useDDCI, _ := cmd.Flags().GetBool("ddci")

	var config []byte
	if useDDCI {
		if u, _ := cmd.Flags().GetString("ddci-url"); u == "" {
			return errors.New("no DDCI endpoint: set --ddci-url or " + ddciURLEnvironmentVariable)
		}
	} else {
		if url == "" {
			return errors.New("no validation service: set --url or " + validateURLEnvironmentVariable)
		}
		var err error
		if config, err = os.ReadFile(configPath); err != nil {
			return fmt.Errorf("read task list: %w", err)
		}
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
	if useDDCI {
		return runValidateDDCI(ctx, cmd, source, noWait, timeout)
	}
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

func runValidateDDCI(ctx context.Context, cmd *cobra.Command, source validate.Source, noWait bool, timeout time.Duration) error {
	out := cmd.OutOrStdout()
	ddciURL, _ := cmd.Flags().GetString("ddci-url")
	tokenCmd, _ := cmd.Flags().GetString("ddci-token-cmd")
	base, _ := cmd.Flags().GetString("base")
	pushBranch, _ := cmd.Flags().GetString("push-branch")

	change, err := validate.PrepareChange(source, base, pushBranch)
	if err != nil {
		return err
	}
	if change.Pushed {
		_, _ = fmt.Fprintf(out, "Pushed %s to %s/%s:%s\n", change.Head[:12], change.Owner, change.Repo, change.Branch)
	}
	_, _ = fmt.Fprintf(out, "Triggering DDCI for %s/%s %s..%s on %s\n", change.Owner, change.Repo, change.Base[:12], change.Head[:12], change.Branch)

	client := &validate.DDCIClient{
		URL:   ddciURL,
		Token: cachedTokenCommand(tokenCmd, 10*time.Minute),
		HTTP:  &http.Client{Timeout: 60 * time.Second, Transport: &http.Transport{Proxy: http.ProxyFromEnvironment}},
	}
	req, err := client.Trigger(ctx, change)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(out, "DDCI request %s: %s\n", req.ID, req.URL)
	if noWait {
		return nil
	}
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start := time.Now()
	req, err = client.Wait(waitCtx, req.ID, 10*time.Second, func(r validate.DDCIRequest) {
		_, _ = fmt.Fprintf(out, "[%5.0fs] %s\n", time.Since(start).Seconds(), r.Status)
	})
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(out, "Result: %s\n", req.Status)
	if req.Status != "SUCCESS" {
		exitProcess(1)
	}
	return nil
}

// cachedTokenCommand runs command with sh -c and reuses its output for ttl.
// An empty command sends no token.
func cachedTokenCommand(command string, ttl time.Duration) func(context.Context) (string, error) {
	if command == "" {
		return nil
	}
	var token string
	var fetched time.Time
	return func(ctx context.Context) (string, error) {
		if token != "" && time.Since(fetched) < ttl {
			return token, nil
		}
		var stderr bytes.Buffer
		c := exec.CommandContext(ctx, "sh", "-c", command)
		c.Stderr = &stderr
		output, err := c.Output()
		if err != nil {
			return "", fmt.Errorf("%s: %w: %s", command, err, strings.TrimSpace(stderr.String()))
		}
		token, fetched = strings.TrimSpace(string(output)), time.Now()
		return token, nil
	}
}
