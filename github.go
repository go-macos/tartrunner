package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const apiBase = "https://api.github.com"

// maxBody bounds every response the program reads.
const maxBody = 8 << 20

// ReadToken reads the token from a file, refusing one that group or others can
// read. The token never travels in an argument, a URL or the environment.
func ReadToken(path string) (string, error) {
	st, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if st.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("%s: mode %o lets others read the token; chmod 600", path, st.Mode().Perm())
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	t := strings.TrimSpace(string(b))
	if t == "" {
		return "", fmt.Errorf("%s: empty token file", path)
	}
	return t, nil
}

// APIError is a non-2xx answer.
type APIError struct {
	Status int
	Method string
	Path   string
	Body   string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("%s %s: HTTP %d: %s", e.Method, e.Path, e.Status, e.Body)
}

// Runner is a self-hosted runner registered on the organisation.
type Runner struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"`
	Busy   bool   `json:"busy"`
}

// Group is an organisation runner group.
type Group struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	Visibility string `json:"visibility"`
}

// GitHub is the part of the REST API the program uses.
type GitHub interface {
	GroupID(ctx context.Context, org, name string) (int64, error)
	JITConfig(ctx context.Context, org, name string, group int64, labels []string) (cfg string, runnerID int64, err error)
	ListRunners(ctx context.Context, org string) ([]Runner, error)
	DeleteRunner(ctx context.Context, org string, id int64) error
	EnsureGroup(ctx context.Context, org string, spec GroupSpec) (Group, error)
	SetApprovalPolicy(ctx context.Context, org, policy string) error
}

// Client talks to the REST API. Base must be https://api.github.com except in
// tests, which build the struct directly.
type Client struct {
	Base  string
	Token string
	HTTP  *http.Client
}

