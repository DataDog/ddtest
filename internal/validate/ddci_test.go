package validate

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRepoSlug(t *testing.T) {
	for remote, want := range map[string]string{
		"git@github.com:ddoghq/ddci-project-test.git":     "ddoghq/ddci-project-test",
		"https://github.com/DataDog/ddtest":               "DataDog/ddtest",
		"https://github.com/DataDog/ddtest.git/":          "DataDog/ddtest",
		"ssh://git@github.com/DataDog/dd-trace-go.v1.git": "DataDog/dd-trace-go.v1",
	} {
		owner, name, err := RepoSlug(remote)
		if err != nil || owner+"/"+name != want {
			t.Errorf("RepoSlug(%q) = %q, %q, %v; want %s", remote, owner, name, err, want)
		}
	}
	if _, _, err := RepoSlug("repo"); err == nil {
		t.Error("RepoSlug accepted a remote without owner")
	}
}

// newRepoWithOrigin returns a clone of a bare repository whose main branch
// has one commit, plus the bare repository's path.
func newRepoWithOrigin(t *testing.T) (string, string, func(...string) string) {
	t.Helper()
	tmp := t.TempDir()
	bare, dir := filepath.Join(tmp, "github.com", "owner", "repo.git"), filepath.Join(tmp, "work")
	git := func(cwd string) func(...string) string {
		return func(args ...string) string {
			cmd := exec.Command("git", args...)
			cmd.Dir = cwd
			cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("git %v: %v: %s", args, err, out)
			}
			return strings.TrimSpace(string(out))
		}
	}
	git(tmp)("init", "-q", "--bare", "-b", "main", bare)
	git(tmp)("clone", "-q", bare, dir)
	run := git(dir)
	run("checkout", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "a.txt")
	run("commit", "-qm", "init")
	run("push", "-q", "-u", "origin", "main")
	run("remote", "set-head", "origin", "main")
	return dir, bare, run
}

