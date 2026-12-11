package validate

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// Change is a commit range DDCI can analyze. DDCI reads commits from the Git
// host, so Head must exist there.
type Change struct {
	Owner  string
	Repo   string
	Branch string
	Head   string
	Base   string
	// Pushed is true when Head was pushed to Branch by PrepareChange.
	Pushed bool
}

var repoSlug = regexp.MustCompile(`[:/]([^/:]+)/([^/]+?)(?:\.git)?/?$`)

// RepoSlug returns the owner and name of a remote URL such as
// git@github.com:owner/name.git or https://github.com/owner/name.
func RepoSlug(remote string) (string, string, error) {
	m := repoSlug.FindStringSubmatch(remote)
	if m == nil {
		return "", "", fmt.Errorf("cannot read owner/name from remote %q", remote)
	}
	return m[1], m[2], nil
}

// PrepareChange makes the source available to DDCI. A clean HEAD that is
// already the tip of the same branch on origin is used as is. Otherwise HEAD
// plus the uncommitted changes is committed (the caller's branch and index are
// not touched) and pushed to pushBranch, or to ddtest-validate/<commit> when
// pushBranch is empty. base defaults to the merge base of HEAD and origin's
// default branch.
func PrepareChange(s Source, base, pushBranch string) (Change, error) {
	var c Change
	var err error
	if c.Owner, c.Repo, err = RepoSlug(s.Origin); err != nil {
		return c, err
	}
	if base == "" {
		target := "origin/HEAD"
		if _, err := git(s.Root, nil, "rev-parse", "--verify", "--quiet", target); err != nil {
			target = "origin/main"
		}
		out, err := git(s.Root, nil, "merge-base", target, s.Commit)
		if err != nil {
			return c, fmt.Errorf("find base commit (pass --base): %w", err)
		}
		base = strings.TrimSpace(string(out))
	}
	c.Base = base
	c.Head = s.Commit
	if len(s.Patch) > 0 {
		// The commit only carries the working tree to DDCI, so it can fall
		// back to a fixed identity when git has none configured.
		var env []string
		if _, err := git(s.Root, nil, "var", "GIT_COMMITTER_IDENT"); err != nil {
			env = append(env, "GIT_COMMITTER_NAME=ddtest validate", "GIT_COMMITTER_EMAIL=ddtest-validate@localhost")
		}
		if _, err := git(s.Root, nil, "var", "GIT_AUTHOR_IDENT"); err != nil {
			env = append(env, "GIT_AUTHOR_NAME=ddtest validate", "GIT_AUTHOR_EMAIL=ddtest-validate@localhost")
		}
		out, err := git(s.Root, env, "commit-tree", s.Tree, "-p", s.Commit, "-m", "ddtest validate: uncommitted changes")
		if err != nil {
			return c, err
		}
		c.Head = strings.TrimSpace(string(out))
	} else if s.Branch != "" {
		out, err := git(s.Root, nil, "ls-remote", "origin", "refs/heads/"+s.Branch)
		if err != nil {
			return c, err
		}
		if remote, _, _ := strings.Cut(string(out), "\t"); remote == c.Head {
			c.Branch = s.Branch
			return c, nil
		}
	}
	c.Branch = pushBranch
	if c.Branch == "" {
		c.Branch = "ddtest-validate/" + c.Head[:12]
	}
	if _, err := git(s.Root, nil, "push", "--quiet", "--force", "origin", c.Head+":refs/heads/"+c.Branch); err != nil {
		return c, fmt.Errorf("push %s: %w", c.Branch, err)
	}
	c.Pushed = true
	return c, nil
}

// DDCIClient triggers and follows DDCI requests through the DDCI MCP server
// (streamable HTTP transport). Token returns the bearer token for each call.
type DDCIClient struct {
	URL     string
	Token   func(context.Context) (string, error)
	HTTP    *http.Client
	session string
	nextID  int
}

type DDCIRequest struct {
	ID     string
	Status string
	URL    string
}

// DDCITerminal lists the request statuses after which DDCI does no more work.
var DDCITerminal = map[string]bool{"SUCCESS": true, "FAILED": true}

// Trigger starts a change request, which runs change analysis and every task
// engine on the range.
func (c *DDCIClient) Trigger(ctx context.Context, ch Change) (DDCIRequest, error) {
	var out struct {
		RequestID string `json:"request_id"`
		StatusURL string `json:"status_url"`
	}
	err := c.call(ctx, "triggerDDCI", map[string]string{
		"repo_owner": ch.Owner, "repo_name": ch.Repo, "branch": ch.Branch,
		"head_commit": ch.Head, "base_commit": ch.Base,
	}, &out)
	return DDCIRequest{ID: out.RequestID, URL: out.StatusURL}, err
}

