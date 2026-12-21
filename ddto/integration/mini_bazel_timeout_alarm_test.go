package integration

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A remote executor kills a Bazel test at TEST_TIMEOUT without a grace
// period, so Mini moves testing's timeout before it: the alarm fires, Mini
// writes the results of the tests that finished and of the one that hung, and
// the process ends before Bazel would kill it.
func TestMiniBazelTimeoutAlarm(t *testing.T) {
	dir, driver := prepareMiniFixture(t)
	source := `package fixture_test

import (
	"testing"
	"time"
)

func TestAlarmFast(t *testing.T) {}

func TestAlarmHang(t *testing.T) { time.Sleep(time.Minute) }
`
	if err := os.WriteFile(filepath.Join(dir, "sample_test.go"), []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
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
	output := t.TempDir()
	env := testEnv("DD_CIVISIBILITY_ENABLED=true", "DD_TEST_OPTIMIZATION_PAYLOADS_IN_FILES=true",
		"DD_TEST_OPTIMIZATION_MANIFEST_FILE="+filepath.Join(cache, "manifest.txt"),
		"TEST_UNDECLARED_OUTPUTS_DIR="+output, "TEST_TIMEOUT=8")
	started := time.Now()
	// rules_go sets -test.timeout to TEST_TIMEOUT.
	stdout, stderr, code := command(t, dir, env, bin, "-test.run=^TestAlarm(Fast|Hang)$", "-test.timeout=8s")
	elapsed := time.Since(started)
	// An eight-second budget reserves a quarter of itself, two seconds.
	if code == 0 || elapsed >= 7*time.Second || !strings.Contains(stdout+stderr, "panic: test timed out after") {
		t.Fatalf("exit %d after %s, want testing's timeout before Bazel's:\n%s\n%s", code, elapsed, stdout, stderr)
	}
	capture := readBazelEvents(t, output)
	statuses := map[string]any{}
	for _, event := range capture.events {
		if event["type"] != "test" {
			continue
		}
		meta := event["content"].(map[string]any)["meta"].(map[string]any)
		statuses[meta["test.name"].(string)] = meta["test.status"]
	}
	if statuses["TestAlarmFast"] != "pass" || statuses["TestAlarmHang"] != "fail" {
		t.Fatalf("timed-out run lost its results: %v\n%s\n%s", statuses, stdout, stderr)
	}
}
