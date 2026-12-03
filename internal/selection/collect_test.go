package selection

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DataDog/ddtest/internal/environment"
	"github.com/stretchr/testify/require"
)

func TestRepositoryCheckoutUsesSelectedGitIdentity(t *testing.T) {
	planRepositoryFixture(t)
	cwd, err := os.Getwd()
	require.NoError(t, err)
	t.Setenv("DD_GIT_REPOSITORY_URL", "https://example.com/org/selected.git")
	t.Setenv("DD_GIT_COMMIT_SHA", strings.Repeat("1", 40))
	environment.ResetCITags()
	checkout, err := repositoryCheckout()
	require.NoError(t, err)
	require.Equal(t, "https://example.com/org/selected.git", checkout.RepositoryURL)
	require.Equal(t, strings.Repeat("1", 40), checkout.CommitSha)
	root, err := filepath.EvalSymlinks(cwd)
	require.NoError(t, err)
	actual, err := filepath.EvalSymlinks(checkout.SourceRoot)
	require.NoError(t, err)
	require.Equal(t, root, actual)
	require.NoError(t, os.Mkdir("nested", 0755))
	t.Chdir("nested")
	_, err = repositoryCheckout()
	require.ErrorContains(t, err, "run select from the repository root")
}

func TestWriteSelectionWritesACompleteResult(t *testing.T) {
	t.Chdir(t.TempDir())
	var output bytes.Buffer
	result := map[string]string{"decision": "run", "reason": "runnable suites"}
	require.NoError(t, write(&output, "results/selection.json", result))
	file, err := os.ReadFile("results/selection.json")
	require.NoError(t, err)
	require.Equal(t, file, output.Bytes())
	var actual map[string]string
	require.NoError(t, json.Unmarshal(file, &actual))
	require.Equal(t, result, actual)
	output.Reset()
	require.NoError(t, os.WriteFile("not-a-directory", nil, 0644))
	require.Error(t, write(&output, "not-a-directory/result.json", result))
	require.Empty(t, output.Bytes())
}