// NewClient returns a client for api.github.com.
func NewClient(token string) *Client {
	return &Client{Base: apiBase, Token: token, HTTP: &http.Client{
		Timeout: 30 * time.Second,
		// A redirect would carry the Authorization header elsewhere: refuse.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.Base+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return &APIError{resp.StatusCode, method, path, strings.TrimSpace(string(data))}
	}
	if out == nil || len(data) == 0 {
		return nil
	}
	return json.Unmarshal(data, out)
}

func (c *Client) groups(ctx context.Context, org string) ([]Group, error) {
	var all []Group
	for page := 1; page < 50; page++ {
		var r struct {
			Groups []Group `json:"runner_groups"`
		}
		p := fmt.Sprintf("/orgs/%s/actions/runner-groups?per_page=100&page=%d", url.PathEscape(org), page)
		if err := c.do(ctx, "GET", p, nil, &r); err != nil {
			return nil, err
		}
		all = append(all, r.Groups...)
		if len(r.Groups) < 100 {
			return all, nil
		}
	}
	return nil, errors.New("more than 5000 runner groups")
}

// GroupID resolves a runner group name.
func (c *Client) GroupID(ctx context.Context, org, name string) (int64, error) {
	gs, err := c.groups(ctx, org)
	if err != nil {
		return 0, err
	}
	for _, g := range gs {
		if g.Name == name {
			return g.ID, nil
		}
	}
	return 0, fmt.Errorf("runner group %q not found in %s", name, org)
}

// JITConfig registers a just-in-time runner and returns its encoded config.
func (c *Client) JITConfig(ctx context.Context, org, name string, group int64, labels []string) (string, int64, error) {
	in := map[string]any{"name": name, "runner_group_id": group, "labels": labels, "work_folder": "_work"}
	var out struct {
		Runner Runner `json:"runner"`
		Config string `json:"encoded_jit_config"`
	}
	if err := c.do(ctx, "POST", "/orgs/"+url.PathEscape(org)+"/actions/runners/generate-jitconfig", in, &out); err != nil {
		return "", 0, err
	}
	if out.Config == "" {
		return "", 0, errors.New("generate-jitconfig answered without encoded_jit_config")
	}
	return out.Config, out.Runner.ID, nil
}

// ListRunners lists every runner of the organisation.
func (c *Client) ListRunners(ctx context.Context, org string) ([]Runner, error) {
	var all []Runner
	for page := 1; page < 100; page++ {
		var r struct {
			Runners []Runner `json:"runners"`
		}
		p := fmt.Sprintf("/orgs/%s/actions/runners?per_page=100&page=%d", url.PathEscape(org), page)
		if err := c.do(ctx, "GET", p, nil, &r); err != nil {
			return nil, err
		}
		all = append(all, r.Runners...)
		if len(r.Runners) < 100 {
			return all, nil
		}
	}
	return nil, errors.New("more than 10000 runners")
}

// DeleteRunner removes a runner; one already gone is not an error.
func (c *Client) DeleteRunner(ctx context.Context, org string, id int64) error {
	err := c.do(ctx, "DELETE", fmt.Sprintf("/orgs/%s/actions/runners/%d", url.PathEscape(org), id), nil, nil)
	var ae *APIError
	if errors.As(err, &ae) && ae.Status == http.StatusNotFound {
		return nil
	}
	return err
}

// pinnedRef reports whether a workflow reference ends in a tag or a full commit
// SHA, never a branch (a branch moves under the runner group's restriction).
func pinnedRef(w string) bool {
	i := strings.LastIndexByte(w, '@')
	if i < 0 {
		return false
	}
	ref := w[i+1:]
	if strings.HasPrefix(ref, "refs/tags/") {
		return len(ref) > len("refs/tags/")
	}
	if len(ref) != 40 {
		return false
	}
	for _, r := range ref {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// GroupSpec is the desired state of the runner group.
type GroupSpec struct {
	Name      string
	Repos     []string // names in the organisation
	Workflows []string // owner/repo/path@ref
}

// EnsureGroup creates the group, or brings an existing one to the spec: visibility
// selected, public repositories allowed (the repositories are public), restricted
// to the pinned workflows, admitting exactly the named repositories.
func (c *Client) EnsureGroup(ctx context.Context, org string, spec GroupSpec) (Group, error) {
	if spec.Name == "" || len(spec.Repos) == 0 || len(spec.Workflows) == 0 {
		return Group{}, errors.New("a group needs a name, repositories and a pinned workflow")
	}
	for _, w := range spec.Workflows {
		if !pinnedRef(w) {
			return Group{}, fmt.Errorf("workflow %q is not pinned: end it with @refs/tags/<tag> or @<40-hex sha>", w)
		}
	}
	ids := make([]int64, 0, len(spec.Repos))
	for _, r := range spec.Repos {
		var repo struct {
			ID int64 `json:"id"`
		}
		if err := c.do(ctx, "GET", "/repos/"+url.PathEscape(org)+"/"+url.PathEscape(r), nil, &repo); err != nil {
			return Group{}, err
		}
		ids = append(ids, repo.ID)
	}
	gs, err := c.groups(ctx, org)
	if err != nil {
		return Group{}, err
	}
	body := map[string]any{
		"name": spec.Name, "visibility": "selected", "allows_public_repositories": true,
		"restricted_to_workflows": true, "selected_workflows": spec.Workflows,
	}
	base := "/orgs/" + url.PathEscape(org) + "/actions/runner-groups"
	for _, g := range gs {
		if g.Name != spec.Name {
			continue
		}
		if err := c.do(ctx, "PATCH", fmt.Sprintf("%s/%d", base, g.ID), body, nil); err != nil {
			return Group{}, err
		}
		err := c.do(ctx, "PUT", fmt.Sprintf("%s/%d/repositories", base, g.ID), map[string]any{"selected_repository_ids": ids}, nil)
		return g, err
	}
	body["selected_repository_ids"] = ids
	var g Group
	err = c.do(ctx, "POST", base, body, &g)
	return g, err
}

// SetApprovalPolicy sets the fork pull request approval policy.
func (c *Client) SetApprovalPolicy(ctx context.Context, org, policy string) error {
	return c.do(ctx, "PUT", "/orgs/"+url.PathEscape(org)+"/actions/permissions/fork-pr-contributor-approval",
		map[string]string{"approval_policy": policy}, nil)
}
