package selection

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCanonicalJSON(t *testing.T) {
	data, err := canonicalJSON(map[string]any{
		"b": []any{true, nil, 1}, "a": "x<y>&\"\\\n\u0001é", "é": 2, "Z": map[string]string{"y": "1", "x": "2"},
	})
	require.NoError(t, err)
	require.Equal(t, `{"Z":{"x":"2","y":"1"},"a":"x<y>&\"\\\n\u0001é","b":[true,null,1],"é":2}`, string(data))

	// RFC 8785 orders members by UTF-16 code units, which puts U+FFFD after U+1F600's surrogates.
	data, err = canonicalJSON(map[string]int{"�": 1, "\U0001F600": 2})
	require.NoError(t, err)
	require.Equal(t, "{\"\U0001F600\":2,\"�\":1}", string(data))

	_, err = canonicalJSON(map[string]float64{"a": 1.5})
	require.ErrorContains(t, err, "integers only")
}

func TestRepositoryName(t *testing.T) {
	for url, want := range map[string]string{
		"https://github.com/acme/widgets.git":           "github.com/acme/widgets",
		"https://user:token@github.com/acme/widgets":    "github.com/acme/widgets",
		"git@github.com:acme/widgets.git":               "github.com/acme/widgets",
		"ssh://git@gitlab.example.com:2222/acme/w.git/": "gitlab.example.com:2222/acme/w",
		"github.com/acme/widgets":                       "github.com/acme/widgets",
	} {
		require.Equal(t, want, repositoryName(url), url)
	}
}

func TestSecretVariables(t *testing.T) {
	for _, name := range []string{"DD_API_KEY", "DD_APP_KEY", "GITHUB_TOKEN", "CI_JOB_TOKEN", "AWS_SECRET_ACCESS_KEY", "AWS_ACCESS_KEY_ID",
		"DB_PASSWORD", "NPM_AUTH", "GH_PAT", "GOOGLE_APPLICATION_CREDENTIALS", "SSH_PRIVATE_KEY", "OPENAI_APIKEY"} {
		require.True(t, isSecretVariable(name), name)
	}
	for _, name := range []string{"PATH", "HOME", "CI", "GITHUB_ACTIONS", "PYTHONHASHSEED", "DD_ENV", "KEYBOARD", "MONKEY_PATCH"} {
		require.False(t, isSecretVariable(name), name)
	}
}

func TestEnvironmentInputs(t *testing.T) {
	env, excluded, setByProducer := environmentInputs(
		[]string{"CI=true", "GITHUB_RUN_ID=123", "_DD_ROOT_GO_SESSION_ID=abc", "GITHUB_SHA=abc", "GITHUB_WORKFLOW_SHA=def", "GITHUB_ENV=/runner/set_env_1", "DD_API_KEY=secret", "PYTEST_ADDOPTS=-q", "EMPTY=", "MALFORMED", "=value"},
		[]string{"PYTEST_ADDOPTS", "DD_TEST_OPTIMIZATION_DISCOVERY_ENABLED"})
	require.Equal(t, map[string]string{
		"CI":             "sha256:" + sha256Hex([]byte("true")),
		"PYTEST_ADDOPTS": "sha256:" + sha256Hex([]byte("-q")),
		"EMPTY":          "sha256:" + sha256Hex(nil),
	}, env, "a producer-set variable the environment also sets keeps its hashed value")
	require.Equal(t, []string{"GITHUB_ENV", "GITHUB_RUN_ID", "GITHUB_SHA", "GITHUB_WORKFLOW_SHA", "_DD_ROOT_GO_SESSION_ID"}, excluded, "per-run and per-commit variables are left out")
	require.Equal(t, []string{"DD_API_KEY", "DD_TEST_OPTIMIZATION_DISCOVERY_ENABLED", "PYTEST_ADDOPTS"}, setByProducer)
}

func TestLockFileDigest(t *testing.T) {
	t.Chdir(t.TempDir())
	patterns := []string{"uv.lock", "requirements*.txt"}
	files, digest, err := lockFileDigest(nil, patterns)
	require.NoError(t, err)
	require.Equal(t, []string{}, files)
	require.Equal(t, "none", digest)

	require.NoError(t, os.WriteFile("uv.lock", []byte("lock"), 0644))
	files, digest, err = lockFileDigest(nil, patterns)
	require.NoError(t, err)
	require.Equal(t, []string{"uv.lock"}, files)
	require.Equal(t, sha256Hex([]byte("lock")), digest, "one lock file is hashed as it is")

	require.NoError(t, os.WriteFile("requirements-dev.txt", []byte("pytest"), 0644))
	files, digest, err = lockFileDigest(nil, patterns)
	require.NoError(t, err)
	require.Equal(t, []string{"requirements-dev.txt", "uv.lock"}, files)
	expected, err := canonicalSHA256(map[string]string{"uv.lock": sha256Hex([]byte("lock")), "requirements-dev.txt": sha256Hex([]byte("pytest"))})
	require.NoError(t, err)
	require.Equal(t, expected, digest)

	files, _, err = lockFileDigest([]string{"./uv.lock"}, patterns)
	require.NoError(t, err)
	require.Equal(t, []string{"uv.lock"}, files, "explicit lock files replace the detected ones")
	_, _, err = lockFileDigest([]string{"missing.lock"}, patterns)
	require.ErrorContains(t, err, "missing.lock")

	absolute, err := filepath.Abs("uv.lock")
	require.NoError(t, err)
	files, _, err = lockFileDigest([]string{absolute}, patterns)
	require.NoError(t, err)
	require.Equal(t, []string{"uv.lock"}, files, "an absolute lock file is recorded as changed-file lists name it")
	outside := filepath.Join(t.TempDir(), "uv.lock")
	require.NoError(t, os.WriteFile(outside, []byte("lock"), 0644))
	for _, file := range []string{outside, "../uv.lock"} {
		_, _, err = lockFileDigest([]string{file}, patterns)
		require.ErrorContains(t, err, "outside the repository", file)
	}
}
