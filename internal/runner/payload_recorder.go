package runner

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/DataDog/ddtest/internal/constants"
	"github.com/DataDog/ddtest/internal/errcode"
	"github.com/DataDog/ddtest/internal/ext"
	"github.com/DataDog/ddtest/internal/offlineagent"
	"github.com/DataDog/ddtest/internal/settings"
)

const payloadRecorderStopTimeout = 30 * time.Second

// payloadRecorder lets the workers of one run save their Test Optimization
// payloads as files: it serves the offline agent on a free local port and
// points the workers' tracing libraries at it.
type payloadRecorder struct {
	server *offlineagent.Server
	// url is the workers' DD_TRACE_AGENT_URL: the server's, with localhost
	// as its host when the upstream agent's is.
	url string
}

// startPayloadRecorder serves the agent on a free 127.0.0.1 port; with
// upstream, it forwards there every request that isn't Test Optimization's.
func startPayloadRecorder(payloadsDir string, upstream *url.URL) (*payloadRecorder, error) {
	// Fail before running any test, rather than lose every payload.
	if err := offlineagent.PreparePayloadsDir(payloadsDir); err != nil {
		return nil, errcode.WithCode(errcode.RunPayloadRecorderFailed, err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, errcode.WithCode(errcode.RunPayloadRecorderFailed, fmt.Errorf("listen for the workers' payloads: %w", err))
	}
	recorder := &payloadRecorder{
		server: offlineagent.Serve(listener, offlineagent.Config{PayloadsDir: payloadsDir, HTTPCacheDir: constants.HTTPCacheDir, Upstream: upstream}),
	}
	recorder.url = recorder.server.URL()
	if upstream != nil && upstream.Scheme == "http" && upstream.Hostname() == "localhost" {
		// A test that derives another endpoint from the agent's host, such
		// as an OTLP one, gets localhost as without the recorder.
		_, port, _ := net.SplitHostPort(listener.Addr().String())
		recorder.url = "http://" + net.JoinHostPort("localhost", port)
	}
	forwarding := "none"
	if upstream != nil {
		forwarding = upstream.Redacted()
	}
	slog.Info("Recording Test Optimization payloads as files", "payloads_dir", payloadsDir, "agent_url", recorder.url, "upstream", forwarding)
	return recorder, nil
}

// The variables a tracing library takes its agent from, in the order it
// reads them, and the agent's port without one.
const (
	agentURLEnv      = "DD_TRACE_AGENT_URL"
	agentHostEnv     = "DD_AGENT_HOST"
	agentPortEnv     = "DD_TRACE_AGENT_PORT"
	defaultAgentPort = "8126"
	// payloadsInFilesEnv turns on the libraries' own payload files, which
	// would write the payloads past the recorder.
	payloadsInFilesEnv = "DD_TEST_OPTIMIZATION_PAYLOADS_IN_FILES"
)

// payloadsUpstream is the agent the recorder forwards the workers' other
// requests to: setting's URL, nothing for settings.RecordPayloadsNoUpstream,
// and otherwise the agent the workers would have reached without the
// recorder (workerAgent).
func payloadsUpstream(setting string, workerEnv map[string]string) (*url.URL, error) {
	switch setting = strings.TrimSpace(setting); setting {
	case settings.RecordPayloadsNoUpstream:
		return nil, nil
	case "":
		return workerAgent(workerEnv), nil
	}
	upstream, err := offlineagent.ParseUpstream(setting)
	if err != nil {
		return nil, errcode.WithCode(errcode.RunPayloadRecorderFailed, fmt.Errorf("record_payloads_upstream must be none or an agent's URL: %w", err))
	}
	return upstream, nil
}

// workerAgent is the agent a worker's environment names, --worker-env's
// over the process's: DD_TRACE_AGENT_URL, or DD_AGENT_HOST and
// DD_TRACE_AGENT_PORT, localhost and 8126 for the one left out; nil when
// neither is set, when --worker-env gives each worker its own agent, or for
// a URL no tracing library could take, which it says.
func workerAgent(workerEnv map[string]string) *url.URL {
	lookup := func(name string) string {
		if value, ok := workerEnv[name]; ok {
			return strings.TrimSpace(value)
		}
		return strings.TrimSpace(os.Getenv(name))
	}
	agentURL := lookup(agentURLEnv)
	if agentURL == "" {
		host, port := lookup(agentHostEnv), lookup(agentPortEnv)
		if host == "" && port == "" {
			return nil
		}
		if host == "" {
			host = "localhost"
		}
		if port == "" {
			port = defaultAgentPort
		}
		agentURL = "http://" + net.JoinHostPort(host, port)
	}
	// Only the variables the libraries read: DD_TRACE_AGENT_URL hides the
	// other two.
	if strings.Contains(agentURL, nodeIndexPlaceholder) || strings.Contains(agentURL, workerIndexPlaceholder) {
		slog.Warn("The workers' environment names an agent per worker; the recorder forwards nothing")
		return nil
	}
	upstream, err := offlineagent.ParseUpstream(agentURL)
	if err != nil {
		slog.Warn("The workers' agent isn't one the recorder can forward to; it forwards nothing", "error", err)
		return nil
	}
	return upstream
}

// pointWorkers sends the workers' payloads to the recorder instead of
// Datadog, whatever the environment says: their DD_TRACE_AGENT_URL is the
// recorder's, which forwards what isn't Test Optimization's to the agent
// that variable named before, if any (payloadsUpstream).
func (r *payloadRecorder) pointWorkers(workerEnv map[string]string, goos string) {
	overrides := map[string]string{
		agentURLEnv: r.url,
		constants.TestOptimizationAgentlessEnabledEnvironmentVariable: "false",
		payloadsInFilesEnv: ext.UnsetEnvironment,
	}
	for name, value := range overrides {
		if goos == "windows" {
			// Variable names are case-insensitive there, and a worker would
			// get whichever spelling came last.
			for key := range workerEnv {
				if strings.EqualFold(key, name) {
					delete(workerEnv, key)
				}
			}
		}
		workerEnv[name] = value
	}
}

// stop waits for the payloads in progress, even when ctx was cancelled, so
// the workers' last payloads are saved.
func (r *payloadRecorder) stop(ctx context.Context) error {
	stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), payloadRecorderStopTimeout)
	defer cancel()
	if err := r.server.Stop(stopCtx); err != nil {
		return errcode.WithCode(errcode.RunPayloadRecorderFailed, err)
	}
	slog.Info("Saved the Test Optimization payloads")
	return nil
}