// Status reads a request's overall status.
func (c *DDCIClient) Status(ctx context.Context, id string) (DDCIRequest, error) {
	var out struct {
		Request struct {
			ID  string `json:"id"`
			URL string `json:"url"`
		} `json:"request"`
		Status string `json:"status"`
	}
	err := c.call(ctx, "getCIStatus", map[string]string{"request_id": id, "detail_level": "poll"}, &out)
	return DDCIRequest{ID: out.Request.ID, Status: out.Status, URL: out.Request.URL}, err
}

// Wait polls the request until it ends, calling progress whenever its status
// changes. A request DDCI has not indexed yet is retried until ctx ends.
func (c *DDCIClient) Wait(ctx context.Context, id string, every time.Duration, progress func(DDCIRequest)) (DDCIRequest, error) {
	var last DDCIRequest
	for {
		r, err := c.Status(ctx, id)
		if err == nil && r.Status != last.Status {
			last = r
			progress(r)
		}
		if err == nil && DDCITerminal[r.Status] {
			return r, nil
		}
		select {
		case <-ctx.Done():
			if err != nil {
				return last, fmt.Errorf("%w (last error: %v)", ctx.Err(), err)
			}
			return last, ctx.Err()
		case <-time.After(every):
		}
	}
}

type toolResult struct {
	Content []struct {
		Text string `json:"text"`
	} `json:"content"`
	IsError bool `json:"isError"`
}

func (c *DDCIClient) call(ctx context.Context, tool string, args any, out any) error {
	raw, err := c.rpcInSession(ctx, "tools/call", map[string]any{"name": tool, "arguments": args})
	if err != nil {
		return err
	}
	var res toolResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return fmt.Errorf("%s: %w", tool, err)
	}
	var text strings.Builder
	for _, part := range res.Content {
		text.WriteString(part.Text)
	}
	if res.IsError {
		return fmt.Errorf("%s: %s", tool, text.String())
	}
	if err := json.Unmarshal([]byte(text.String()), out); err != nil {
		return fmt.Errorf("%s: unexpected result %q: %w", tool, text.String(), err)
	}
	return nil
}

// rpcInSession opens a session on first use and once more if the server
// rejects the current one.
func (c *DDCIClient) rpcInSession(ctx context.Context, method string, params any) (json.RawMessage, error) {
	for attempt := 0; ; attempt++ {
		if c.session == "" {
			if err := c.initialize(ctx); err != nil {
				return nil, err
			}
		}
		raw, status, err := c.rpc(ctx, method, params, true)
		if err != nil && attempt == 0 && (status == http.StatusNotFound || status == http.StatusBadRequest) {
			c.session = ""
			continue
		}
		return raw, err
	}
}

func (c *DDCIClient) initialize(ctx context.Context) error {
	if _, _, err := c.rpc(ctx, "initialize", map[string]any{
		"protocolVersion": "2025-06-18",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]string{"name": "ddtest validate", "version": "1"},
	}, true); err != nil {
		return fmt.Errorf("open DDCI MCP session: %w", err)
	}
	_, _, err := c.rpc(ctx, "notifications/initialized", nil, false)
	return err
}

// rpc sends one JSON-RPC message. Requests (withID) return their result;
// notifications return nothing.
func (c *DDCIClient) rpc(ctx context.Context, method string, params any, withID bool) (json.RawMessage, int, error) {
	msg := map[string]any{"jsonrpc": "2.0", "method": method}
	if params != nil {
		msg["params"] = params
	}
	if withID {
		c.nextID++
		msg["id"] = c.nextID
	}
	body, err := json.Marshal(msg)
	if err != nil {
		return nil, 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL, bytes.NewReader(body))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if c.Token != nil {
		token, err := c.Token(ctx)
		if err != nil {
			return nil, 0, fmt.Errorf("DDCI token: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if c.session != "" {
		req.Header.Set("Mcp-Session-Id", c.session)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	if resp.StatusCode/100 != 2 {
		return nil, resp.StatusCode, fmt.Errorf("DDCI MCP %s: status %d: %s", method, resp.StatusCode, bytes.TrimSpace(data))
	}
	if id := resp.Header.Get("Mcp-Session-Id"); id != "" {
		c.session = id
	}
	if !withID {
		return nil, resp.StatusCode, nil
	}
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		data = lastSSEData(data)
	}
	var reply struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(data, &reply); err != nil {
		return nil, resp.StatusCode, fmt.Errorf("DDCI MCP %s: %w", method, err)
	}
	if reply.Error != nil {
		return nil, resp.StatusCode, errors.New("DDCI MCP " + method + ": " + reply.Error.Message)
	}
	return reply.Result, resp.StatusCode, nil
}

func lastSSEData(stream []byte) []byte {
	var last []byte
	sc := bufio.NewScanner(bytes.NewReader(stream))
	sc.Buffer(nil, 8<<20)
	for sc.Scan() {
		if rest, ok := bytes.CutPrefix(sc.Bytes(), []byte("data:")); ok {
			last = append([]byte(nil), bytes.TrimSpace(rest)...)
		}
	}
	return last
}
