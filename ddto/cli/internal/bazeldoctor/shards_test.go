package bazeldoctor

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// targetsBep is a complete BEP, as the rules' complete_bep_json writes it, with
// one fresh attempt for each pkg target below root at the given status.
func targetsBep(t *testing.T, root string, statuses [][2]string) string {
	t.Helper()
	var children []any
	var lines []string
	add := func(event map[string]any) {
		data, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, string(data))
	}
	for _, target := range statuses {
		children = append(children, map[string]any{"targetCompleted": map[string]any{"label": "//pkg:" + target[0], "configuration": map[string]any{}}})
	}
	children = append(children, map[string]any{"buildFinished": map[string]any{}})
	add(map[string]any{"id": map[string]any{"started": map[string]any{}}, "started": map[string]any{"uuid": "shards-" + filepath.Base(root)}, "children": children})
	for _, target := range statuses {
		label, result := "//pkg:"+target[0], map[string]any{"label": "//pkg:" + target[0], "run": 1, "shard": 1, "attempt": 1}
		summary := map[string]any{"label": label, "configuration": map[string]any{}}
		add(map[string]any{"id": map[string]any{"targetCompleted": summary}, "completed": map[string]any{"success": true},
			"children": []any{map[string]any{"testResult": result}, map[string]any{"testSummary": summary}}})
		add(map[string]any{"id": map[string]any{"testResult": result}, "testResult": map[string]any{"status": target[1],
			"testActionOutput": []any{map[string]any{"name": "test.outputs",
				"uri": "file://" + filepath.ToSlash(root) + "/bazel-out/k8-fastbuild/testlogs/pkg/" + target[0] + "/test.outputs"}}}})
		add(map[string]any{"id": map[string]any{"testSummary": summary}, "testSummary": map[string]any{"totalRunCount": 1, "runCount": 1, "shardCount": 1}})
	}
	add(map[string]any{"id": map[string]any{"buildFinished": map[string]any{}}, "finished": map[string]any{"overallSuccess": true}, "lastMessage": true})
	return strings.Join(lines, "\n") + "\n"
}

func TestClassifyTestShards(t *testing.T) {
	first := execution{invocation: "one", label: "//pkg:test", configuration: "config", run: 1, shard: 0, attempt: 1,
		status: "PASSED", outputKeys: []string{"shard0/test.outputs"}}
	retry := first
	retry.attempt, retry.outputKeys = 2, []string{"retry/test.outputs"}
	with := func(e execution, status string) execution {
		e.status = status
		return e
	}
	shard := shardKey{"one", "//pkg:test", "config", 1, 0}
	selected := map[string]bool{"//pkg:test": true}
	provenRetry := map[pair]bool{{"//pkg:test", "retry/test.outputs"}: true}
	cases := []struct {
		name            string
		executions      []execution
		proven          map[pair]bool
		missing, failed []shardKey
	}{
		{"timeout without results", []execution{with(first, "TIMEOUT")}, nil, nil, []shardKey{shard}},
		{"failed without results", []execution{with(first, "FAILED")}, nil, nil, []shardKey{shard}},
		{"failed to build", []execution{with(first, "FAILED_TO_BUILD")}, nil, nil, []shardKey{shard}},
		{"passed without results", []execution{first}, nil, []shardKey{shard}, nil},
		{"unknown without results", []execution{with(first, "NO_STATUS")}, nil, []shardKey{shard}, nil},
		{"failed then passed without results", []execution{with(first, "TIMEOUT"), retry}, nil, []shardKey{shard}, nil},
		{"failed then proven", []execution{with(first, "TIMEOUT"), retry}, provenRetry, nil, nil},
		{"proven then failed without results", []execution{first, with(retry, "FAILED")},
			map[pair]bool{{"//pkg:test", "shard0/test.outputs"}: true}, nil, []shardKey{shard}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			missing, failed := classifyTestShards(c.executions, c.proven, selected, nil)
			if !reflect.DeepEqual(missing, c.missing) || !reflect.DeepEqual(failed, c.failed) {
				t.Fatalf("missing %v failed %v, want %v %v", missing, failed, c.missing, c.failed)
			}
			if _, found := missingTestShards(c.executions, c.proven, selected, nil); found != (len(c.missing) > 0) {
				t.Fatalf("missingTestShards found %v", found)
			}
		})
	}
}

// strictTwoTargets validates //pkg:target, which wrote test payloads, and
// //pkg:other, which wrote only its metadata, under a required BEP.
func strictTwoTargets(t *testing.T, otherStatus string) (Result, string, string) {
	result, stdout, stderr, _ := validate(t, `["//pkg:target", "//pkg:other"]`, func(request *Request) {
		root := filepath.Dir(request.ConfigPath)
		writeFile(t, filepath.Join(root, "pkg", "other", "test.outputs", "bazel_target_metadata.json"),
			`{"bazel.target": "//pkg:other", "bazel.go.payload_selection": "module"}`)
		bep := filepath.Join(root, "bep.json")
		writeFile(t, bep, targetsBep(t, root, [][2]string{{"target", "PASSED"}, {"other", otherStatus}}))
		request.BepFiles = []string{bep}
		request.Args.BepJSON = []string{bep}
		request.Args.FreshnessSource, request.Args.FreshnessMode = "bep", "required"
	})
	return result, stdout, stderr
}

