package bazelinspect

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestBepTestOutputSources(t *testing.T) {
	dir := t.TempDir()
	first := filepath.Join(dir, "first.json")
	second := filepath.Join(dir, "second.json")
	if err := os.WriteFile(first, []byte(`{"id": {"started": {}}, "started": {"uuid": "u"}}
{"id": {"testResult": {"label": "//pkg:race", "run": 1, "shard": 1, "attempt": 1}}, "testResult": {"status": "PASSED", "testActionOutput": [{"name": "test.log", "uri": "file:///out/bazel-out/k8-fastbuild-ST-1a2b/testlogs/pkg/race/test.log"}, {"name": "test.outputs", "uri": "file:///out/bazel-out/k8-fastbuild-ST-1a2b/testlogs/pkg/race/test.outputs"}], "executionInfo": {"strategy": "remote"}}}
not json "testResult"
{"id": {"testResult": {"label": "//pkg:cached", "run": 1, "shard": 1, "attempt": 1}}, "testResult": {"status": "PASSED", "cachedLocally": true, "testActionOutput": [{"name": "test.outputs", "uri": "file:///out/bazel-out/k8-fastbuild/testlogs/pkg/cached/test.outputs"}], "executionInfo": {"strategy": "remote"}}}
{"id": {"testResult": {"label": "//pkg:remote_cache", "run": 1, "shard": 1, "attempt": 1}}, "testResult": {"status": "PASSED", "testActionOutput": [{"name": "test.outputs", "uri": "file:///out/bazel-out/k8-fastbuild/testlogs/pkg/remote_cache/test.outputs"}], "executionInfo": {"strategy": "remote", "cachedRemotely": true}}}
{"id": {"testResult": {"label": "//pkg:bytestream", "run": 1, "shard": 1, "attempt": 1}}, "testResult": {"status": "PASSED", "testActionOutput": [{"name": "test.outputs", "uri": "bytestream://remote/blobs/abc/1"}]}}
{"id": {"testResult": {"label": "//pkg:windows", "run": 1, "shard": 1, "attempt": 1}}, "testResult": {"status": "PASSED", "testActionOutput": [{"name": "test.outputs", "uri": "file:///C:/out/bazel-out/x64_windows-fastbuild-ST-1a2b/testlogs/pkg/windows/test.outputs"}]}}
{"id": {"testResult": {"label": "//pkg/testlogs:target", "run": 1, "shard": 1, "attempt": 1}}, "testResult": {"status": "PASSED", "testActionOutput": [{"name": "test.outputs", "uri": "file:///out/bazel-out/k8-fastbuild/testlogs/pkg/testlogs/target/test.outputs"}]}}
{"id": {"testResult": {"label": "//pkg:elsewhere", "run": 1, "shard": 1, "attempt": 1}}, "testResult": {"status": "PASSED", "testActionOutput": [{"name": "test.outputs", "uri": "file:///elsewhere/testlogs/pkg/elsewhere/test.outputs"}]}}
`), 0o600); err != nil {
		t.Fatal(err)
	}
	// Snake case, and a retried test whose attempts each keep their strategy.
	if err := os.WriteFile(second, []byte(`{"id": {"test_result": {"label": "//pkg:sharded", "run": 1, "shard": 2, "attempt": 1}}, "test_result": {"status": "FAILED", "test_action_output": [{"name": "test.outputs", "uri": "file:///out/bazel-out/k8-fastbuild/testlogs/pkg/sharded/shard_2_of_2/test_attempts/attempt_1.outputs"}], "execution_info": {"strategy": "remote"}}}
{"id": {"test_result": {"label": "//pkg:sharded", "run": 1, "shard": 2, "attempt": 2}}, "test_result": {"status": "PASSED", "test_action_output": [{"name": "test.outputs", "uri": "file:///out/bazel-out/k8-fastbuild/testlogs/pkg/sharded/shard_2_of_2/test.outputs"}], "execution_info": {"strategy": "linux-sandbox"}}}
`), 0o600); err != nil {
		t.Fatal(err)
	}
	sources := BepTestOutputSources([]string{first, filepath.Join(dir, "missing.json"), second})
	top := "/out/bazel-out/k8-fastbuild/testlogs"
	transitioned := "/out/bazel-out/k8-fastbuild-ST-1a2b/testlogs"
	windows := "C:/out/bazel-out/x64_windows-fastbuild-ST-1a2b/testlogs"
	// Cached results add nothing, and the root is the bazel-out one even under
	// a package named testlogs.
	wantRootsByLabel := map[string][]string{
		"//pkg:race":            {transitioned},
		"//pkg:sharded":         {top},
		"//pkg:windows":         {windows},
		"//pkg/testlogs:target": {top},
	}
	if !reflect.DeepEqual(sources.RootsByLabel, wantRootsByLabel) {
		t.Errorf("roots by label = %v, want %v", sources.RootsByLabel, wantRootsByLabel)
	}
	wantRootsByKey := map[string]string{
		"pkg/race/test.outputs": transitioned,
		"pkg/sharded/shard_2_of_2/test_attempts/attempt_1.outputs/test.outputs": top,
		"pkg/sharded/shard_2_of_2/test.outputs":                                 top,
		"pkg/windows/test.outputs":                                              windows,
		// The key keeps a package named testlogs, as discovery does.
		"pkg/testlogs/target/test.outputs": top,
	}
	if !reflect.DeepEqual(sources.RootsByKey, wantRootsByKey) {
		t.Errorf("roots by key = %v, want %v", sources.RootsByKey, wantRootsByKey)
	}
	// The key of an attempt's outputs is the freshness evaluation's.
	wantStrategies := map[string]string{
		"pkg/race/test.outputs": "remote",
		"pkg/sharded/shard_2_of_2/test_attempts/attempt_1.outputs/test.outputs": "remote",
		"pkg/sharded/shard_2_of_2/test.outputs":                                 "linux-sandbox",
	}
	if !reflect.DeepEqual(sources.Strategies, wantStrategies) {
		t.Errorf("strategies = %v, want %v", sources.Strategies, wantStrategies)
	}
}

