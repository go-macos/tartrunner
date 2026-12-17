package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeTart struct {
	mu        sync.Mutex
	vms       []string
	calls     []string
	execErr   map[string]error // keyed by the first argv word
	cloneErr  error
	execStdin string
	readyAt   int // Exec "/usr/bin/true" fails this many times first
}

func (f *fakeTart) rec(s string) { f.mu.Lock(); f.calls = append(f.calls, s); f.mu.Unlock() }

func (f *fakeTart) List(context.Context) ([]string, error) { return f.vms, nil }
func (f *fakeTart) Clone(_ context.Context, src, name string) error {
	f.rec("clone " + src + " " + name)
	return f.cloneErr
}
func (f *fakeTart) Start(_ context.Context, name string) (func() error, error) {
	f.rec("start " + name)
	return func() error { return nil }, nil
}
func (f *fakeTart) Exec(_ context.Context, name string, in io.Reader, argv ...string) ([]byte, error) {
	f.rec("exec " + name + " " + strings.Join(argv, " "))
	if argv[0] == "/usr/bin/true" && f.readyAt > 0 {
		f.readyAt--
		return nil, errors.New("not ready")
	}
	if in != nil {
		b, _ := io.ReadAll(in)
		f.mu.Lock()
		f.execStdin += string(b)
		f.mu.Unlock()
	}
	if argv[0] == "/usr/local/go/bin/go" {
		return []byte("go version go1.27.3 darwin/arm64"), nil
	}
	return nil, f.execErr[argv[0]]
}
func (f *fakeTart) Stop(_ context.Context, name string) error   { f.rec("stop " + name); return nil }
func (f *fakeTart) Delete(_ context.Context, name string) error { f.rec("delete " + name); return nil }
func (f *fakeTart) Rename(_ context.Context, a, b string) error {
	f.rec("rename " + a + " " + b)
	return nil
}

func (f *fakeTart) has(prefix string) bool {
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			return true
		}
	}
	return false
}

type fakeGH struct {
	runners []Runner
	deleted []int64
	jitErr  error
	spec    GroupSpec
	policy  string
}

func (g *fakeGH) GroupID(context.Context, string, string) (int64, error) { return 7, nil }
func (g *fakeGH) JITConfig(_ context.Context, _, name string, _ int64, _ []string) (string, int64, error) {
	return "SECRETCFG", 42, g.jitErr
}
func (g *fakeGH) ListRunners(context.Context, string) ([]Runner, error) { return g.runners, nil }
func (g *fakeGH) DeleteRunner(_ context.Context, _ string, id int64) error {
	g.deleted = append(g.deleted, id)
	return nil
}
func (g *fakeGH) EnsureGroup(_ context.Context, _ string, s GroupSpec) (Group, error) {
	g.spec = s
	return Group{ID: 9, Name: s.Name}, nil
}
func (g *fakeGH) SetApprovalPolicy(_ context.Context, _, p string) error { g.policy = p; return nil }

func testPool(t *fakeTart, g *fakeGH) *Pool {
	return &Pool{
		Cfg: Config{Org: "o", Group: "g", Image: "ghr-image-x", Slots: 1, Labels: DefaultLabels,
			BootWait: time.Second, JobTimeout: time.Minute, Backoff: time.Millisecond, MaxBackoff: 2 * time.Millisecond},
		Tart: t, GH: g, NewID: func() string { return "abc" },
		Sleep: func(context.Context, time.Duration) {},
	}
}

func TestRunOneHappyPath(t *testing.T) {
	ft, g := &fakeTart{readyAt: 2}, &fakeGH{}
	name, err := testPool(ft, g).RunOne(context.Background())
	if err != nil || name != "ghr-job-abc" {
		t.Fatal(name, err)
	}
	if !ft.has("clone ghr-image-x ghr-job-abc") || !ft.has("start ") || !ft.has("stop ghr-job-abc") || !ft.has("delete ghr-job-abc") {
		t.Fatal(ft.calls)
	}
	if ft.execStdin != "SECRETCFG\n" {
		t.Fatalf("jit config must arrive on stdin, got %q", ft.execStdin)
	}
	for _, c := range ft.calls {
		if strings.Contains(c, "SECRETCFG") {
			t.Fatal("jit config leaked into argv:", c)
		}
	}
	if len(g.deleted) != 1 || g.deleted[0] != 42 {
		t.Fatal(g.deleted)
	}
}