// A test that times out writes no payloads; that is its outcome, so under a
// required BEP, as without one, the doctor warns.
func TestValidateStrictBepWarnsOnFailedShardWithoutPayloads(t *testing.T) {
	result, stdout, stderr := strictTwoTargets(t, "TIMEOUT")
	warning := "warning: failed shard produced no test-result evidence: //pkg:other configuration="
	if result.ExitCode != 0 || !strings.Contains(stderr, warning) ||
		!strings.Contains(stderr, "; its test process wrote no Test Optimization results") {
		t.Fatalf("result %+v\nstdout %s\nstderr %s", result, stdout, stderr)
	}
}

func TestValidateStrictBepFailsPassedShardWithoutPayloads(t *testing.T) {
	result, stdout, stderr := strictTwoTargets(t, "PASSED")
	if result.ExitCode != 1 || !strings.Contains(stderr, "fresh shard produced no test-result evidence: //pkg:other configuration=") {
		t.Fatalf("result %+v\nstdout %s\nstderr %s", result, stdout, stderr)
	}
}

// postTwoTargets runs post-process for //pkg:target, which wrote test payloads,
// and //pkg:other, which wrote only its metadata, under a required BEP.
func postTwoTargets(t *testing.T, otherStatus string) (int, string, string, string) {
	f := newPostFixture(t)
	f.validate("module")
	other := filepath.Join(f.testlogs, "pkg", "other", "test.outputs")
	writeFile(t, filepath.Join(other, "bazel_target_metadata.json"),
		`{"bazel.target": "//pkg:other", "bazel.package": "pkg", "bazel.go.payload_selection": "module"}`)
	bep := filepath.Join(f.root, "bep.json")
	writeFile(t, bep, targetsBep(t, f.root, [][2]string{{"target", "PASSED"}, {"other", otherStatus}}))
	f.request.Config.BepJSONFiles = []string{bep}
	f.request.Config.FreshnessSource, f.request.Config.FreshnessMode = "bep", "required"
	f.request.Config.FreshnessDisabledExplicitly = false
	f.request.Config.ExpectedTargets = []string{"//pkg:target", "//pkg:other"}
	status, stdout, stderr, _ := f.run(t)
	return status, stdout, stderr, other
}

func TestPostProcessAcceptsFailedShardWithoutPayloads(t *testing.T) {
	status, stdout, stderr, other := postTwoTargets(t, "TIMEOUT")
	warning := prefix + "warning: missing test payloads under " + other + "; its test process wrote no Test Optimization results\n"
	if status != 0 || !strings.Contains(stderr, warning) || strings.Contains(stderr, "produced no test-result evidence") {
		t.Fatalf("status %d\nstdout %s\nstderr %s", status, stdout, stderr)
	}
}

func TestPostProcessFailsPassedShardWithoutPayloads(t *testing.T) {
	status, stdout, stderr, _ := postTwoTargets(t, "PASSED")
	if status != 1 || !strings.Contains(stderr, "fresh shard produced no test-result evidence: //pkg:other configuration=") {
		t.Fatalf("status %d\nstdout %s\nstderr %s", status, stdout, stderr)
	}
}

// strictOtherOutput validates //pkg:target, which wrote test payloads, and
// //pkg:other, which wrote no payloads, under a required BEP. other's
// test.outputs holds sidecar, or is empty when sidecar is "".
func strictOtherOutput(t *testing.T, expected, otherStatus, sidecar string, requireMetadata bool) (Result, string, string) {
	result, stdout, stderr, _ := validate(t, expected, func(request *Request) {
		root := filepath.Dir(request.ConfigPath)
		other := filepath.Join(root, "pkg", "other", "test.outputs")
		if sidecar != "" {
			writeFile(t, filepath.Join(other, "bazel_target_metadata.json"), sidecar)
		} else if err := os.MkdirAll(other, 0o755); err != nil {
			t.Fatal(err)
		}
		if !requireMetadata {
			request.Config = json.RawMessage(strings.Replace(string(request.Config),
				`"require_bazel_metadata": true`, `"require_bazel_metadata": false`, 1))
		}
		bep := filepath.Join(root, "bep.json")
		writeFile(t, bep, targetsBep(t, root, [][2]string{{"target", "PASSED"}, {"other", otherStatus}}))
		request.BepFiles = []string{bep}
		request.Args.BepJSON = []string{bep}
		request.Args.FreshnessSource, request.Args.FreshnessMode = "bep", "required"
	})
	return result, stdout, stderr
}

// The sidecar of a failed shard without payloads still goes through the
// metadata checks, with and without expected targets.
func TestValidateChecksTheSidecarOfAFailedShardWithoutPayloads(t *testing.T) {
	for _, expected := range []string{`["//pkg:target", "//pkg:other"]`, `[]`} {
		t.Run(expected, func(t *testing.T) {
			result, stdout, stderr := strictOtherOutput(t, expected, "TIMEOUT",
				`{"bazel.target": "//pkg:other", "bazel.go.payload_selection": "full_bundle_no_match"}`, true)
			if result.ExitCode != 1 || !strings.Contains(stderr, "bazel.go.payload_selection='full_bundle_no_match'") {
				t.Fatalf("result %+v\nstdout %s\nstderr %s", result, stdout, stderr)
			}
		})
	}
}

// With optional metadata, a failed expected shard whose test.outputs is empty
// is found by its unique fresh match, and the shard check warns.
func TestValidateWarnsOnAnEmptyFailedShardWithOptionalMetadata(t *testing.T) {
	result, stdout, stderr := strictOtherOutput(t, `["//pkg:target", "//pkg:other"]`, "TIMEOUT", "", false)
	warning := "warning: failed shard produced no test-result evidence: //pkg:other configuration="
	if result.ExitCode != 0 || !strings.Contains(stderr, warning) {
		t.Fatalf("result %+v\nstdout %s\nstderr %s", result, stdout, stderr)
	}
}