// Two runs of a label in different roots keep their own roots.
func TestBepTestOutputSourcesBindEachKeyToItsOwnRun(t *testing.T) {
	bep := filepath.Join(t.TempDir(), "bep.json")
	if err := os.WriteFile(bep, []byte(`{"id": {"testResult": {"label": "//pkg:t", "run": 1, "shard": 1, "attempt": 1}}, "testResult": {"status": "PASSED", "testActionOutput": [{"name": "test.outputs", "uri": "file:///out/bazel-out/k8-fastbuild-ST-1a2b/testlogs/pkg/t/shard_1_of_2/test.outputs"}]}}
{"id": {"testResult": {"label": "//pkg:t", "run": 1, "shard": 0, "attempt": 1}}, "testResult": {"status": "PASSED", "testActionOutput": [{"name": "test.outputs", "uri": "file:///out/bazel-out/k8-fastbuild/testlogs/pkg/t/test.outputs"}]}}
`), 0o600); err != nil {
		t.Fatal(err)
	}
	sources := BepTestOutputSources([]string{bep})
	top, transitioned := "/out/bazel-out/k8-fastbuild/testlogs", "/out/bazel-out/k8-fastbuild-ST-1a2b/testlogs"
	if want := map[string][]string{"//pkg:t": {transitioned, top}}; !reflect.DeepEqual(sources.RootsByLabel, want) {
		t.Errorf("roots by label = %v, want %v", sources.RootsByLabel, want)
	}
	want := map[string]string{"pkg/t/shard_1_of_2/test.outputs": transitioned, "pkg/t/test.outputs": top}
	if !reflect.DeepEqual(sources.RootsByKey, want) {
		t.Errorf("roots by key = %v, want %v", sources.RootsByKey, want)
	}
}

func TestTestlogsRelativePathKeepsAPackageNamedTestlogs(t *testing.T) {
	for path, want := range map[string]string{
		"/out/bazel-out/k8-fastbuild/testlogs/pkg/testlogs/target/test.outputs": "pkg/testlogs/target/test.outputs",
		"bazel-out/k8-fastbuild-ST-1a2b/testlogs/pkg/a/test.outputs":            "pkg/a/test.outputs",
		"/ws/bazel-testlogs/pkg/testlogs/target/test.log":                       "pkg/testlogs/target/test.log",
		// The physical bazel-out root wins over a bazel-testlogs ancestor.
		"/data/bazel-testlogs/ws/bazel-out/k8-fastbuild-ST-1a2b/testlogs/pkg/a/test.outputs": "pkg/a/test.outputs",
		// Other layouts keep the part after their last testlogs component.
		"/elsewhere/testlogs/pkg/a/test.outputs":   "pkg/a/test.outputs",
		"C:/elsewhere/testlogs/pkg/a/test.outputs": "pkg/a/test.outputs",
		"x/testlogs/pkg/a/test.outputs":            "pkg/a/test.outputs",
		"pkg/a/test.outputs":                       "pkg/a/test.outputs",
	} {
		if got := TestlogsRelativePath(path); got != want {
			t.Errorf("TestlogsRelativePath(%q) = %q, want %q", path, got, want)
		}
	}
}

func TestRootRelativeTestOutputKeyKeepsEveryComponent(t *testing.T) {
	for path, want := range map[string]string{
		"pkg/testlogs/target/test.outputs":         "pkg/testlogs/target/test.outputs",
		`pkg\testlogs\target\test.outputs`:         "pkg/testlogs/target/test.outputs",
		"./pkg/testlogs/target/test.log":           "pkg/testlogs/target/test.outputs",
		"pkg/a/test.outputs/payloads/tests/x.json": "pkg/a/test.outputs",
	} {
		got, err := RootRelativeTestOutputKey(path)
		if err != nil || got != want {
			t.Errorf("RootRelativeTestOutputKey(%q) = %q, %v, want %q", path, got, err, want)
		}
	}
}
