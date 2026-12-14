package runner

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DataDog/ddtest/internal/constants"
	"github.com/DataDog/ddtest/internal/errcode"
	"github.com/DataDog/ddtest/internal/ext"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tinylib/msgp/msgp"
)

// sendingFramework sends one test cycle payload to the agent in its
// environment while it runs tests, as a tracing library would.
type sendingFramework struct {
	*MockFramework
	t      *testing.T
	status int
}

func (f *sendingFramework) RunTests(ctx context.Context, testFiles []string, envMap map[string]string) error {
	payload := msgp.AppendMapHeader(nil, 1)
	payload = msgp.AppendString(payload, "version")
	payload = msgp.AppendInt(payload, 1)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, envMap["DD_TRACE_AGENT_URL"]+"/evp_proxy/v4/api/v2/citestcycle", bytes.NewReader(payload))
	require.NoError(f.t, err)
	request.Header.Set("X-Datadog-EVP-Subdomain", "citestcycle-intake")
	response, err := http.DefaultClient.Do(request)
	require.NoError(f.t, err)
	f.status = response.StatusCode
	require.NoError(f.t, response.Body.Close())
	return f.MockFramework.RunTests(ctx, testFiles, envMap)
}

func prepareSequentialRun(t *testing.T) {
	t.Helper()
	chdirTemp(t)
	writeRunnerTestFile(t, constants.ParallelRunnersOutputPath, "1")
	writeRunnerTestFile(t, constants.TestFilesOutputPath, "spec/a_spec.rb\n")
}

func TestRunRecordsTheWorkersPayloadsWhenAsked(t *testing.T) {
	payloadsDir := filepath.Join(t.TempDir(), "payloads")
	t.Setenv("DD_TEST_OPTIMIZATION_RUNNER_RECORD_PAYLOADS", payloadsDir)
	withRunnerTestSettings(t)
	prepareSequentialRun(t)
	framework := &sendingFramework{MockFramework: &MockFramework{FrameworkName: "rspec"}, t: t}
	platform := &MockPlatform{PlatformName: "ruby", Framework: framework}

	require.NoError(t, NewWithDependencies(platform, framework, &fakePlanner{}).Run(context.Background()))

	assert.Equal(t, http.StatusAccepted, framework.status)
	saved, err := os.ReadDir(filepath.Join(payloadsDir, "tests"))
	require.NoError(t, err)
	assert.Len(t, saved, 1)
	calls := framework.GetRunTestsCalls()
	require.Len(t, calls, 1)
	agentURL := calls[0].EnvMap["DD_TRACE_AGENT_URL"]
	assert.Regexp(t, `^http://127\.0\.0\.1:\d+$`, agentURL)
	assert.Equal(t, "false", calls[0].EnvMap["DD_CIVISIBILITY_AGENTLESS_ENABLED"])
	_, err = http.Get(agentURL + "/info")
	assert.Error(t, err, "the recorder still answers after the run")
}

func TestRunOverridesAgentlessModeWhenRecording(t *testing.T) {
	t.Setenv("DD_TEST_OPTIMIZATION_RUNNER_RECORD_PAYLOADS", t.TempDir())
	t.Setenv("DD_TEST_OPTIMIZATION_RUNNER_WORKER_ENV", "DD_CIVISIBILITY_AGENTLESS_ENABLED=true;DD_TRACE_AGENT_URL=http://agent:8126")
	withRunnerTestSettings(t)
	prepareSequentialRun(t)
	framework := &MockFramework{FrameworkName: "rspec"}
	platform := &MockPlatform{PlatformName: "ruby", Framework: framework}

	require.NoError(t, NewWithDependencies(platform, framework, &fakePlanner{}).Run(context.Background()))

	calls := framework.GetRunTestsCalls()
	require.Len(t, calls, 1)
	assert.Equal(t, "false", calls[0].EnvMap["DD_CIVISIBILITY_AGENTLESS_ENABLED"])
	assert.NotEqual(t, "http://agent:8126", calls[0].EnvMap["DD_TRACE_AGENT_URL"])
}

