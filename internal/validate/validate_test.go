package validate

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
)

func TestCollectSourceIncludesUntrackedAndKeepsIndex(t *testing.T) {
	dir := t.TempDir()
	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	run("init", "-q")
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "a.txt")
	run("commit", "-qm", "init")
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "new.txt"), []byte("new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := CollectSource(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Commit) != 40 {
		t.Fatalf("commit %q", s.Commit)
	}
	if got := ChangedFiles(s.Patch); !reflect.DeepEqual(got, []string{"a.txt", "new.txt"}) {
		t.Fatalf("changed files %v", got)
	}
	status, err := exec.Command("git", "-C", dir, "status", "--porcelain").Output()
	if err != nil {
		t.Fatal(err)
	}
	if string(status) != " M a.txt\n?? new.txt\n" {
		t.Fatalf("caller index changed: %q", status)
	}
}

func TestClientSubmitsSourceAndWaitsForResult(t *testing.T) {
	var submitted map[string]string
	polls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("DD-API-KEY"); got != "key" {
			t.Errorf("DD-API-KEY = %q", got)
		}
		switch {
		case r.Method == "POST" && r.URL.Path == "/v1/runs":
			if err := json.NewDecoder(r.Body).Decode(&submitted); err != nil {
				t.Error(err)
			}
			_, _ = w.Write([]byte(`{"run":{"id":"r1","status":"running","tasks":[{"key":"unit","status":"running"}]},"ui_url":"http://ui/r1"}`))
		case r.Method == "GET" && r.URL.Path == "/v1/runs/r1":
			polls++
			_, _ = w.Write([]byte(`{"run":{"id":"r1","status":"success","tasks":[{"key":"unit","status":"success"}]}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not found"}`))
		}
	}))
	defer srv.Close()

	c := Client{BaseURL: srv.URL + "/", APIKey: "key", HTTP: srv.Client()}
	run, link, err := c.Submit(context.Background(), Source{Root: "/repo", Commit: "abc", Patch: []byte("diff")}, []byte("tasks: []\n"))
	if err != nil {
		t.Fatal(err)
	}
	if run.ID != "r1" || link != "http://ui/r1" {
		t.Fatalf("run %+v, link %q", run, link)
	}
	if submitted["commit"] != "abc" || submitted["patch_base64"] != "ZGlmZg==" || submitted["config"] != "tasks: []\n" {
		t.Fatalf("submitted %v", submitted)
	}
	var seen []string
	run, err = c.Wait(context.Background(), "r1", func(r Run) { seen = append(seen, r.Status) })
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != "success" || polls != 1 || !reflect.DeepEqual(seen, []string{"success"}) {
		t.Fatalf("run %+v, polls %d, progress %v", run, polls, seen)
	}
}

func TestClientReportsServiceErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"bad task list"}`))
	}))
	defer srv.Close()
	_, _, err := Client{BaseURL: srv.URL, HTTP: srv.Client()}.Submit(context.Background(), Source{}, nil)
	if err == nil || err.Error() != "POST /v1/runs: status 400: bad task list" {
		t.Fatalf("err = %v", err)
	}
}
