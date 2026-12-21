package cmd

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tinylib/msgp/msgp"
)

// newRecordCommand is a fresh record command with args parsed, so tests
// don't share recordCmd's flag values.
func newRecordCommand(t *testing.T, args ...string) *cobra.Command {
	t.Helper()
	command := &cobra.Command{Use: "record"}
	addRecordFlags(command)
	require.NoError(t, command.ParseFlags(args))
	return command
}

// startRecord runs the recorder until the returned cancel, and returns its
// agent URL as printed and the channel runRecord's error arrives on.
func startRecord(t *testing.T, ctx context.Context, args ...string) (string, <-chan error) {
	t.Helper()
	command := newRecordCommand(t, args...)
	reader, writer := io.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- runRecord(ctx, command, writer)
		_ = writer.Close()
	}()
	lines := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(reader).ReadString('\n')
		lines <- strings.TrimSpace(line)
		_, _ = io.Copy(io.Discard, reader)
	}()
	select {
	case line := <-lines:
		require.NotEmpty(t, line, "record printed no URL")
		return line, done
	case err := <-done:
		t.Fatalf("record stopped before listening: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("record printed no URL")
	}
	return "", nil
}

func waitRecord(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("record did not stop")
		return nil
	}
}

func testCycleBody() []byte {
	b := msgp.AppendMapHeader(nil, 2)
	b = msgp.AppendString(b, "version")
	b = msgp.AppendInt(b, 1)
	b = msgp.AppendString(b, "events")
	return msgp.AppendArrayHeader(b, 0)
}

func postEVP(t *testing.T, agentURL, path, subdomain string, body []byte) (int, string) {
	t.Helper()
	request, err := http.NewRequest(http.MethodPost, agentURL+path, bytes.NewReader(body))
	require.NoError(t, err)
	request.Header.Set("X-Datadog-EVP-Subdomain", subdomain)
	request.Header.Set("Content-Type", "application/msgpack")
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()
	data, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	return response.StatusCode, string(data)
}

func TestRecordSavesPayloadsAndAnswersFromThePlanCacheUntilStopped(t *testing.T) {
	payloadsDir := filepath.Join(t.TempDir(), "payloads")
	planDir := t.TempDir()
	cacheDir := filepath.Join(planDir, "cache", "http")
	require.NoError(t, os.MkdirAll(cacheDir, 0o755))
	settingsResponse := `{"data":{"attributes":{"tests_skipping":true}}}`
	require.NoError(t, os.WriteFile(filepath.Join(cacheDir, "settings.json"), []byte(settingsResponse), 0o600))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	agentURL, done := startRecord(t, ctx, "--payloads-dir", payloadsDir, "--plan-dir", planDir)

	assert.Regexp(t, `^http://127\.0\.0\.1:\d+$`, agentURL)
	status, body := postEVP(t, agentURL, "/evp_proxy/v2/api/v2/libraries/tests/services/setting", "api", []byte(`{}`))
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, settingsResponse, body)
	status, _ = postEVP(t, agentURL, "/evp_proxy/v2/api/v2/citestcycle", "citestcycle-intake", testCycleBody())
	assert.Equal(t, http.StatusAccepted, status)

	cancel()
	require.NoError(t, waitRecord(t, done))
	entries, err := os.ReadDir(filepath.Join(payloadsDir, "tests"))
	require.NoError(t, err)
	require.Len(t, entries, 1)
	for _, kind := range []string{"coverage", "telemetry"} {
		assert.DirExists(t, filepath.Join(payloadsDir, kind))
	}
	_, err = http.Get(agentURL + "/info")
	assert.Error(t, err, "the recorder still listens after it stopped")
}

func TestRecordListensOnTheGivenAddress(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	agentURL, done := startRecord(t, ctx, "--payloads-dir", t.TempDir(), "--listen", "localhost:0")

	response, err := http.Get(agentURL + "/info")
	require.NoError(t, err)
	_ = response.Body.Close()
	assert.Equal(t, http.StatusOK, response.StatusCode)
	cancel()
	require.NoError(t, waitRecord(t, done))
}

func TestRecordForwardsToTheUpstreamAgent(t *testing.T) {
	upstreamCalls := make(chan string, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls <- r.URL.Path
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	agentURL, done := startRecord(t, ctx, "--payloads-dir", t.TempDir(), "--upstream", upstream.URL)

	response, err := http.Post(agentURL+"/v0.4/traces", "application/msgpack", bytes.NewReader(nil))
	require.NoError(t, err)
	_ = response.Body.Close()
	assert.Equal(t, http.StatusOK, response.StatusCode)
	assert.Equal(t, "/v0.4/traces", <-upstreamCalls)
	cancel()
	require.NoError(t, waitRecord(t, done))
}

func TestRecordWithoutUpstreamTurnsDownOtherRequests(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	agentURL, done := startRecord(t, ctx, "--payloads-dir", t.TempDir())

	response, err := http.Post(agentURL+"/v0.4/traces", "application/msgpack", bytes.NewReader(nil))
	require.NoError(t, err)
	_ = response.Body.Close()
	assert.Equal(t, http.StatusNotFound, response.StatusCode)
	cancel()
	require.NoError(t, waitRecord(t, done))
}

func TestRecordRejectsInvalidOptions(t *testing.T) {
	payloadsDir := t.TempDir()
	notADir := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(notADir, nil, 0o600))
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"no payloads dir":     {nil, "--payloads-dir is required"},
		"bad upstream":        {[]string{"--payloads-dir", payloadsDir, "--upstream", "ftp://agent"}, "--upstream must be none or an agent's URL"},
		"unix socket":         {[]string{"--payloads-dir", payloadsDir, "--listen", filepath.Join(t.TempDir(), "agent.sock")}, "listen for payloads"},
		"payloads dir a file": {[]string{"--payloads-dir", notADir}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			command := newRecordCommand(t, tc.args...)
			ctx, cancel := context.WithCancel(context.Background())
			cancel()

			err := runRecord(ctx, command, io.Discard)

			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestRecordSkipsTheGitCheck(t *testing.T) {
	t.Setenv("PATH", t.TempDir())

	assert.NoError(t, runPersistentPreRun(recordCmd, nil))
}
