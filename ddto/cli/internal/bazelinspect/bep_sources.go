package bazelinspect

import (
	"bytes"
	"os"
	"strings"

	"github.com/DataDog/ddtest/ddto/cli/internal/pyjson"
)

// BepTestOutputSources reads what the BEP reports about where each test ran
// and wrote its outputs, as _bep_test_output_sources does:
//
//   - roots maps each test label to the testlogs directory of its local
//     outputs. bazel-testlogs covers only the top-level configuration: a test
//     with its own configuration, such as a Go test that sets race, gotags or
//     pure, writes under bazel-out/<configuration>-ST-<hash>/testlogs.
//   - strategies maps each test.outputs key of an attempt that ran, rather than
//     came from a cache, to the strategy Bazel ran it with, such as remote or
//     linux-sandbox. Each attempt of a retried test has its own outputs, so an
//     attempt that fell back from remote execution keeps its own strategy.
//
// A file or line it cannot read adds nothing.
func BepTestOutputSources(files []string) (roots, strategies map[string]string) {
	roots, strategies = map[string]string{}, map[string]string{}
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		for _, line := range splitLines(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))) {
			if !bytes.Contains(line, []byte(`"testResult"`)) && !bytes.Contains(line, []byte(`"test_result"`)) {
				continue
			}
			readTestOutputSources(line, roots, strategies)
		}
	}
	return roots, strategies
}

func readTestOutputSources(line []byte, roots, strategies map[string]string) {
	value, err := parseJSON(line)
	if err != nil {
		return
	}
	event, ok := value.(*jsonObject)
	if !ok {
		return
	}
	id, ok := event.Lookup("id", nil).(*jsonObject)
	if !ok || id == nil {
		return
	}
	resultID, _ := coalesced(id, "testResult", "test_result", nil).(*jsonObject)
	result, _ := coalesced(event, "testResult", "test_result", nil).(*jsonObject)
	if resultID == nil || result == nil {
		return
	}
	label, _ := resultID.Lookup("label", nil).(string)
	outputs, _ := coalesced(result, "testActionOutput", "test_action_output", []any{}).([]any)
	if label == "" || !plainText(label) {
		return
	}
	if _, found := roots[label]; !found {
		if root := localTestlogsRoot(outputs); root != "" {
			roots[label] = root
		}
	}
	info := coalesced(result, "executionInfo", "execution_info", &jsonObject{})
	strategy, _ := coalesced(info, "strategy", "strategy", "").(string)
	cached := pyjson.Truthy(coalesced(result, "cachedLocally", "cached_locally", false)) ||
		pyjson.Truthy(coalesced(info, "cachedRemotely", "cached_remotely", false))
	if cached || strategy == "" || !plainText(strategy) {
		return
	}
	for _, output := range outputs {
		for _, key := range testOutputKeys(output) {
			strategies[key] = strategy
		}
	}
}

// localTestlogsRoot is the testlogs directory of the first local file that a
// TestResult's outputs name.
func localTestlogsRoot(outputs []any) string {
	for _, output := range outputs {
		object, ok := output.(*jsonObject)
		if !ok {
			continue
		}
		uri, _ := object.Lookup("uri", "").(string)
		if len(uri) < 7 || !strings.EqualFold(uri[:7], "file://") {
			continue
		}
		path, err := StripFileURI(uri)
		if err != nil {
			continue
		}
		path = strings.ReplaceAll(path, `\`, "/")
		// file:///C:/... names C:/... on Windows, as localArtifactPath reads it.
		if windowsDriveURIPath(path) {
			path = path[1:]
		}
		if index := strings.LastIndex(path, "/testlogs/"); index >= 0 {
			return path[:index] + "/testlogs"
		}
	}
	return ""
}

// testOutputKeys is the test.outputs keys that a TestResult output names, as
// the freshness evaluation reads them.
func testOutputKeys(output any) []string {
	candidates, err := canonicalOutputKeyCandidates(output, fileReferenceCandidates(output))
	if err != nil {
		return nil
	}
	name := stringField(output, "name")
	var keys []string
	for _, candidate := range candidates {
		key, err := bepTestOutputKey(candidate, name)
		if err == nil && strings.HasSuffix(key, "test.outputs") && !contains(keys, key) {
			keys = append(keys, key)
		}
	}
	return keys
}

// windowsDriveURIPath reports whether a file URI's path starts with a drive,
// such as /C:/.
func windowsDriveURIPath(path string) bool {
	return len(path) >= 4 && path[0] == '/' && path[2] == ':' && path[3] == '/' &&
		(path[1] >= 'A' && path[1] <= 'Z' || path[1] >= 'a' && path[1] <= 'z')
}
