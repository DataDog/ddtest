package bazeldoctor

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// transitionedBep reports //pkg:target's outputs under a configuration of its
// own, as a Go test that sets race, gotags or pure writes them, ran with
// strategy.
func transitionedBep(t *testing.T, root, strategy string) string {
	t.Helper()
	outputs := "file://" + root + "/bazel-out/k8-fastbuild-ST-0123456789ab/testlogs/pkg/target"
	info := ""
	if strategy != "" {
		info = `, "executionInfo": {"strategy": "` + strategy + `"}`
	}
	bep := `{"id": {"started": {}}, "started": {"uuid": "transitioned"}, "children": [{"targetCompleted": {"label": "//pkg:target", "configuration": {}}}, {"buildFinished": {}}]}
{"id": {"targetCompleted": {"label": "//pkg:target", "configuration": {}}}, "completed": {"success": true}, "children": [{"testResult": {"label": "//pkg:target", "run": 1, "shard": 1, "attempt": 1}}, {"testSummary": {"label": "//pkg:target", "configuration": {}}}]}
{"id": {"testResult": {"label": "//pkg:target", "run": 1, "shard": 1, "attempt": 1}}, "testResult": {"status": "PASSED", "testActionOutput": [{"name": "test.log", "uri": "` + outputs + `/test.log"}, {"name": "test.outputs", "uri": "` + outputs + `/test.outputs"}]` + info + `}}
{"id": {"testSummary": {"label": "//pkg:target", "configuration": {}}}, "testSummary": {"totalRunCount": 1, "runCount": 1, "shardCount": 1}}
{"id": {"buildFinished": {}}, "finished": {"overallSuccess": true}, "lastMessage": true}
`
	path := filepath.Join(root, "bep.json")
	writeFile(t, path, bep)
	return path
}

// A test with its own configuration writes under that configuration's
// testlogs, which bazel-testlogs does not cover. The run takes its outputs
// from the root that the BEP reports, never from a stale copy under
// bazel-testlogs, and tags its events with the strategy that ran it.
func TestPostProcessTakesTransitionedOutputsFromTheBepRoot(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reader := io.Reader(r.Body)
		if r.Header.Get("Content-Encoding") == "gzip" {
			gz, err := gzip.NewReader(r.Body)
			if err != nil {
				t.Error(err)
				return
			}
			reader = gz
		}
		body, _ := io.ReadAll(reader)
		mu.Lock()
		bodies = append(bodies, string(body))
		mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	}))
	defer server.Close()
	f := newPostFixture(t)
	// The fixture's payload under bazel-testlogs is a stale copy.
	writeFile(t, filepath.Join(f.output, "payloads", "tests", "span_events_1.json"),
		strings.Replace(postPayload, `"test.name":"fixture"`, `"test.name":"stale"`, 1))
	fresh := filepath.Join(f.root, "bazel-out", "k8-fastbuild-ST-0123456789ab", "testlogs", "pkg", "target", "test.outputs")
	writeFile(t, filepath.Join(fresh, "payloads", "tests", "span_events_1.json"),
		strings.Replace(postPayload, `"test.name":"fixture"`, `"test.name":"fresh"`, 1))
	writeFile(t, filepath.Join(fresh, "bazel_target_metadata.json"),
		`{"bazel.target": "//pkg:target", "bazel.package": "pkg", "bazel.go.payload_selection": "module"}`)
	writeFile(t, filepath.Join(fresh, "..", "test.log"), "PASS\n")
	f.request.Config.BepJSONFiles = []string{transitionedBep(t, f.root, "remote")}
	f.request.Config.FreshnessSource, f.request.Config.FreshnessMode = "bep", "required"
	f.request.Config.FreshnessDisabledExplicitly = false
	f.request.Config.DryRun = false
	t.Setenv("DD_API_KEY", "secret-key")
	t.Setenv("DD_TEST_OPTIMIZATION_AGENTLESS_URL", server.URL)
	status, stdout, stderr, _ := f.run(t)
	if status != 0 {
		t.Fatalf("status %d\nstdout %s\nstderr %s", status, stdout, stderr)
	}
	mu.Lock()
	defer mu.Unlock()
	all := strings.Join(bodies, "\n")
	if !strings.Contains(all, `"fresh"`) || strings.Contains(all, `"stale"`) {
		t.Fatalf("uploaded the wrong copy:\n%s\nstdout %s\nstderr %s", all, stdout, stderr)
	}
	if !strings.Contains(all, `"bazel.execution.strategy":"remote"`) {
		t.Fatalf("the upload lacks the attempt's strategy:\n%s", all)
	}
	if _, err := os.Stat(filepath.Join(f.output, "payloads", "tests", "span_events_1.json")); err != nil {
		t.Fatal("the stale copy was sent and deleted")
	}
}