func TestRunOneFailuresStillDestroy(t *testing.T) {
	ft, g := &fakeTart{cloneErr: errors.New("boom")}, &fakeGH{}
	if _, err := testPool(ft, g).RunOne(context.Background()); err == nil {
		t.Fatal("want error")
	}
	if !ft.has("delete ghr-job-abc") {
		t.Fatal("must delete even when clone failed", ft.calls)
	}
	ft, g = &fakeTart{}, &fakeGH{jitErr: errors.New("422")}
	if _, err := testPool(ft, g).RunOne(context.Background()); err == nil || !ft.has("delete ") {
		t.Fatal(err, ft.calls)
	}
	ft, g = &fakeTart{readyAt: 1 << 30}, &fakeGH{}
	p := testPool(ft, g)
	p.Cfg.BootWait = 0
	if _, err := p.RunOne(context.Background()); err == nil || !strings.Contains(err.Error(), "not reachable") {
		t.Fatal(err)
	}
	ft, g = &fakeTart{execErr: map[string]error{"/bin/sh": errors.New("runner died")}}, &fakeGH{}
	if _, err := testPool(ft, g).RunOne(context.Background()); err == nil || len(g.deleted) != 1 {
		t.Fatal(err, g.deleted)
	}
}

func TestCleanOrphansTouchesOnlyJobPrefix(t *testing.T) {
	ft := &fakeTart{vms: []string{"tahoe-claude", "ghr-job-old", "ghr-image-x", "debian"}}
	g := &fakeGH{runners: []Runner{{ID: 1, Name: "ghr-job-old"}, {ID: 2, Name: "someone-else"}, {ID: 3, Name: "ghr-job-busy", Busy: true}}}
	if err := testPool(ft, g).CleanOrphans(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, c := range ft.calls {
		if !strings.HasSuffix(c, "ghr-job-old") {
			t.Fatal("touched a VM it does not own:", c)
		}
	}
	if len(g.deleted) != 1 || g.deleted[0] != 1 {
		t.Fatal(g.deleted)
	}
}

func TestRunStopsOnCancelAndValidates(t *testing.T) {
	ft, g := &fakeTart{}, &fakeGH{}
	p := testPool(ft, g)
	p.Cfg.Slots = 3
	if p.Run(context.Background()) == nil {
		t.Fatal("3 slots must be refused")
	}
	p = testPool(ft, g)
	p.Cfg.Image = "tahoe-claude"
	if p.Cfg.Validate() == nil {
		t.Fatal("an image outside ghr-image- must be refused")
	}
	// a failing slot backs off, then stops with the context
	ft = &fakeTart{cloneErr: errors.New("x")}
	p = testPool(ft, g)
	ctx, cancel := context.WithCancel(context.Background())
	n := 0
	p.Sleep = func(context.Context, time.Duration) {
		if n++; n == 3 {
			cancel()
		}
	}
	if err := p.Run(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestReadToken(t *testing.T) {
	d := t.TempDir()
	f := filepath.Join(d, "tok")
	os.WriteFile(f, []byte(" abc\n"), 0o600)
	if tok, err := ReadToken(f); err != nil || tok != "abc" {
		t.Fatal(tok, err)
	}
	os.Chmod(f, 0o644)
	if _, err := ReadToken(f); err == nil {
		t.Fatal("a world-readable token file must be refused")
	}
	os.Chmod(f, 0o600)
	os.WriteFile(f, nil, 0o600)
	if _, err := ReadToken(f); err == nil {
		t.Fatal("empty")
	}
	if _, err := ReadToken(filepath.Join(d, "none")); err == nil {
		t.Fatal("missing")
	}
}

func apiServer(t *testing.T, h func(w http.ResponseWriter, r *http.Request, body map[string]any)) *Client {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			t.Error("missing bearer token")
		}
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		h(w, r, b)
	}))
	t.Cleanup(srv.Close)
	return &Client{Base: srv.URL, Token: "tok", HTTP: srv.Client()}
}

