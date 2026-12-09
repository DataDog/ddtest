package integration

import (
	"os"
	"path/filepath"
	"testing"
)

// A Bazel test's command is its generated binary and BUILD-file arguments:
// its session takes its name from the target and shard, and its working
// directory relative to the workspace in the runfiles.
func TestMiniBazelSessionIdentity(t *testing.T) {
	dir, driver := prepareMiniFixture(t)
	bin := compileMini(t, dir, driver)
	cache := t.TempDir()
	if err := os.MkdirAll(filepath.Join(cache, "cache", "http"), 0700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"manifest.txt":             "1\n",
		"cache/http/settings.json": `{"data":{"attributes":{"known_tests_enabled":false,"flaky_test_retries_enabled":false,"test_management":{"enabled":false}}}}`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(cache, filepath.FromSlash(name)), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	// The fixture directory plays the package directory in the runfiles tree.
	runfiles, workspace := filepath.Dir(filepath.Dir(dir)), filepath.Base(filepath.Dir(dir))
	for _, tc := range []struct {
		name, index, total, wantName, wantShard string
	}{
		{"sharded", "1", "3", "//pkg:fixture_test (shard 2/3)", "2"},
		{"unsharded", "", "", "//pkg:fixture_test", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output := t.TempDir()
			env := testEnv("DD_CIVISIBILITY_ENABLED=true", "DD_TEST_OPTIMIZATION_PAYLOADS_IN_FILES=true",
				"DD_TEST_OPTIMIZATION_MANIFEST_FILE="+filepath.Join(cache, "manifest.txt"),
				"TEST_UNDECLARED_OUTPUTS_DIR="+output, "TEST_TARGET=//pkg:fixture_test",
				"TEST_SHARD_INDEX="+tc.index, "TEST_TOTAL_SHARDS="+tc.total,
				"TEST_WORKSPACE="+workspace, "RUNFILES_DIR="+runfiles)
			// testEnv names the session, which takes precedence over the target.
			env = withoutEnv(env, "DD_TEST_SESSION_NAME")
			stdout, stderr, code := command(t, dir, env, bin, "-test.run=^TestPass$")
			if code != 0 {
				t.Fatalf("exit %d:\n%s\n%s", code, stdout, stderr)
			}
			capture := readBazelEvents(t, output)
			// The session name is common metadata of every event type.
			for _, payload := range capture.payloads {
				for kind, tags := range payload["metadata"].(map[string]any) {
					if name := tags.(map[string]any)["test_session.name"]; kind != "*" && name != tc.wantName {
						t.Fatalf("%s events name the session %v, want %q", kind, name, tc.wantName)
					}
				}
			}
			var sessions int
			for _, event := range capture.events {
				if event["type"] != "test_session_end" {
					continue
				}
				sessions++
				meta := event["content"].(map[string]any)["meta"].(map[string]any)
				if meta["test.working_directory"] != filepath.Base(dir) {
					t.Fatalf("working directory %v, want %q", meta["test.working_directory"], filepath.Base(dir))
				}
				shard, present := meta["bazel.shard.index"]
				if tc.wantShard == "" && present || tc.wantShard != "" && (shard != tc.wantShard || meta["bazel.shard.total"] != tc.total) {
					t.Fatalf("shard tags %v/%v, want %q of %q", shard, meta["bazel.shard.total"], tc.wantShard, tc.total)
				}
			}
			if sessions != 1 {
				t.Fatalf("%d sessions", sessions)
			}
		})
	}
}

func withoutEnv(env []string, name string) []string {
	out := env[:0:0]
	for _, entry := range env {
		if len(entry) <= len(name) || entry[:len(name)+1] != name+"=" {
			out = append(out, entry)
		}
	}
	return out
}