func TestWithExecutionStrategy(t *testing.T) {
	metadata := map[string]any{"bazel.target": "//pkg:target"}
	tagged := withExecutionStrategy(metadata, "", "linux-sandbox")
	if tagged[executionStrategyTag] != "linux-sandbox" || tagged["bazel.target"] != "//pkg:target" {
		t.Fatalf("tagged %v", tagged)
	}
	if _, changed := metadata[executionStrategyTag]; changed {
		t.Fatal("tagging changed the sidecar's metadata")
	}
	if got := withExecutionStrategy(nil, "", "remote"); got[executionStrategyTag] != "remote" || len(got) != 1 {
		t.Fatalf("an output without a sidecar got %v", got)
	}
	if got := withExecutionStrategy(metadata, "bazel_metadata_invalid", "remote"); got[executionStrategyTag] != nil {
		t.Fatalf("an invalid sidecar got %v", got)
	}
	if got := withExecutionStrategy(metadata, "", ""); got[executionStrategyTag] != nil {
		t.Fatalf("a cached output got %v", got)
	}
}

// The doctor finds an expected target that ran in its own configuration under
// the testlogs root that the BEP reports, not under bazel-testlogs.
func TestValidateFindsExpectedTargetsUnderTheBepRoot(t *testing.T) {
	for _, tc := range []struct {
		name     string
		bepRoot  bool
		wantExit int
	}{
		{"BEP root", true, 0},
		// Without the BEP's root, the target has no outputs under bazel-testlogs.
		{"bazel-testlogs only", false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, stdout, stderr, _ := validate(t, `["//pkg:target"]`, func(request *Request) {
				root := filepath.Dir(filepath.Dir(request.Args.ReportJSON))
				transitioned := filepath.Join(root, "bazel-out", "k8-fastbuild-ST-0123456789ab", "testlogs")
				if err := os.MkdirAll(transitioned, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(filepath.Join(root, "pkg"), filepath.Join(transitioned, "pkg")); err != nil {
					t.Fatal(err)
				}
				writeFile(t, filepath.Join(transitioned, "pkg", "target", "test.log"), "PASS\n")
				t.Setenv("TESTLOGS_DIR", filepath.Join(root, "bazel-testlogs"))
				if err := os.MkdirAll(filepath.Join(root, "bazel-testlogs"), 0o755); err != nil {
					t.Fatal(err)
				}
				bep := transitionedBep(t, root, "")
				if !tc.bepRoot {
					data, err := os.ReadFile(bep)
					if err != nil {
						t.Fatal(err)
					}
					writeFile(t, bep, strings.ReplaceAll(string(data), "-ST-0123456789ab", ""))
				}
				request.Args.BepJSON, request.BepFiles = []string{bep}, []string{bep}
				request.Args.FreshnessSource, request.Args.FreshnessMode = "bep", "required"
			})
			if result.Status != "done" || result.ExitCode != tc.wantExit {
				t.Fatalf("status %s exit %d, want %d\nstdout %s\nstderr %s", result.Status, result.ExitCode, tc.wantExit, stdout, stderr)
			}
		})
	}
}
