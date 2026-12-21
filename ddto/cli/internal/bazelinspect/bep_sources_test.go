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
{"id": {"testResult": {"label": "//pkg:windows", "run": 1, "shard": 1, "attempt": 1}}, "testResult": {"status": "PASSED", "cachedLocally": true, "testActionOutput": [{"name": "test.outputs", "uri": "file:///C:/out/bazel-out/x64_windows-fastbuild-ST-1a2b/testlogs/pkg/windows/test.outputs"}]}}
`), 0o600); err != nil {
		t.Fatal(err)
	}
	// Snake case, and a retried test whose attempts each keep their strategy.
	if err := os.WriteFile(second, []byte(`{"id": {"test_result": {"label": "//pkg:sharded", "run": 1, "shard": 2, "attempt": 1}}, "test_result": {"status": "FAILED", "test_action_output": [{"name": "test.outputs", "uri": "file:///out/bazel-out/k8-fastbuild/testlogs/pkg/sharded/shard_2_of_2/test_attempts/attempt_1.outputs"}], "execution_info": {"strategy": "remote"}}}
{"id": {"test_result": {"label": "//pkg:sharded", "run": 1, "shard": 2, "attempt": 2}}, "test_result": {"status": "PASSED", "test_action_output": [{"name": "test.outputs", "uri": "file:///out/bazel-out/k8-fastbuild/testlogs/pkg/sharded/shard_2_of_2/test.outputs"}], "execution_info": {"strategy": "linux-sandbox"}}}
`), 0o600); err != nil {
		t.Fatal(err)
	}
	roots, strategies := BepTestOutputSources([]string{first, filepath.Join(dir, "missing.json"), second})
	wantRoots := map[string]string{
		"//pkg:race":         "/out/bazel-out/k8-fastbuild-ST-1a2b/testlogs",
		"//pkg:cached":       "/out/bazel-out/k8-fastbuild/testlogs",
		"//pkg:remote_cache": "/out/bazel-out/k8-fastbuild/testlogs",
		"//pkg:sharded":      "/out/bazel-out/k8-fastbuild/testlogs",
		"//pkg:windows":      "C:/out/bazel-out/x64_windows-fastbuild-ST-1a2b/testlogs",
	}
	if !reflect.DeepEqual(roots, wantRoots) {
		t.Errorf("roots = %v, want %v", roots, wantRoots)
	}
	// The key of an attempt's outputs is the freshness evaluation's.
	wantStrategies := map[string]string{
		"pkg/race/test.outputs": "remote",
		"pkg/sharded/shard_2_of_2/test_attempts/attempt_1.outputs/test.outputs": "remote",
		"pkg/sharded/shard_2_of_2/test.outputs":                                 "linux-sandbox",
	}
	if !reflect.DeepEqual(strategies, wantStrategies) {
		t.Errorf("strategies = %v, want %v", strategies, wantStrategies)
	}
}