func TestRunLeavesTheWorkersAloneByDefault(t *testing.T) {
	withRunnerTestSettings(t)
	prepareSequentialRun(t)
	framework := &MockFramework{FrameworkName: "rspec"}
	platform := &MockPlatform{PlatformName: "ruby", Framework: framework}

	require.NoError(t, NewWithDependencies(platform, framework, &fakePlanner{}).Run(context.Background()))

	calls := framework.GetRunTestsCalls()
	require.Len(t, calls, 1)
	assert.NotContains(t, calls[0].EnvMap, "DD_TRACE_AGENT_URL")
	assert.NotContains(t, calls[0].EnvMap, "DD_CIVISIBILITY_AGENTLESS_ENABLED")
}

func TestRunFailsBeforeTestsWhenThePayloadsDirectoryCannotBeCreated(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(blocker, nil, 0o600))
	t.Setenv("DD_TEST_OPTIMIZATION_RUNNER_RECORD_PAYLOADS", filepath.Join(blocker, "payloads"))
	withRunnerTestSettings(t)
	prepareSequentialRun(t)
	framework := &MockFramework{FrameworkName: "rspec"}
	platform := &MockPlatform{PlatformName: "ruby", Framework: framework}

	err := NewWithDependencies(platform, framework, &fakePlanner{}).Run(context.Background())

	require.Error(t, err)
	assert.Equal(t, errcode.RunPayloadRecorderFailed, errcode.CodeOf(err))
	assert.Zero(t, framework.GetRunTestsCallsCount(), "tests ran without a place to save their payloads")
}

func TestRunFailsBeforeTestsWhenAPayloadsDirectoryIsInTheWay(t *testing.T) {
	payloadsDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(payloadsDir, "tests"), nil, 0o600))
	t.Setenv("DD_TEST_OPTIMIZATION_RUNNER_RECORD_PAYLOADS", payloadsDir)
	withRunnerTestSettings(t)
	prepareSequentialRun(t)
	framework := &MockFramework{FrameworkName: "rspec"}
	platform := &MockPlatform{PlatformName: "ruby", Framework: framework}

	err := NewWithDependencies(platform, framework, &fakePlanner{}).Run(context.Background())

	require.Error(t, err)
	assert.Equal(t, errcode.RunPayloadRecorderFailed, errcode.CodeOf(err))
	assert.Zero(t, framework.GetRunTestsCallsCount(), "tests ran without a place to save their payloads")
}

// forwardingFramework sends a trace to the agent in its environment, as the
// code under test would, besides the test cycle payload its tracing library
// sends there.
type forwardingFramework struct {
	*sendingFramework
	traceStatus int
}

func (f *forwardingFramework) RunTests(ctx context.Context, testFiles []string, envMap map[string]string) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodPut, envMap["DD_TRACE_AGENT_URL"]+"/v0.4/traces", strings.NewReader("[]"))
	require.NoError(f.t, err)
	response, err := http.DefaultClient.Do(request)
	require.NoError(f.t, err)
	f.traceStatus = response.StatusCode
	require.NoError(f.t, response.Body.Close())
	return f.sendingFramework.RunTests(ctx, testFiles, envMap)
}

func TestRunForwardsTheWorkersOtherRequestsToTheAgentTheirEnvironmentNamed(t *testing.T) {
	var forwarded []string
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forwarded = append(forwarded, r.Method+" "+r.URL.Path)
	}))
	t.Cleanup(agent.Close)
	payloadsDir := filepath.Join(t.TempDir(), "payloads")
	t.Setenv("DD_TEST_OPTIMIZATION_RUNNER_RECORD_PAYLOADS", payloadsDir)
	t.Setenv("DD_TRACE_AGENT_URL", agent.URL)
	withRunnerTestSettings(t)
	prepareSequentialRun(t)
	framework := &forwardingFramework{sendingFramework: &sendingFramework{MockFramework: &MockFramework{FrameworkName: "pytest"}, t: t}}
	platform := &MockPlatform{PlatformName: "python", Framework: framework}

	require.NoError(t, NewWithDependencies(platform, framework, &fakePlanner{}).Run(context.Background()))

	assert.Equal(t, http.StatusOK, framework.traceStatus)
	assert.Equal(t, []string{"PUT /v0.4/traces"}, forwarded, "the trace reached the agent, the test cycle payload didn't")
	assert.Equal(t, http.StatusAccepted, framework.status)
	saved, err := os.ReadDir(filepath.Join(payloadsDir, "tests"))
	require.NoError(t, err)
	assert.Len(t, saved, 1)
	calls := framework.GetRunTestsCalls()
	require.Len(t, calls, 1)
	assert.NotEqual(t, agent.URL, calls[0].EnvMap["DD_TRACE_AGENT_URL"], "the workers reach the recorder")
}