func TestClientJITAndRunners(t *testing.T) {
	c := apiServer(t, func(w http.ResponseWriter, r *http.Request, b map[string]any) {
		switch {
		case r.URL.Path == "/orgs/o/actions/runners/generate-jitconfig":
			if b["name"] != "ghr-job-1" || b["runner_group_id"] != float64(7) {
				t.Error(b)
			}
			fmt.Fprint(w, `{"runner":{"id":5},"encoded_jit_config":"CFG"}`)
		case r.Method == "GET" && r.URL.Path == "/orgs/o/actions/runners":
			fmt.Fprint(w, `{"runners":[{"id":5,"name":"ghr-job-1"}]}`)
		case r.Method == "DELETE" && r.URL.Path == "/orgs/o/actions/runners/5":
			w.WriteHeader(204)
		case r.Method == "DELETE":
			w.WriteHeader(404)
		case r.URL.Path == "/orgs/o/actions/runner-groups":
			fmt.Fprint(w, `{"runner_groups":[{"id":7,"name":"g"}]}`)
		}
	})
	ctx := context.Background()
	cfg, id, err := c.JITConfig(ctx, "o", "ghr-job-1", 7, []string{"x"})
	if err != nil || cfg != "CFG" || id != 5 {
		t.Fatal(cfg, id, err)
	}
	if rs, err := c.ListRunners(ctx, "o"); err != nil || len(rs) != 1 {
		t.Fatal(rs, err)
	}
	if c.DeleteRunner(ctx, "o", 5) != nil || c.DeleteRunner(ctx, "o", 6) != nil {
		t.Fatal("delete, and 404 is fine")
	}
	if id, err := c.GroupID(ctx, "o", "g"); err != nil || id != 7 {
		t.Fatal(id, err)
	}
	if _, err := c.GroupID(ctx, "o", "nope"); err == nil {
		t.Fatal("unknown group")
	}
}

func TestClientErrors(t *testing.T) {
	c := apiServer(t, func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		if strings.HasSuffix(r.URL.Path, "generate-jitconfig") && r.Header.Get("X-Empty") == "" {
			fmt.Fprint(w, `{}`)
			return
		}
		http.Error(w, "nope", 422)
	})
	if _, _, err := c.JITConfig(context.Background(), "o", "n", 1, nil); err == nil {
		t.Fatal("empty config must be an error")
	}
	var ae *APIError
	if err := c.DeleteRunner(context.Background(), "o", 1); !errors.As(err, &ae) || ae.Status != 422 || ae.Error() == "" {
		t.Fatal(err)
	}
	if _, err := c.ListRunners(context.Background(), "o"); err == nil {
		t.Fatal("422")
	}
	if _, err := c.GroupID(context.Background(), "o", "g"); err == nil {
		t.Fatal("422")
	}
	if c.SetApprovalPolicy(context.Background(), "o", "p") == nil {
		t.Fatal("422")
	}
}

