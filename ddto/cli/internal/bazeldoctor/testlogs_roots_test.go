package bazeldoctor

import (
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/DataDog/ddtest/ddto/cli/internal/bazelinspect"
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

// Without expected targets, the doctor reads outputs from bazel-testlogs and
// from the roots that the BEP binds them to, leaving out the stale copies in
// either place.
func TestCandidateOutputDirsWithBepRoots(t *testing.T) {
	d := newTestDoctor(t, Args{})
	testlogs := filepath.Join(d.workspace, "bazel-testlogs")
	transitioned := filepath.Join(d.workspace, "bazel-out", "k8-fastbuild-ST-1a2b", "testlogs")
	outputs := map[string]string{
		"plain": filepath.Join(testlogs, "pkg", "plain", "test.outputs"),
		"stale": filepath.Join(testlogs, "pkg", "race", "test.outputs"),
		"race":  filepath.Join(transitioned, "pkg", "race", "test.outputs"),
		"old":   filepath.Join(transitioned, "pkg", "old", "test.outputs"),
	}
	for _, output := range outputs {
		writeFile(t, filepath.Join(output, "payloads", "tests", "events.json"), "{}")
	}
	d.testlogs = testlogs
	found := d.candidateOutputDirsWithBepRoots(bazelinspect.TestOutputSources{
		RootsByLabel: map[string][]string{"//pkg:race": {transitioned}},
		RootsByKey:   map[string]string{"pkg/race/test.outputs": transitioned},
	})
	if want := []string{outputs["plain"], outputs["race"]}; !reflect.DeepEqual(found, want) {
		t.Errorf("found %v, want %v", found, want)
	}
	withoutBep := d.candidateOutputDirsWithBepRoots(bazelinspect.TestOutputSources{})
	sort.Strings(withoutBep)
	if want := []string{outputs["plain"], outputs["stale"]}; !reflect.DeepEqual(withoutBep, want) {
		t.Errorf("without the BEP found %v, want %v", withoutBep, want)
	}
}

// An expected target is found in every root that one of its runs used.
func TestExpectedTargetOutputsSearchEveryBepRoot(t *testing.T) {
	d := newTestDoctor(t, Args{})
	testlogs := filepath.Join(d.workspace, "bazel-testlogs")
	transitioned := filepath.Join(d.workspace, "bazel-out", "k8-fastbuild-ST-1a2b", "testlogs")
	plain := filepath.Join(testlogs, "pkg", "plain", "test.outputs")
	race := filepath.Join(transitioned, "pkg", "race", "test.outputs")
	sharded := filepath.Join(testlogs, "pkg", "race", "shard_1_of_2", "test.outputs")
	for _, output := range []string{plain, race, sharded} {
		if err := os.MkdirAll(output, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	d.testlogs = testlogs
	found := d.expectedTargetOutputs([]string{"//pkg:plain", "//pkg:race"}, false,
		map[string][]string{"//pkg:race": {transitioned}})
	if want := [][]string{{plain}, {race}}; !reflect.DeepEqual(found, want) {
		t.Errorf("found %v, want %v", found, want)
	}
	d.testlogs = ""
	both := d.expectedTargetOutputs([]string{"//pkg:race"}, false, map[string][]string{"//pkg:race": {transitioned, testlogs}})
	if want := [][]string{{race, sharded}}; !reflect.DeepEqual(both, want) {
		t.Errorf("found %v in both roots, want %v", both, want)
	}
}

// An output key without a BEP root comes only from the local testlogs root or
// a staged root: a root added for other tests holds only stale copies of it.
func TestDiscoverBoundTasksTakesUnboundKeysOnlyFromTheLocalRoot(t *testing.T) {
	posixOnly(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	local := filepath.Join(root, "bazel-testlogs")
	transitioned := filepath.Join(root, "bazel-out", "k8-fastbuild-ST-1a2b", "testlogs")
	for _, output := range []string{
		filepath.Join(local, "pkg", "plain", "test.outputs"),
		filepath.Join(local, "pkg", "race", "test.outputs"),
		filepath.Join(transitioned, "pkg", "race", "test.outputs"),
		filepath.Join(transitioned, "pkg", "plain", "test.outputs"),
		filepath.Join(transitioned, "pkg", "other", "test.outputs"),
	} {
		writeFile(t, filepath.Join(output, "payloads", "tests", "span_events_1.json"), postPayload)
	}
	var stdout, stderr strings.Builder
	p := &poster{ctx: context.Background(), workers: 2, log: newPostLog("INFO", &stdout, &stderr, "")}
	disc, err := p.discoverBoundTasks([]scanRoot{{local, false}, {transitioned, false}},
		map[string]string{"pkg/race/test.outputs": transitioned}, local, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, output := range disc.outputs {
		got[output.outputKey] = output.scanRoot
	}
	want := map[string]string{"pkg/plain/test.outputs": local, "pkg/race/test.outputs": transitioned}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("outputs %v, want %v", got, want)
	}
}

// With optional freshness, a missing BEP falls back to local validation, so
// the other BEP's roots do not move the expected target's outputs.
func TestValidateKeepsExpectedOutputsLocalWhenAnOptionalBepIsMissing(t *testing.T) {
	result, stdout, stderr, _ := validate(t, `["//pkg:target"]`, func(request *Request) {
		root := filepath.Dir(filepath.Dir(request.Args.ReportJSON))
		// The other BEP's root for //pkg:target still exists, without the output.
		transitioned := filepath.Join(root, "bazel-out", "k8-fastbuild-ST-0123456789ab", "testlogs", "pkg", "target")
		if err := os.MkdirAll(transitioned, 0o755); err != nil {
			t.Fatal(err)
		}
		bep := transitionedBep(t, root, "")
		missing := filepath.Join(root, "missing.json")
		request.Args.BepJSON, request.BepFiles = []string{bep, missing}, []string{bep, missing}
		request.Args.FreshnessSource, request.Args.FreshnessMode = "bep", "optional"
	})
	if result.Status != "done" || result.ExitCode != 0 || !strings.Contains(stdout, "validated 1 test output") {
		t.Fatalf("status %s exit %d\nstdout %s\nstderr %s", result.Status, result.ExitCode, stdout, stderr)
	}
}

// bepResult is one TestResult that resultsBep writes.
type bepResult struct {
	label, outputs string
	run            int
}

// resultsBep writes a complete BEP whose test results name each result's
// test.outputs directory.
func resultsBep(t *testing.T, path string, results []bepResult) string {
	t.Helper()
	var labels []string
	ids := map[string][]string{}
	for _, result := range results {
		if _, seen := ids[result.label]; !seen {
			labels = append(labels, result.label)
		}
		ids[result.label] = append(ids[result.label], fmt.Sprintf(`{"testResult": {"label": %q, "run": %d, "shard": 1, "attempt": 1}}`, result.label, result.run))
	}
	var lines []string
	children := ""
	for _, label := range labels {
		children += fmt.Sprintf(`{"targetCompleted": {"label": %q, "configuration": {}}}, `, label)
	}
	lines = append(lines, `{"id": {"started": {}}, "started": {"uuid": "results"}, "children": [`+children+`{"buildFinished": {}}]}`)
	for _, label := range labels {
		lines = append(lines, fmt.Sprintf(`{"id": {"targetCompleted": {"label": %q, "configuration": {}}}, "completed": {"success": true}, "children": [%s, {"testSummary": {"label": %q, "configuration": {}}}]}`,
			label, strings.Join(ids[label], ", "), label))
	}
	for _, result := range results {
		lines = append(lines, fmt.Sprintf(`{"id": {"testResult": {"label": %q, "run": %d, "shard": 1, "attempt": 1}}, "testResult": {"status": "PASSED", "testActionOutput": [{"name": "test.outputs", "uri": "file://%s"}]}}`,
			result.label, result.run, result.outputs))
	}
	for _, label := range labels {
		lines = append(lines, fmt.Sprintf(`{"id": {"testSummary": {"label": %q, "configuration": {}}}, "testSummary": {"totalRunCount": %d, "runCount": %d, "shardCount": 1}}`,
			label, len(ids[label]), len(ids[label])))
	}
	lines = append(lines, `{"id": {"buildFinished": {}}, "finished": {"overallSuccess": true}, "lastMessage": true}`)
	writeFile(t, path, strings.Join(lines, "\n")+"\n")
	return path
}

// Without bazel-testlogs, the only BEP root still holds stale copies of other
// tests' outputs: it supplies only the outputs bound to it.
func TestPostProcessTakesOnlyBoundOutputsFromALoneBepRoot(t *testing.T) {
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
	if err := os.RemoveAll(f.testlogs); err != nil {
		t.Fatal(err)
	}
	f.request.Config.TestlogsDir = ""
	transitioned := filepath.Join(f.root, "bazel-out", "k8-fastbuild-ST-1a2b", "testlogs")
	for _, name := range []string{"race", "old"} {
		output := filepath.Join(transitioned, "pkg", name, "test.outputs")
		writeFile(t, filepath.Join(output, "payloads", "tests", "span_events_1.json"),
			strings.Replace(postPayload, `"test.name":"fixture"`, `"test.name":"`+name+`"`, 1))
		writeFile(t, filepath.Join(output, "bazel_target_metadata.json"),
			`{"bazel.target": "//pkg:`+name+`", "bazel.package": "pkg", "bazel.go.payload_selection": "module"}`)
	}
	// //pkg:old ran under a root that is not on this machine.
	elsewhere := filepath.Join(f.root, "bazel-out", "k8-fastbuild-ST-ffff", "testlogs", "pkg", "old", "test.outputs")
	bep := resultsBep(t, filepath.Join(f.root, "bep.json"), []bepResult{
		{"//pkg:race", filepath.Join(transitioned, "pkg", "race", "test.outputs"), 1},
		{"//pkg:old", elsewhere, 1},
	})
	f.request.Config.BepJSONFiles = []string{bep}
	f.request.Config.FreshnessSource, f.request.Config.FreshnessMode = "bep", "required"
	f.request.Config.FreshnessDisabledExplicitly = false
	f.request.Config.DryRun = false
	t.Setenv("DD_API_KEY", "secret-key")
	t.Setenv("DD_TEST_OPTIMIZATION_AGENTLESS_URL", server.URL)
	status, stdout, stderr, _ := f.run(t)
	if status == PostFallbackExit {
		t.Fatalf("fell back\nstdout %s\nstderr %s", stdout, stderr)
	}
	mu.Lock()
	defer mu.Unlock()
	all := strings.Join(bodies, "\n")
	if !strings.Contains(all, `"race"`) || strings.Contains(all, `"old"`) {
		t.Fatalf("uploaded the wrong outputs:\n%s\nstdout %s\nstderr %s", all, stdout, stderr)
	}
}

// Without expected targets or bazel-testlogs, the doctor finds outputs under
// the BEP's roots.
func TestValidateDiscoversBepRootsWithoutBazelTestlogs(t *testing.T) {
	result, stdout, stderr, _ := validate(t, `[]`, func(request *Request) {
		root := filepath.Dir(filepath.Dir(request.Args.ReportJSON))
		transitioned := filepath.Join(root, "bazel-out", "k8-fastbuild-ST-0123456789ab", "testlogs")
		if err := os.MkdirAll(transitioned, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(filepath.Join(root, "pkg"), filepath.Join(transitioned, "pkg")); err != nil {
			t.Fatal(err)
		}
		t.Setenv("TESTLOGS_DIR", "")
		bep := transitionedBep(t, root, "")
		request.Args.BepJSON, request.BepFiles = []string{bep}, []string{bep}
		request.Args.FreshnessSource, request.Args.FreshnessMode = "bep", "required"
	})
	if result.Status != "done" || result.ExitCode != 0 || !strings.Contains(stdout, "validated 1 test output") {
		t.Fatalf("status %s exit %d\nstdout %s\nstderr %s", result.Status, result.ExitCode, stdout, stderr)
	}
}

// With freshness disabled, the BEP does not move outputs to its roots.
func TestValidateIgnoresBepRootsWithFreshnessDisabled(t *testing.T) {
	for _, expected := range []string{`[]`, `["//pkg:target"]`} {
		t.Run(expected, func(t *testing.T) {
			result, stdout, stderr, _ := validate(t, expected, func(request *Request) {
				root := filepath.Dir(filepath.Dir(request.Args.ReportJSON))
				// The BEP's root for //pkg:target exists without the output.
				transitioned := filepath.Join(root, "bazel-out", "k8-fastbuild-ST-0123456789ab", "testlogs", "pkg", "target")
				if err := os.MkdirAll(transitioned, 0o755); err != nil {
					t.Fatal(err)
				}
				bep := transitionedBep(t, root, "")
				request.Args.BepJSON, request.BepFiles = []string{bep}, []string{bep}
				request.Args.FreshnessSource, request.Args.FreshnessMode = "bep", "disabled"
			})
			if result.Status != "done" || result.ExitCode != 0 || !strings.Contains(stdout, "validated 1 test output") {
				t.Fatalf("status %s exit %d\nstdout %s\nstderr %s", result.Status, result.ExitCode, stdout, stderr)
			}
		})
	}
}

// A stale copy of one run's output in another run's root is not fresh
// evidence for an expected target.
func TestValidateBindsExpectedOutputsToTheRunThatWroteThem(t *testing.T) {
	result, stdout, stderr, _ := validate(t, `["//pkg:target"]`, func(request *Request) {
		root := filepath.Dir(filepath.Dir(request.Args.ReportJSON))
		top := filepath.Join(root, "bazel-out", "k8-fastbuild", "testlogs")
		transitioned := filepath.Join(root, "bazel-out", "k8-fastbuild-ST-0123456789ab", "testlogs")
		if err := os.MkdirAll(top, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("TESTLOGS_DIR", top)
		sharded := filepath.Join(transitioned, "pkg", "target", "shard_1_of_2", "test.outputs")
		// The unsharded run wrote under bazel-testlogs, where its output is
		// missing; an earlier copy remains under the sharded run's root.
		for _, output := range []string{sharded, filepath.Join(transitioned, "pkg", "target", "test.outputs")} {
			writeFile(t, filepath.Join(output, "payloads", "tests", "span_events_1.json"), `{"events":[{"type":"test","content":{}}]}`)
			writeFile(t, filepath.Join(output, "bazel_target_metadata.json"),
				`{"bazel.target": "//pkg:target", "bazel.go.payload_selection": "module"}`)
		}
		bep := resultsBep(t, filepath.Join(root, "bep.json"), []bepResult{
			{"//pkg:target", sharded, 1},
			{"//pkg:target", filepath.Join(top, "pkg", "target", "test.outputs"), 2},
		})
		request.Args.BepJSON, request.BepFiles = []string{bep}, []string{bep}
		request.Args.FreshnessSource, request.Args.FreshnessMode = "bep", "required"
	})
	if result.Status != "done" || result.ExitCode == 0 {
		t.Fatalf("status %s exit %d\nstdout %s\nstderr %s", result.Status, result.ExitCode, stdout, stderr)
	}
}

// An expected target's run whose root is not on this machine keeps its
// output under bazel-testlogs.
func TestValidateKeepsExpectedOutputsWhoseBepRootIsMissing(t *testing.T) {
	result, stdout, stderr, _ := validate(t, `["//pkg:target"]`, func(request *Request) {
		root := filepath.Dir(filepath.Dir(request.Args.ReportJSON))
		top := filepath.Join(root, "bazel-out", "k8-fastbuild", "testlogs")
		transitioned := filepath.Join(root, "bazel-out", "k8-fastbuild-ST-0123456789ab", "testlogs")
		t.Setenv("TESTLOGS_DIR", top)
		sharded := filepath.Join(transitioned, "pkg", "target", "shard_1_of_2", "test.outputs")
		for _, output := range []string{sharded, filepath.Join(top, "pkg", "target", "test.outputs")} {
			writeFile(t, filepath.Join(output, "payloads", "tests", "span_events_1.json"), `{"events":[{"type":"test","content":{}}]}`)
			writeFile(t, filepath.Join(output, "bazel_target_metadata.json"),
				`{"bazel.target": "//pkg:target", "bazel.go.payload_selection": "module"}`)
		}
		elsewhere := filepath.Join(root, "bazel-out", "k8-fastbuild-ST-ffff", "testlogs", "pkg", "target", "test.outputs")
		bep := resultsBep(t, filepath.Join(root, "bep.json"), []bepResult{
			{"//pkg:target", sharded, 1},
			{"//pkg:target", elsewhere, 2},
		})
		request.Args.BepJSON, request.BepFiles = []string{bep}, []string{bep}
		request.Args.FreshnessSource, request.Args.FreshnessMode = "bep", "required"
	})
	if result.Status != "done" || result.ExitCode != 0 || !strings.Contains(stdout, "validated 2 test output") {
		t.Fatalf("status %s exit %d\nstdout %s\nstderr %s", result.Status, result.ExitCode, stdout, stderr)
	}
}

// With freshness disabled, a BEP read only to stage artifacts does not move
// outputs to its roots.
func TestValidateIgnoresBepRootsWhenTheBepOnlyStagesArtifacts(t *testing.T) {
	result, stdout, stderr, _ := validate(t, `["//pkg:target"]`, func(request *Request) {
		root := filepath.Dir(filepath.Dir(request.Args.ReportJSON))
		// The BEP's root for //pkg:target exists without the output.
		transitioned := filepath.Join(root, "bazel-out", "k8-fastbuild-ST-0123456789ab", "testlogs", "pkg", "target")
		if err := os.MkdirAll(transitioned, 0o755); err != nil {
			t.Fatal(err)
		}
		// The BEP names only the run's test.log, so it has nothing to stage.
		bep := transitionedBep(t, root, "")
		data, err := os.ReadFile(bep)
		if err != nil {
			t.Fatal(err)
		}
		outputs := "file://" + filepath.Join(root, "bazel-out", "k8-fastbuild-ST-0123456789ab", "testlogs", "pkg", "target")
		writeFile(t, bep, strings.Replace(string(data), `, {"name": "test.outputs", "uri": "`+outputs+`/test.outputs"}`, "", 1))
		request.Args.BepJSON, request.BepFiles = []string{bep}, []string{bep}
		request.Args.FreshnessSource, request.Args.FreshnessMode = "bep", "disabled"
		request.Args.ArtifactSource = "bep"
		request.Args.ArtifactStagingDir = filepath.Join(root, ".topt", "bep-artifacts")
	})
	if result.Status != "done" || result.ExitCode != 0 || !strings.Contains(stdout, "validated 1 test output") {
		t.Fatalf("status %s exit %d\nstdout %s\nstderr %s", result.Status, result.ExitCode, stdout, stderr)
	}
}

// //pkg/testlogs:target binds its key with the package, so the stale copy
// under bazel-testlogs is left out.
func TestValidateKeepsTheBepRootOfAPackageNamedTestlogs(t *testing.T) {
	result, stdout, stderr, _ := validate(t, `["//pkg/testlogs:target"]`, func(request *Request) {
		root := filepath.Dir(filepath.Dir(request.Args.ReportJSON))
		top := filepath.Join(root, "bazel-out", "k8-fastbuild", "testlogs")
		transitioned := filepath.Join(root, "bazel-out", "k8-fastbuild-ST-0123456789ab", "testlogs")
		t.Setenv("TESTLOGS_DIR", top)
		fresh := filepath.Join(transitioned, "pkg", "testlogs", "target", "test.outputs")
		stale := filepath.Join(top, "pkg", "testlogs", "target", "test.outputs")
		for output, selection := range map[string]string{fresh: "module", stale: "full_bundle_no_match"} {
			writeFile(t, filepath.Join(output, "payloads", "tests", "span_events_1.json"), `{"events":[{"type":"test","content":{}}]}`)
			writeFile(t, filepath.Join(output, "bazel_target_metadata.json"),
				`{"bazel.target": "//pkg/testlogs:target", "bazel.go.payload_selection": "`+selection+`"}`)
		}
		bep := resultsBep(t, filepath.Join(root, "bep.json"), []bepResult{{"//pkg/testlogs:target", fresh, 1}})
		request.Args.BepJSON, request.BepFiles = []string{bep}, []string{bep}
		request.Args.FreshnessSource, request.Args.FreshnessMode = "bep", "required"
	})
	if result.Status != "done" || result.ExitCode != 0 || !strings.Contains(stdout, "validated 1 test output") {
		t.Fatalf("status %s exit %d\nstdout %s\nstderr %s", result.Status, result.ExitCode, stdout, stderr)
	}
}

// //pkg/testlogs:target under the local testlogs root keeps its package in
// the evidence key, as the BEP's key does.
func TestValidateFindsFreshEvidenceForAPackageNamedTestlogs(t *testing.T) {
	for name, copied := range map[string]bool{"bazel-out root": false, "copied to a custom root": true} {
		t.Run(name, func(t *testing.T) { validateAPackageNamedTestlogs(t, copied) })
	}
}

// validateAPackageNamedTestlogs checks the outputs of //pkg/testlogs:target
// where the BEP names them, or, when copied, under a custom root that the
// BEP never names: Bazel writes BEP references only under its own roots.
func validateAPackageNamedTestlogs(t *testing.T, copied bool) {
	result, stdout, stderr, _ := validate(t, `["//pkg/testlogs:target"]`, func(request *Request) {
		root := filepath.Dir(filepath.Dir(request.Args.ReportJSON))
		top := filepath.Join(root, "bazel-out", "k8-fastbuild", "testlogs")
		reported := filepath.Join(top, "pkg", "testlogs", "target", "test.outputs")
		if copied {
			top = filepath.Join(root, "copy", "testlogs")
		}
		t.Setenv("TESTLOGS_DIR", top)
		output := filepath.Join(top, "pkg", "testlogs", "target", "test.outputs")
		writeFile(t, filepath.Join(output, "payloads", "tests", "span_events_1.json"), postPayload)
		writeFile(t, filepath.Join(output, "bazel_target_metadata.json"),
			`{"bazel.target": "//pkg/testlogs:target", "bazel.go.payload_selection": "module"}`)
		bep := resultsBep(t, filepath.Join(root, "bep.json"), []bepResult{{"//pkg/testlogs:target", reported, 1}})
		request.Args.BepJSON, request.BepFiles = []string{bep}, []string{bep}
		request.Args.FreshnessSource, request.Args.FreshnessMode = "bep", "required"
	})
	if result.Status != "done" || result.ExitCode != 0 || !strings.Contains(stdout, "validated 1 test output") {
		t.Fatalf("status %s exit %d\nstdout %s\nstderr %s", result.Status, result.ExitCode, stdout, stderr)
	}
}