// TestRunGivesTheWorkersLocalhostWhenTheirAgentIsThere: an agent at
// http://localhost:<port> gets the workers http://localhost and the
// recorder's port, which the recorder answers, so a test that derives
// another endpoint from the agent's host sees localhost as without it.
func TestRunGivesTheWorkersLocalhostWhenTheirAgentIsThere(t *testing.T) {
	var forwarded []string
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forwarded = append(forwarded, r.Method+" "+r.URL.Path)
	}))
	t.Cleanup(agent.Close)
	t.Setenv("DD_TEST_OPTIMIZATION_RUNNER_RECORD_PAYLOADS", filepath.Join(t.TempDir(), "payloads"))
	t.Setenv("DD_TRACE_AGENT_URL", strings.Replace(agent.URL, "127.0.0.1", "localhost", 1))
	withRunnerTestSettings(t)
	prepareSequentialRun(t)
	framework := &forwardingFramework{sendingFramework: &sendingFramework{MockFramework: &MockFramework{FrameworkName: "pytest"}, t: t}}
	platform := &MockPlatform{PlatformName: "python", Framework: framework}

	require.NoError(t, NewWithDependencies(platform, framework, &fakePlanner{}).Run(context.Background()))

	calls := framework.GetRunTestsCalls()
	require.Len(t, calls, 1)
	assert.Regexp(t, `^http://localhost:\d+$`, calls[0].EnvMap["DD_TRACE_AGENT_URL"])
	assert.NotEqual(t, strings.Replace(agent.URL, "127.0.0.1", "localhost", 1), calls[0].EnvMap["DD_TRACE_AGENT_URL"])
	assert.Equal(t, http.StatusOK, framework.traceStatus)
	assert.Equal(t, []string{"PUT /v0.4/traces"}, forwarded)
	assert.Equal(t, http.StatusAccepted, framework.status)
}

func TestPayloadsUpstream(t *testing.T) {
	for _, name := range []string{"DD_TRACE_AGENT_URL", "DD_AGENT_HOST", "DD_TRACE_AGENT_PORT"} {
		t.Setenv(name, "")
	}
	upstream := func(setting string, workerEnv map[string]string) string {
		t.Helper()
		u, err := payloadsUpstream(setting, workerEnv)
		require.NoError(t, err)
		if u == nil {
			return ""
		}
		return u.String()
	}
	assert.Equal(t, "", upstream("", nil), "an environment that names no agent forwards nothing")
	assert.Equal(t, "http://agent:9126", upstream(" http://agent:9126 ", map[string]string{"DD_TRACE_AGENT_URL": "http://other:8126"}))
	t.Setenv("DD_TRACE_AGENT_URL", "http://localhost:8126")
	assert.Equal(t, "http://localhost:8126", upstream("", nil))
	assert.Equal(t, "", upstream("none", nil))
	assert.Equal(t, "unix:///var/run/datadog/apm.socket", upstream("", map[string]string{"DD_TRACE_AGENT_URL": "unix:///var/run/datadog/apm.socket"}), "--worker-env's over the process's")
	assert.Equal(t, "", upstream("", map[string]string{"DD_TRACE_AGENT_URL": "localhost:8126"}), "a URL no library takes")
	assert.Equal(t, "", upstream("", map[string]string{"DD_TRACE_AGENT_URL": "http://agent-{{workerIndex}}:8126"}), "an agent per worker")
	assert.Equal(t, "http://agent:8126", upstream("", map[string]string{"DD_TRACE_AGENT_URL": "http://agent:8126", "DD_AGENT_HOST": "agent-{{workerIndex}}"}), "DD_TRACE_AGENT_URL hides an indexed DD_AGENT_HOST")
	t.Setenv("DD_TRACE_AGENT_URL", "")
	assert.Equal(t, "", upstream("", map[string]string{"DD_AGENT_HOST": "agent-{{nodeIndex}}"}), "an agent per node")
	assert.Equal(t, "http://ddagent:8126", upstream("", map[string]string{"DD_AGENT_HOST": "ddagent"}))
	assert.Equal(t, "http://localhost:9126", upstream("", map[string]string{"DD_TRACE_AGENT_PORT": "9126"}))
	assert.Equal(t, "http://[::1]:8126", upstream("", map[string]string{"DD_AGENT_HOST": "::1"}))
}

