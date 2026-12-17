// Package validate sends the current working tree to a remote validation
// service: the HEAD commit plus a binary patch of uncommitted changes
// (staged, unstaged and untracked), together with a task list.
package validate

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Source identifies the working tree being validated.
type Source struct {
	Root   string
	Commit string
	Branch string
	Origin string
	Patch  []byte
	// Tree is the tree object of the working tree, uncommitted changes
	// included. It equals HEAD's tree when Patch is empty.
	Tree string
}

func git(dir string, env []string, args ...string) ([]byte, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// CollectSource reads the repository at dir. The patch is computed against
// HEAD in a temporary index, so the caller's index is left untouched.
func CollectSource(dir string) (Source, error) {
	var s Source
	root, err := git(dir, nil, "rev-parse", "--show-toplevel")
	if err != nil {
		return s, err
	}
	s.Root = strings.TrimSpace(string(root))
	commit, err := git(s.Root, nil, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return s, err
	}
	s.Commit = strings.TrimSpace(string(commit))
	if branch, err := git(s.Root, nil, "symbolic-ref", "--quiet", "--short", "HEAD"); err == nil {
		s.Branch = strings.TrimSpace(string(branch))
	}
	if origin, err := git(s.Root, nil, "remote", "get-url", "origin"); err == nil {
		s.Origin = strings.TrimSpace(string(origin))
	}
	tmp, err := os.MkdirTemp("", "ddtest-validate-")
	if err != nil {
		return s, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	env := []string{"GIT_INDEX_FILE=" + filepath.Join(tmp, "index")}
	if _, err := git(s.Root, env, "read-tree", "HEAD"); err != nil {
		return s, err
	}
	if _, err := git(s.Root, env, "add", "--all", "--", "."); err != nil {
		return s, err
	}
	tree, err := git(s.Root, env, "write-tree")
	if err != nil {
		return s, err
	}
	s.Tree = strings.TrimSpace(string(tree))
	s.Patch, err = git(s.Root, env, "diff", "--cached", "--binary", "--no-color", "--no-ext-diff", "HEAD")
	return s, err
}

// ChangedFiles lists the paths a patch touches.
func ChangedFiles(patch []byte) []string {
	var files []string
	for _, line := range strings.Split(string(patch), "\n") {
		if rest, ok := strings.CutPrefix(line, "diff --git a/"); ok {
			if i := strings.Index(rest, " b/"); i >= 0 {
				files = append(files, rest[i+3:])
			}
		}
	}
	return files
}

type Task struct {
	Key      string `json:"key"`
	Status   string `json:"status"`
	CacheKey string `json:"cache_key"`
	JobID    string `json:"job_id"`
	Plan     *struct {
		Decision      string   `json:"decision"`
		Reason        string   `json:"reason"`
		RunnableFiles []string `json:"runnable_files"`
		Candidates    int      `json:"candidate_files"`
	} `json:"plan"`
	CachedFrom *struct {
		RunID string `json:"run_id"`
	} `json:"cached_from"`
}

type Run struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Error  string `json:"error"`
	Tasks  []Task `json:"tasks"`
}

type response struct {
	Run   Run    `json:"run"`
	UIURL string `json:"ui_url"`
	Error string `json:"error"`
}

// Client talks to the validation service. APIKey, when set, is sent in the
// DD-API-KEY header.
type Client struct {
	BaseURL string
	APIKey  string
	HTTP    *http.Client
}

func (c Client) do(ctx context.Context, method, path string, body any) (response, error) {
	var r response
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return r, err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.BaseURL, "/")+path, reader)
	if err != nil {
		return r, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.APIKey != "" {
		req.Header.Set("DD-API-KEY", c.APIKey)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return r, err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return r, fmt.Errorf("%s %s: status %d: %w", method, path, resp.StatusCode, err)
	}
	if resp.StatusCode/100 != 2 {
		return r, fmt.Errorf("%s %s: status %d: %s", method, path, resp.StatusCode, r.Error)
	}
	return r, nil
}

// Submit creates a validation run for the source and task list.
func (c Client) Submit(ctx context.Context, s Source, config []byte) (Run, string, error) {
	r, err := c.do(ctx, "POST", "/v1/runs", map[string]string{
		"repository":   s.Root,
		"origin":       s.Origin,
		"branch":       s.Branch,
		"commit":       s.Commit,
		"patch_base64": base64.StdEncoding.EncodeToString(s.Patch),
		"config":       string(config),
		"client":       "ddtest validate",
	})
	return r.Run, r.UIURL, err
}

var Terminal = map[string]bool{"success": true, "failed": true, "canceled": true, "skipped": true, "cached": true, "error": true}

// Wait polls the run until it ends, calling progress whenever a status changes.
func (c Client) Wait(ctx context.Context, id string, progress func(Run)) (Run, error) {
	last := ""
	for {
		r, err := c.do(ctx, "GET", "/v1/runs/"+id, nil)
		if err != nil {
			return r.Run, err
		}
		var b strings.Builder
		b.WriteString(r.Run.Status)
		for _, t := range r.Run.Tasks {
			b.WriteString(" " + t.Key + "=" + t.Status)
		}
		if b.String() != last {
			last = b.String()
			progress(r.Run)
		}
		if Terminal[r.Run.Status] {
			return r.Run, nil
		}
		select {
		case <-ctx.Done():
			return r.Run, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}
