package integration

import (
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
)

// codeCoverageSwitchCapture answers the settings request with Test Impact
// Analysis, test skipping and code coverage enabled. The "itr" profile of
// capture answers the skippable request with TestManaged.
type codeCoverageSwitchCapture struct {
	miniWireCapture
}

func (c *codeCoverageSwitchCapture) handler(w http.ResponseWriter, r *http.Request) {
	if strings.HasSuffix(r.URL.Path, "/setting") {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"data":{"id":"poc","type":"ci_app_test_service_libraries_settings","attributes":{"itr_enabled":true,"tests_skipping":true,"code_coverage":true,"require_git":false,"known_tests_enabled":false,"impacted_tests_enabled":false,"flaky_test_retries_enabled":false,"early_flake_detection":{"enabled":false},"test_management":{"enabled":false}}}}`)
		return
	}
	c.miniWireCapture.handler(w, r)
}

// DD_CIVISIBILITY_CODE_COVERAGE_ENABLED=false turns off the per-test coverage
// that the backend enabled, while Test Impact Analysis still skips the tests
// that the backend returns.
func TestMiniCodeCoverageEnvironmentSwitch(t *testing.T) {
	dir, driver := prepareMiniFixture(t)
	bin := filepath.Join(t.TempDir(), executableName("fixture.test"))
	if out, stderr, code := command(t, dir, testEnv("DD_CIVISIBILITY_ENABLED=false"), driver, "test", "--runtime=mini", "-c", "-o", bin, "-cover", "-covermode=atomic", "-coverpkg=./...", "."); code != 0 {
		t.Fatalf("compile mini: exit %d\n%s\n%s", code, out, stderr)
	}
	for _, tc := range []struct {
		name         string
		env          []string
		wantCoverage bool
	}{
		{name: "unset", wantCoverage: true},
		{name: "false", env: []string{"DD_CIVISIBILITY_CODE_COVERAGE_ENABLED=false"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &codeCoverageSwitchCapture{}
			c.profile = "itr"
			server := newServer(http.HandlerFunc(c.handler))
			defer server.Close()
			scratch := t.TempDir()
			env := testEnv(append([]string{"DD_CIVISIBILITY_ENABLED=true", "DD_CIVISIBILITY_AGENTLESS_ENABLED=true", "DD_CIVISIBILITY_AGENTLESS_URL=" + server.URL, "DD_TRACE_AGENT_URL=" + server.URL, "DD_API_KEY=x", "XDG_CACHE_HOME=" + scratch, "TMPDIR=" + scratch}, tc.env...)...)
			out, stderr, code := command(t, dir, env, bin, "-test.run=^Test(Pass|Managed)$")
			if code != 0 {
				t.Fatalf("fixture: exit %d\n%s\n%s", code, out, stderr)
			}
			c.mu.Lock()
			defer c.mu.Unlock()
			if len(c.failures) != 0 {
				t.Fatal(c.failures)
			}
			statuses := map[string]string{}
			skippedByITR := map[string]string{}
			sessionCoverage := ""
			sessionLinesPct := false
			for _, e := range c.events {
				content, _ := e["content"].(map[string]any)
				meta, _ := content["meta"].(map[string]any)
				switch e["type"] {
				case "test":
					name := fmt.Sprint(meta["test.name"])
					statuses[name] = fmt.Sprint(meta["test.status"])
					skippedByITR[name] = fmt.Sprint(meta["test.skipped_by_itr"])
				case "test_session_end":
					sessionCoverage = fmt.Sprint(meta["test.code_coverage.enabled"])
					metrics, _ := content["metrics"].(map[string]any)
					_, sessionLinesPct = metrics["test.code_coverage.lines_pct"]
				}
			}
			if statuses["TestPass"] != "pass" || statuses["TestManaged"] != "skip" || skippedByITR["TestManaged"] != "true" {
				t.Fatalf("Test Impact Analysis did not skip TestManaged: statuses %v skipped_by_itr %v", statuses, skippedByITR)
			}
			if want := fmt.Sprint(tc.wantCoverage); sessionCoverage != want {
				t.Fatalf("session test.code_coverage.enabled = %q, want %q", sessionCoverage, want)
			}
			if got := len(c.coverages) > 0; got != tc.wantCoverage {
				t.Fatalf("per-test coverage rows %d, want rows: %t", len(c.coverages), tc.wantCoverage)
			}
			// Go's coverage flags still give the session its aggregate coverage.
			if !sessionLinesPct {
				t.Fatal("session test.code_coverage.lines_pct missing")
			}
		})
	}
	for _, tc := range []struct {
		name string
		flag string
	}{
		{name: "experimental file coverage disabled by env", flag: "--experimental-file-coverage"},
		{name: "experimental context file coverage disabled by env", flag: "--experimental-file-coverage=context"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &codeCoverageSwitchCapture{}
			c.profile = "itr"
			server := newServer(http.HandlerFunc(c.handler))
			defer server.Close()
			scratch := t.TempDir()
			env := testEnv(
				"DD_CIVISIBILITY_ENABLED=true",
				"DD_CIVISIBILITY_AGENTLESS_ENABLED=true",
				"DD_CIVISIBILITY_AGENTLESS_URL="+server.URL,
				"DD_TRACE_AGENT_URL="+server.URL,
				"DD_API_KEY=x",
				"DD_TRACE_DEBUG=true",
				"DD_CIVISIBILITY_CODE_COVERAGE_ENABLED=false",
				"XDG_CACHE_HOME="+scratch,
				"TMPDIR="+scratch,
			)
			out, stderr, code := command(t, dir, env, driver, "test", "--runtime=mini", tc.flag, "-count=1", "-v", "-run=^Test(Pass|Managed)$", ".")
			if code != 0 {
				t.Fatalf("fixture: exit %d\n%s\n%s", code, out, stderr)
			}
			if want := `file coverage installed=false reason="DD_CIVISIBILITY_CODE_COVERAGE_ENABLED=false" context=false`; !strings.Contains(stderr, want) {
				t.Fatalf("build log lacks %q:\n%s", want, stderr)
			}
			if strings.Contains(stderr, "file coverage installed=true") {
				t.Fatalf("experimental file coverage was unexpectedly installed:\n%s", stderr)
			}
			if strings.Contains(stderr, "WARN: --experimental-file-coverage:") {
				t.Fatalf("unexpected experimental file coverage refusal warning:\n%s", stderr)
			}
			c.mu.Lock()
			defer c.mu.Unlock()
			if len(c.failures) != 0 {
				t.Fatal(c.failures)
			}
			statuses := map[string]string{}
			skippedByITR := map[string]string{}
			sessionCoverage := ""
			for _, e := range c.events {
				content, _ := e["content"].(map[string]any)
				meta, _ := content["meta"].(map[string]any)
				switch e["type"] {
				case "test":
					name := fmt.Sprint(meta["test.name"])
					statuses[name] = fmt.Sprint(meta["test.status"])
					skippedByITR[name] = fmt.Sprint(meta["test.skipped_by_itr"])
				case "test_session_end":
					sessionCoverage = fmt.Sprint(meta["test.code_coverage.enabled"])
				}
			}
			if statuses["TestPass"] != "pass" || statuses["TestManaged"] != "skip" || skippedByITR["TestManaged"] != "true" {
				t.Fatalf("Test Impact Analysis did not skip TestManaged: statuses %v skipped_by_itr %v", statuses, skippedByITR)
			}
			if sessionCoverage != "false" {
				t.Fatalf("session test.code_coverage.enabled = %q, want %q", sessionCoverage, "false")
			}
			if len(c.coverages) != 0 {
				t.Fatalf("per-test coverage rows %d, want 0", len(c.coverages))
			}
		})
	}
}