func TestPrepareChangeUsesPushedCleanBranch(t *testing.T) {
	dir, _, run := newRepoWithOrigin(t)
	run("checkout", "-q", "-b", "feature")
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("commit", "-qam", "change")
	run("push", "-q", "origin", "feature")
	s, err := CollectSource(dir)
	if err != nil {
		t.Fatal(err)
	}
	c, err := PrepareChange(s, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if c.Pushed || c.Branch != "feature" || c.Head != s.Commit || c.Base != run("rev-parse", "main") {
		t.Fatalf("change %+v", c)
	}
	if c.Owner != "owner" || c.Repo != "repo" {
		t.Fatalf("slug %s/%s", c.Owner, c.Repo)
	}
}

func TestPrepareChangePushesUncommittedChanges(t *testing.T) {
	dir, bare, run := newRepoWithOrigin(t)
	if err := os.WriteFile(filepath.Join(dir, "new.txt"), []byte("new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := CollectSource(dir)
	if err != nil {
		t.Fatal(err)
	}
	c, err := PrepareChange(s, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !c.Pushed || c.Head == s.Commit || c.Branch != "ddtest-validate/"+c.Head[:12] {
		t.Fatalf("change %+v", c)
	}
	if got := run("--git-dir", bare, "rev-parse", "refs/heads/"+c.Branch); got != c.Head {
		t.Fatalf("remote branch at %s, want %s", got, c.Head)
	}
	if got := run("--git-dir", bare, "show", c.Head+":new.txt"); got != "new" {
		t.Fatalf("pushed commit has new.txt = %q", got)
	}
	if got := run("rev-parse", c.Head+"^"); got != s.Commit {
		t.Fatalf("pushed commit parent %s, want HEAD %s", got, s.Commit)
	}
	if got := run("status", "--porcelain"); got != "?? new.txt" {
		t.Fatalf("working tree changed: %q", got)
	}
}

// fakeDDCIMCP answers initialize, triggerDDCI and getCIStatus. getCIStatus
// reports statuses in order, repeating the last one.
func fakeDDCIMCP(t *testing.T, statuses []string, triggered *map[string]string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var msg struct {
			ID     *int   `json:"id"`
			Method string `json:"method"`
			Params struct {
				Name      string            `json:"name"`
				Arguments map[string]string `json:"arguments"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
			t.Error(err)
		}
		if msg.ID == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if msg.Method != "initialize" && r.Header.Get("Mcp-Session-Id") != "s1" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var result any
		text := func(v any) any {
			data, _ := json.Marshal(v)
			return map[string]any{"content": []map[string]string{{"type": "text", "text": string(data)}}}
		}
		switch {
		case msg.Method == "initialize":
			w.Header().Set("Mcp-Session-Id", "s1")
			result = map[string]any{"protocolVersion": "2025-06-18"}
		case msg.Params.Name == "triggerDDCI":
			*triggered = msg.Params.Arguments
			result = text(map[string]string{"request_id": "42", "status_url": "https://ui/42"})
		case msg.Params.Name == "getCIStatus":
			status := statuses[0]
			if len(statuses) > 1 {
				statuses = statuses[1:]
			}
			result = text(map[string]any{"request": map[string]string{"id": msg.Params.Arguments["request_id"], "url": "https://ui/42"}, "status": status})
		default:
			result = map[string]any{"isError": true, "content": []map[string]string{{"type": "text", "text": "unknown tool"}}}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		data, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": *msg.ID, "result": result})
		_, _ = w.Write([]byte("event: message\ndata: " + string(data) + "\n\n"))
	}))
}

func TestDDCIClientTriggersAndWaits(t *testing.T) {
	var triggered map[string]string
	srv := fakeDDCIMCP(t, []string{"CREATED", "CREATED", "CHANGE_ANALYSIS_STARTED", "FAILED"}, &triggered)
	defer srv.Close()
	c := &DDCIClient{URL: srv.URL, HTTP: srv.Client(), Token: func(context.Context) (string, error) { return "tok", nil }}
	ch := Change{Owner: "o", Repo: "r", Branch: "b", Head: "h", Base: "base"}
	req, err := c.Trigger(context.Background(), ch)
	if err != nil {
		t.Fatal(err)
	}
	if req.ID != "42" || req.URL != "https://ui/42" {
		t.Fatalf("request %+v", req)
	}
	want := map[string]string{"repo_owner": "o", "repo_name": "r", "branch": "b", "head_commit": "h", "base_commit": "base"}
	for k, v := range want {
		if triggered[k] != v {
			t.Fatalf("triggered with %v, want %v", triggered, want)
		}
	}
	var seen []string
	final, err := c.Wait(context.Background(), req.ID, time.Millisecond, func(r DDCIRequest) { seen = append(seen, r.Status) })
	if err != nil {
		t.Fatal(err)
	}
	if final.Status != "FAILED" || strings.Join(seen, ",") != "CREATED,CHANGE_ANALYSIS_STARTED,FAILED" {
		t.Fatalf("final %+v, progress %v", final, seen)
	}
}

func TestDDCIClientReopensExpiredSession(t *testing.T) {
	var triggered map[string]string
	srv := fakeDDCIMCP(t, []string{"SUCCESS"}, &triggered)
	defer srv.Close()
	c := &DDCIClient{URL: srv.URL, HTTP: srv.Client(), Token: func(context.Context) (string, error) { return "tok", nil }, session: "stale"}
	if r, err := c.Status(context.Background(), "42"); err != nil || r.Status != "SUCCESS" {
		t.Fatalf("status %+v, %v", r, err)
	}
}

func TestDDCIClientReportsToolErrors(t *testing.T) {
	srv := fakeDDCIMCP(t, nil, new(map[string]string))
	defer srv.Close()
	c := &DDCIClient{URL: srv.URL, HTTP: srv.Client(), Token: func(context.Context) (string, error) { return "tok", nil }}
	var out struct{}
	if err := c.call(context.Background(), "nope", map[string]string{}, &out); err == nil || !strings.Contains(err.Error(), "unknown tool") {
		t.Fatalf("err = %v", err)
	}
}
