//go:build darwin || linux

package cmd

import (
	"context"
	"net/http"
	"os"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRecordStopsAndSucceedsOnSIGTERM(t *testing.T) {
	ctx, stop := commandSignalContext(context.Background())
	defer stop()
	agentURL, done := startRecord(t, ctx, "--payloads-dir", t.TempDir())
	response, err := http.Get(agentURL + "/info")
	require.NoError(t, err)
	_ = response.Body.Close()

	require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGTERM))

	require.NoError(t, waitRecord(t, done))
}
