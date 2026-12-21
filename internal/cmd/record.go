package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"path/filepath"
	"strings"

	"github.com/DataDog/ddtest/internal/constants"
	"github.com/DataDog/ddtest/internal/offlineagent"
	"github.com/DataDog/ddtest/internal/settings"
	"github.com/spf13/cobra"
)

const defaultRecordListen = "127.0.0.1:0"

var recordCmd = &cobra.Command{
	Use:   "record",
	Short: "Serve the payload recorder until stopped, for tests that a launcher other than ddtest run starts",
	Long: `Serves the payload recorder that ddtest run --record-payloads starts, on its own, until it gets SIGTERM or SIGINT. Use it when your CI job starts the tests with its own launcher, such as tox, riot or a wrapper script, instead of ddtest run.

The recorder stands in for the Datadog Agent. Point the tests' tracing library at it with DD_TRACE_AGENT_URL, and set DD_CIVISIBILITY_AGENTLESS_ENABLED=false. It saves the Test Optimization payloads as files under --payloads-dir, in tests/, coverage/ and telemetry/. It answers the libraries' configuration requests from the plan's HTTP cache in --plan-dir, or with every feature off, and it answers git uploads as if Datadog already had the commits.

record logs "Offline agent listening" with the address it listens on, and prints its agent URL on stdout. On SIGTERM or SIGINT, it stops accepting requests, waits up to 30 seconds for the payloads in progress, and exits 0. It exits 1 when a payload could not be saved.

With --upstream, it forwards every request that it doesn't record, such as the tests' own traces, to that agent. By default it forwards nothing and turns those requests down.`,
	Args: cobra.NoArgs,
	Run:  runRecordCommand,
}

func addRecordFlags(cmd *cobra.Command) {
	cmd.Flags().String("payloads-dir", "", "Save the Test Optimization payloads as files in this directory (required)")
	cmd.Flags().String("listen", defaultRecordListen, "TCP address to listen on, host:port; port 0 picks a free port")
	cmd.Flags().String("plan-dir", constants.PlanDirectory, "The plan's directory, whose cache/http holds the configuration answers; a missing cache turns every feature off")
	cmd.Flags().String("upstream", settings.RecordPayloadsNoUpstream, "The agent that gets every request the recorder doesn't record: an agent's URL (http://host:port, https://host:port or unix:///path), or none")
}

func runRecordCommand(cmd *cobra.Command, _ []string) {
	if err := runRecord(commandContext(cmd), cmd, cmd.OutOrStdout()); err != nil {
		slog.Error("Recorder failed", "error", err)
		exitProcess(1)
		return
	}
}

// runRecord serves the offline agent until ctx is done, then waits for the
// payloads in progress.
func runRecord(ctx context.Context, cmd *cobra.Command, out io.Writer) error {
	payloadsDir := selectFlag(cmd, "payloads-dir")
	if payloadsDir == "" {
		return errors.New("--payloads-dir is required")
	}
	upstream, err := recordUpstream(selectFlag(cmd, "upstream"))
	if err != nil {
		return err
	}
	if err := offlineagent.PreparePayloadsDir(payloadsDir); err != nil {
		return err
	}
	listener, err := net.Listen("tcp", selectFlag(cmd, "listen"))
	if err != nil {
		return fmt.Errorf("listen for payloads: %w", err)
	}
	server := offlineagent.Serve(listener, offlineagent.Config{
		PayloadsDir:  payloadsDir,
		HTTPCacheDir: filepath.Join(selectFlag(cmd, "plan-dir"), "cache", "http"),
		Upstream:     upstream,
	})
	forwarding := settings.RecordPayloadsNoUpstream
	if upstream != nil {
		forwarding = upstream.Redacted()
	}
	slog.Info("Offline agent listening", "address", listener.Addr().String(), "agent_url", server.URL(), "payloads_dir", payloadsDir, "upstream", forwarding)
	if _, err := fmt.Fprintln(out, server.URL()); err != nil {
		slog.Warn("Could not print the recorder's agent URL", "error", err)
	}

	<-ctx.Done()
	stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), offlineagent.StopTimeout)
	defer cancel()
	if err := server.Stop(stopCtx); err != nil {
		return err
	}
	slog.Info("Saved the Test Optimization payloads")
	return nil
}

// recordUpstream is --upstream's agent, or nil for none.
func recordUpstream(value string) (*url.URL, error) {
	switch value = strings.TrimSpace(value); value {
	case "", settings.RecordPayloadsNoUpstream:
		return nil, nil
	}
	upstream, err := offlineagent.ParseUpstream(value)
	if err != nil {
		return nil, fmt.Errorf("--upstream must be none or an agent's URL: %w", err)
	}
	return upstream, nil
}