func TestEnsureGroupCreateAndUpdate(t *testing.T) {
	exists := false
	var calls []string
	c := apiServer(t, func(w http.ResponseWriter, r *http.Request, b map[string]any) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		switch {
		case strings.HasPrefix(r.URL.Path, "/repos/o/"):
			fmt.Fprint(w, `{"id":100}`)
		case r.Method == "GET":
			if exists {
				fmt.Fprint(w, `{"runner_groups":[{"id":9,"name":"g"}]}`)
			} else {
				fmt.Fprint(w, `{"runner_groups":[]}`)
			}
		case r.Method == "POST":
			if b["restricted_to_workflows"] != true || b["visibility"] != "selected" || b["allows_public_repositories"] != true {
				t.Error(b)
			}
			fmt.Fprint(w, `{"id":9,"name":"g"}`)
		default:
			w.WriteHeader(204)
		}
	})
	spec := GroupSpec{Name: "g", Repos: []string{"a", "b"}, Workflows: []string{"o/t/.github/workflows/w.yml@refs/tags/v1"}}
	if g, err := c.EnsureGroup(context.Background(), "o", spec); err != nil || g.ID != 9 {
		t.Fatal(g, err)
	}
	exists = true
	if _, err := c.EnsureGroup(context.Background(), "o", spec); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(calls, ","); !strings.Contains(got, "PATCH /orgs/o/actions/runner-groups/9") || !strings.Contains(got, "PUT /orgs/o/actions/runner-groups/9/repositories") {
		t.Fatal(got)
	}
	if _, err := c.EnsureGroup(context.Background(), "o", GroupSpec{Name: "g"}); err == nil {
		t.Fatal("a group with no pinned workflow must be refused")
	}
}

func fakeFetch(files map[string][]byte) Fetcher {
	return func(_ context.Context, u string) (io.ReadCloser, error) {
		b, ok := files[u]
		if !ok {
			return nil, errors.New("404 " + u)
		}
		return io.NopCloser(bytes.NewReader(b)), nil
	}
}

func goFiles(archive []byte, sum string) map[string][]byte {
	meta := fmt.Sprintf(`[{"version":"go1.27.3","files":[{"filename":"go1.27.3.darwin-arm64.tar.gz","os":"darwin","arch":"arm64","kind":"archive","sha256":%q}]}]`, sum)
	return map[string][]byte{
		"https://go.dev/dl/?mode=json&include=all":       []byte(meta),
		"https://go.dev/dl/go1.27.3.darwin-arm64.tar.gz": archive,
	}
}

func TestBake(t *testing.T) {
	archive := []byte("tarball")
	h := sha256.Sum256(archive)
	sum := hex.EncodeToString(h[:])
	ft := &fakeTart{}
	r := Recipe{Base: "base", GoVersion: "1.27.3", Out: "ghr-image-new", CacheDir: t.TempDir(), BootWait: time.Second}
	if err := Bake(context.Background(), ft, fakeFetch(goFiles(archive, sum)), r, t.Logf); err != nil {
		t.Fatal(err)
	}
	if !ft.has("rename ghr-image-bake ghr-image-new") || !strings.Contains(ft.execStdin, "tarball") || !strings.Contains(ft.execStdin, "GOTOOLCHAIN=local") {
		t.Fatal(ft.calls, ft.execStdin)
	}
	// second bake reuses the verified cache: no archive download needed
	files := goFiles(archive, sum)
	delete(files, "https://go.dev/dl/go1.27.3.darwin-arm64.tar.gz")
	if err := Bake(context.Background(), &fakeTart{}, fakeFetch(files), r, t.Logf); err != nil {
		t.Fatal("cache reuse:", err)
	}
	// wrong checksum: nothing is installed, no VM cloned
	ft = &fakeTart{}
	if err := Bake(context.Background(), ft, fakeFetch(goFiles(archive, strings.Repeat("0", 64))), Recipe{Base: "b", GoVersion: "1.27.3", Out: "ghr-image-n", CacheDir: t.TempDir()}, t.Logf); err == nil || len(ft.calls) != 0 {
		t.Fatal("checksum mismatch must refuse before any VM work", err, ft.calls)
	}
	// unknown version, bad output name, install failure cleans up
	if err := Bake(context.Background(), &fakeTart{}, fakeFetch(goFiles(archive, sum)), Recipe{GoVersion: "9.9", Out: "ghr-image-n", CacheDir: t.TempDir()}, t.Logf); err == nil {
		t.Fatal("unknown version")
	}
	if err := Bake(context.Background(), &fakeTart{}, nil, Recipe{Out: "tahoe-claude"}, t.Logf); err == nil {
		t.Fatal("output outside the prefix")
	}
	ft = &fakeTart{execErr: map[string]error{"/bin/sh": errors.New("tar failed")}}
	if err := Bake(context.Background(), ft, fakeFetch(goFiles(archive, sum)), r, t.Logf); err == nil || !ft.has("delete ghr-image-bake") {
		t.Fatal(err, ft.calls)
	}
}