func TestPayloadsUpstreamRejectsAURLNoAgentTakes(t *testing.T) {
	for _, value := range []string{"localhost:8126", "ftp://agent", "unix://relative", "http://alice:secret@agent:8126"} {
		_, err := payloadsUpstream(value, nil)
		require.Error(t, err, value)
		assert.Equal(t, errcode.RunPayloadRecorderFailed, errcode.CodeOf(err), value)
		assert.NotContains(t, err.Error(), "secret")
	}
}

func TestRunFailsBeforeTestsWithAnInvalidUpstream(t *testing.T) {
	t.Setenv("DD_TEST_OPTIMIZATION_RUNNER_RECORD_PAYLOADS", t.TempDir())
	t.Setenv("DD_TEST_OPTIMIZATION_RUNNER_RECORD_PAYLOADS_UPSTREAM", "localhost:8126")
	withRunnerTestSettings(t)
	prepareSequentialRun(t)
	framework := &MockFramework{FrameworkName: "rspec"}
	platform := &MockPlatform{PlatformName: "ruby", Framework: framework}

	err := NewWithDependencies(platform, framework, &fakePlanner{}).Run(context.Background())

	require.Error(t, err)
	assert.Equal(t, errcode.RunPayloadRecorderFailed, errcode.CodeOf(err))
	assert.Zero(t, framework.GetRunTestsCallsCount())
}

func TestRunTurnsOffTheLibrariesOwnPayloadFiles(t *testing.T) {
	t.Setenv("DD_TEST_OPTIMIZATION_RUNNER_RECORD_PAYLOADS", t.TempDir())
	t.Setenv("DD_TEST_OPTIMIZATION_RUNNER_WORKER_ENV", "DD_TEST_OPTIMIZATION_PAYLOADS_IN_FILES=true")
	withRunnerTestSettings(t)
	prepareSequentialRun(t)
	framework := &MockFramework{FrameworkName: "pytest"}
	platform := &MockPlatform{PlatformName: "python", Framework: framework}

	require.NoError(t, NewWithDependencies(platform, framework, &fakePlanner{}).Run(context.Background()))

	calls := framework.GetRunTestsCalls()
	require.Len(t, calls, 1)
	assert.Equal(t, ext.UnsetEnvironment, calls[0].EnvMap["DD_TEST_OPTIMIZATION_PAYLOADS_IN_FILES"], "neither --worker-env's value nor an inherited one reaches the workers")
}

// TestPointWorkersReplacesEverySpellingOnWindows: Windows' variable names
// are case-insensitive, so a --worker-env dd_trace_agent_url would compete
// with the recorder's.
func TestPointWorkersReplacesEverySpellingOnWindows(t *testing.T) {
	recorder := &payloadRecorder{url: "http://127.0.0.1:1234"}
	env := func() map[string]string {
		return map[string]string{"dd_trace_agent_url": "http://agent:8126", "Dd_CiVisibility_Agentless_Enabled": "true", "OTHER": "kept"}
	}

	windows := env()
	recorder.pointWorkers(windows, "windows")
	assert.Equal(t, map[string]string{
		"DD_TRACE_AGENT_URL":                     "http://127.0.0.1:1234",
		"DD_CIVISIBILITY_AGENTLESS_ENABLED":      "false",
		"DD_TEST_OPTIMIZATION_PAYLOADS_IN_FILES": ext.UnsetEnvironment,
		"OTHER":                                  "kept",
	}, windows)

	linux := env()
	recorder.pointWorkers(linux, "linux")
	assert.Equal(t, "http://agent:8126", linux["dd_trace_agent_url"], "another variable where names are case-sensitive")
	assert.Equal(t, "http://127.0.0.1:1234", linux["DD_TRACE_AGENT_URL"])
}
