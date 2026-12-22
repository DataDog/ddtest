package bazelinspect

import (
	"bytes"
	"os"
	"regexp"
	"strings"

	"github.com/DataDog/ddtest/ddto/cli/internal/pyjson"
)

// TestOutputSources is what the BEP reports about where tests ran and wrote
// their outputs, as _bep_test_output_sources reads it.
type TestOutputSources struct {
	// RootsByLabel maps each label to the testlogs roots of its results
	// that ran, in BEP order.
	RootsByLabel map[string][]string
	// RootsByKey maps each test.outputs key to the testlogs root of the
	// result that ran and wrote it.
	RootsByKey map[string]string
	// Strategies maps each test.outputs key to the strategy Bazel ran its
	// attempt with, such as remote or linux-sandbox.
	Strategies map[string]string
}

// BepTestOutputSources reads where the BEP says each test that ran wrote its
// outputs, and how, as _bep_test_output_sources does.
//
// bazel-testlogs covers only the top-level configuration: a test with its own
// configuration, such as a Go test that sets race, gotags or pure, writes under
// bazel-out/<configuration>-ST-<hash>/testlogs. Each test.outputs key takes the
// root of the result that wrote it, since two runs of a label can write to
// different roots. Each attempt of a retried test has its own outputs, so an
// attempt that fell back from remote execution keeps its own strategy.
//
// A cached result adds nothing: its outputs are an earlier run's. A file or
// line it cannot read adds nothing either.
func BepTestOutputSources(files []string) TestOutputSources {
	sources := TestOutputSources{map[string][]string{}, map[string]string{}, map[string]string{}}
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		for _, line := range splitLines(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))) {
			if !bytes.Contains(line, []byte(`"testResult"`)) && !bytes.Contains(line, []byte(`"test_result"`)) {
				continue
			}
			readTestOutputSources(line, sources)
		}
	}
	return sources
}

func readTestOutputSources(line []byte, sources TestOutputSources) {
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
	info := coalesced(result, "executionInfo", "execution_info", &jsonObject{})
	if pyjson.Truthy(coalesced(result, "cachedLocally", "cached_locally", false)) ||
		pyjson.Truthy(coalesced(info, "cachedRemotely", "cached_remotely", false)) {
		return
	}
	var keys []string
	for _, output := range outputs {
		for _, key := range testOutputKeys(output) {
			if !contains(keys, key) {
				keys = append(keys, key)
			}
		}
	}
	if root := localTestlogsRoot(outputs); root != "" {
		if !contains(sources.RootsByLabel[label], root) {
			sources.RootsByLabel[label] = append(sources.RootsByLabel[label], root)
		}
		for _, key := range keys {
			if _, found := sources.RootsByKey[key]; !found {
				sources.RootsByKey[key] = root
			}
		}
	}
	strategy, _ := coalesced(info, "strategy", "strategy", "").(string)
	if strategy == "" || !plainText(strategy) {
		return
	}
	for _, key := range keys {
		sources.Strategies[key] = strategy
	}
}

// localTestlogsRoot is the bazel-out/<configuration>/testlogs root of the
// first local file that a TestResult's outputs name. It is the first such
// directory in the path, so that a package named testlogs stays part of the
// output's key.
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
		if match := bazelOutTestlogsRoot.FindStringSubmatch(path); match != nil {
			return match[1]
		}
	}
	return ""
}

var bazelOutTestlogsRoot = regexp.MustCompile(`^(.*?/bazel-out/[^/]+/testlogs)/`)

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