func TestDownloadRefusesUnsafeNameAndFetchRefusesHosts(t *testing.T) {
	if _, err := download(context.Background(), nil, "../x", "", t.TempDir()); err == nil {
		t.Fatal("path traversal")
	}
	for _, u := range []string{"http://go.dev/x", "https://evil.example/x", "::"} {
		if _, err := HTTPSFetch(context.Background(), u); err == nil {
			t.Fatal(u)
		}
	}
}

func TestWriteAgent(t *testing.T) {
	h := t.TempDir()
	p, err := WriteAgent(h, "/bin/tartrunner", 501, "o", "g", "ghr-image-x", 2, "/home/tok")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p)
	for _, want := range []string{AgentLabel, "<string>--slots</string>", "<string>2</string>", "/home/tok", "KeepAlive"} {
		if !strings.Contains(string(b), want) {
			t.Fatal("missing", want)
		}
	}
	if _, err := WriteAgent(h, "rel", 1, "o", "g", "i", 1, "/t"); err == nil {
		t.Fatal("relative path")
	}
}

func runCLI(t *testing.T, d deps, args ...string) (string, error) {
	cmd := rootCmd(d)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	cmd.SetContext(context.Background())
	err := cmd.Execute()
	return out.String(), err
}

func TestCLI(t *testing.T) {
	g, ft := &fakeGH{}, &fakeTart{vms: []string{"ghr-job-z", "mine"}}
	var launched []string
	d := deps{
		tart: ft, gh: func(string) (GitHub, error) { return g, nil }, fetch: nil,
		launch: func(a ...string) error { launched = append(launched, a[0]); return nil },
		home:   func() (string, error) { return t.TempDir(), nil },
	}
	out, err := runCLI(t, d, "group", "--repos", "a,b", "--workflow", "o/t/.github/workflows/w.yml@v1")
	if err != nil || g.policy != "all_external_contributors" || len(g.spec.Repos) != 2 || !strings.Contains(out, "group macos-tart") {
		t.Fatal(out, err, g)
	}
	if _, err := runCLI(t, d, "clean"); err != nil || !ft.has("delete ghr-job-z") || ft.has("delete mine") {
		t.Fatal(err, ft.calls)
	}
	if _, err := runCLI(t, d, "install-agent", "--token-file", "/x/tok"); err != nil || len(launched) != 2 {
		t.Fatal(err, launched)
	}
	if _, err := runCLI(t, d, "run", "--slots", "5"); err == nil {
		t.Fatal("5 slots")
	}
	bad := d
	bad.gh = func(string) (GitHub, error) { return nil, errors.New("no token") }
	for _, a := range [][]string{{"run"}, {"clean"}, {"group"}} {
		if _, err := runCLI(t, bad, a...); err == nil {
			t.Fatal(a)
		}
	}
	// run with a cancelled context returns promptly after cleaning
	ctxCmd := rootCmd(d)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ctxCmd.SetContext(ctx)
	ctxCmd.SetArgs([]string{"run", "--image", "ghr-image-x"})
	var sink bytes.Buffer
	ctxCmd.SetErr(&sink)
	if err := ctxCmd.Execute(); err != nil {
		t.Fatal(err)
	}
	bk := d
	bk.fetch = fakeFetch(map[string][]byte{})
	if _, err := runCLI(t, bk, "bake"); err == nil {
		t.Fatal("bake with no network")
	}
}

func TestMainExit(t *testing.T) {
	code := -1
	osExit = func(c int) { code = c }
	defer func() { osExit = os.Exit }()
	os.Args = []string{"tartrunner", "bogus"}
	main()
	if code != 1 {
		t.Fatal(code)
	}
}
