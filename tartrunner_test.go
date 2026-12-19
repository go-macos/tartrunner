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
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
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
	startErr  error
	listErr   error
	onClone   func()
	deleteErr error
	blockJob  bool          // the job exec blocks until its context ends
	runExit   chan struct{} // when set, the tart run process "exits" when closed
}

func (f *fakeTart) rec(s string) { f.mu.Lock(); f.calls = append(f.calls, s); f.mu.Unlock() }

func (f *fakeTart) List(context.Context) ([]string, error) { return f.vms, f.listErr }
func (f *fakeTart) Clone(_ context.Context, src, name string) error {
	f.rec("clone " + src + " " + name)
	if f.onClone != nil {
		f.onClone()
	}
	return f.cloneErr
}

// Start returns a wait that, like `tart run`, ends when the VM context is
// cancelled (or, in a test, when runExit is closed).
func (f *fakeTart) Start(ctx context.Context, name string) (func() error, error) {
	f.rec("start " + name)
	return func() error {
		select {
		case <-ctx.Done():
		case <-f.runExit:
		}
		return nil
	}, f.startErr
}
func (f *fakeTart) Exec(ctx context.Context, name string, in io.Reader, argv ...string) ([]byte, error) {
	f.rec("exec " + name + " " + strings.Join(argv, " "))
	if argv[0] == "/usr/bin/true" && f.readyAt > 0 {
		f.readyAt--
		return nil, errors.New("not ready")
	}
	if argv[0] == "/bin/sh" && f.blockJob {
		<-ctx.Done() // a job that never ends: only the watcher can stop it
		return nil, ctx.Err()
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

// Stop and Delete honour the context, as the real tart does: a cleanup run on
// a cancelled context fails here.
func (f *fakeTart) Stop(ctx context.Context, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.rec("stop " + name)
	return nil
}
func (f *fakeTart) Delete(ctx context.Context, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.rec("delete " + name)
	return f.deleteErr
}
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
	listFn  func() []Runner

	listErr, ensureErr, policyErr, groupErr error
}

func (g *fakeGH) GroupID(context.Context, string, string) (int64, error) { return 7, g.groupErr }
func (g *fakeGH) JITConfig(_ context.Context, _, name string, _ int64, _ []string) (string, int64, error) {
	return "SECRETCFG", 42, g.jitErr
}
func (g *fakeGH) ListRunners(context.Context, string) ([]Runner, error) {
	if g.listFn != nil {
		return g.listFn(), g.listErr
	}
	return g.runners, g.listErr
}
func (g *fakeGH) DeleteRunner(_ context.Context, _ string, id int64) error {
	g.deleted = append(g.deleted, id)
	return nil
}
func (g *fakeGH) EnsureGroup(_ context.Context, _ string, s GroupSpec) (Group, error) {
	g.spec = s
	return Group{ID: 9, Name: s.Name}, g.ensureErr
}
func (g *fakeGH) SetApprovalPolicy(_ context.Context, _, p string) error {
	g.policy = p
	return g.policyErr
}

func testPool(t *fakeTart, g *fakeGH) *Pool {
	return &Pool{
		Cfg: Config{Org: "o", Group: "g", Image: "ghr-image-x", Slots: 1, Labels: DefaultLabels,
			BootWait: time.Second, JobTimeout: time.Minute, IdleMax: time.Hour, Backoff: time.Millisecond, MaxBackoff: 2 * time.Millisecond},
		Tart: t, GH: g, NewID: func() string { return "abc" },
		// Short but real, and ending with the context: an instant Sleep let the
		// watcher reach IdleMax before a failing exec returned (-count=3 flake).
		Sleep: func(ctx context.Context, _ time.Duration) {
			select {
			case <-ctx.Done():
			case <-time.After(2 * time.Millisecond):
			}
		},
		// A watcher that fails to stop reaches IdleMax in a bounded number of
		// readings instead of spinning on the real clock.
		Now: steppedClock(time.Minute),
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
	// The runner is started over `tart exec`, whose PATH has no Go: the workflow
	// steps would fail with "go: command not found" (measured on appbundle#13).
	if !ft.has("exec ghr-job-abc /bin/sh -c export PATH=/usr/local/go/bin:") {
		t.Fatal("the runner must start with Go on PATH:", ft.calls)
	}
	if len(g.deleted) != 1 || g.deleted[0] != 42 {
		t.Fatal(g.deleted)
	}
}

// The gateway is blocked, so the guest needs public DNS before the runner
// registers; a failure must stop the VM before any runner exists.
func TestRunOneSetsGuestDNSBeforeRegistering(t *testing.T) {
	ft, g := &fakeTart{}, &fakeGH{}
	if _, err := testPool(ft, g).RunOne(context.Background()); err != nil {
		t.Fatal(err)
	}
	dns := slices.Index(ft.calls, "exec ghr-job-abc /usr/bin/sudo -n /usr/sbin/networksetup -setdnsservers Ethernet 1.1.1.1 9.9.9.9")
	job := slices.IndexFunc(ft.calls, func(c string) bool { return strings.HasPrefix(c, "exec ghr-job-abc /bin/sh") })
	if dns < 0 || job < 0 || dns > job {
		t.Fatal(dns, job, ft.calls)
	}
	ft, g = &fakeTart{execErr: map[string]error{"/usr/bin/sudo": errors.New("no sudo")}}, &fakeGH{}
	if _, err := testPool(ft, g).RunOne(context.Background()); err == nil || !strings.Contains(err.Error(), "set guest DNS") {
		t.Fatal(err)
	}
	if ft.has("exec ghr-job-abc /bin/sh") || len(g.deleted) != 0 || !ft.has("delete ghr-job-abc") {
		t.Fatal("a VM without public DNS must not run a job", ft.calls, g.deleted)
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
	ft, g = &fakeTart{execErr: map[string]error{"/bin/sh": errors.New("runner died")}}, &fakeGH{}
	if _, err := testPool(ft, g).RunOne(context.Background()); err == nil || len(g.deleted) != 1 {
		t.Fatal(err, g.deleted)
	}
}

func TestCleanOrphansTouchesOnlyJobPrefix(t *testing.T) {
	ft := &fakeTart{vms: []string{"tahoe-claude", "ghr", "ghr-", "ghr-job", "xghr-job-1", "ghr-job-old", "ghr-image-x", "debian"}}
	g := &fakeGH{runners: []Runner{{ID: 1, Name: "ghr-job-old"}, {ID: 2, Name: "someone-else"}, {ID: 3, Name: "ghr-job-busy", Busy: true}}}
	if err := testPool(ft, g).CleanOrphans(context.Background()); err != nil {
		t.Fatal(err)
	}
	if want := []string{"stop ghr-job-old", "delete ghr-job-old"}; !slices.Equal(ft.calls, want) {
		t.Fatalf("calls %q, want exactly %q", ft.calls, want)
	}
	if len(g.deleted) != 1 || g.deleted[0] != 1 {
		t.Fatal(g.deleted)
	}
}

func TestConfigValidateBounds(t *testing.T) {
	ok := testPool(&fakeTart{}, &fakeGH{}).Cfg
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(*Config){
		"backoff":     func(c *Config) { c.Backoff = 0 },
		"job timeout": func(c *Config) { c.JobTimeout = -time.Second },
		"idle max":    func(c *Config) { c.IdleMax = 0 },
		"boot wait":   func(c *Config) { c.BootWait = 0 },
		"max backoff": func(c *Config) { c.MaxBackoff = c.Backoff - 1 },
	} {
		c := ok
		mut(&c)
		if c.Validate() == nil {
			t.Errorf("%s: want a refusal", name)
		}
	}
}

// steppedClock advances by step at every reading.
func steppedClock(step time.Duration) func() time.Time {
	var n atomic.Int64
	base := time.Unix(1_000_000, 0)
	return func() time.Time { return base.Add(time.Duration(n.Add(1)) * step) }
}

func TestRunOneIdleRecycleIsNotAnError(t *testing.T) {
	ft, g := &fakeTart{blockJob: true}, &fakeGH{}
	p := testPool(ft, g)
	p.Now = steppedClock(20 * time.Minute)
	p.Sleep = func(context.Context, time.Duration) { time.Sleep(time.Millisecond) }
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second) // a broken clock fails, not hangs
	defer cancel()
	if _, err := p.RunOne(ctx); err != nil {
		t.Fatal("an idle recycle is not a failure:", err)
	}
	if !ft.has("delete ghr-job-abc") || len(g.deleted) != 1 {
		t.Fatal(ft.calls, g.deleted)
	}
}

// A failed job exec stops the watcher at once: it must not run on and turn
// the failure into an "idle" recycle.
func TestRunOneExecFailureIsNotMistakenForIdle(t *testing.T) {
	ft := &fakeTart{execErr: map[string]error{"/bin/sh": errors.New("exec died")}}
	p := testPool(ft, &fakeGH{})
	p.Now = steppedClock(20 * time.Minute)
	p.Sleep = func(c context.Context, _ time.Duration) { <-c.Done() }
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := p.RunOne(ctx); err == nil || !strings.Contains(err.Error(), "exec died") {
		t.Fatal(err)
	}
}

func TestRunOneBusyJobTimesOutFromItsStart(t *testing.T) {
	ft := &fakeTart{blockJob: true}
	g := &fakeGH{listFn: func() []Runner { return []Runner{{ID: 42, Name: "ghr-job-abc", Busy: true}} }}
	p := testPool(ft, g)
	p.Cfg.IdleMax = 10 * time.Hour // idle time must not count against the job
	p.Now = steppedClock(20 * time.Second)
	p.Sleep = func(context.Context, time.Duration) { time.Sleep(time.Millisecond) }
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := p.RunOne(ctx)
	if err == nil || !strings.Contains(err.Error(), "job exceeded") {
		t.Fatal(err)
	}
	if !ft.has("delete ghr-job-abc") || len(g.deleted) != 1 {
		t.Fatal(ft.calls, g.deleted)
	}
}

func TestRunOneNoticesAnExitedTartRun(t *testing.T) {
	ft := &fakeTart{readyAt: 1 << 30, runExit: make(chan struct{})}
	close(ft.runExit) // tart run died at once
	p := testPool(ft, &fakeGH{})
	p.Cfg.BootWait = time.Hour
	_, err := p.RunOne(context.Background())
	if err == nil || !strings.Contains(err.Error(), "tart run exited") {
		t.Fatal(err)
	}
}

func TestRunOneCleansUpAfterCancel(t *testing.T) {
	ft, g := &fakeTart{blockJob: true}, &fakeGH{}
	ctx, cancel := context.WithCancel(context.Background())
	p := testPool(ft, g)
	p.Now = steppedClock(20 * time.Minute) // a watcher that ignores the stop reads "idle"
	p.Sleep = func(c context.Context, _ time.Duration) {
		cancel() // the pool is stopped while the job runs
		<-c.Done()
	}
	if _, err := p.RunOne(ctx); err == nil {
		t.Fatal("a stopped pool is not an idle recycle")
	}
	if !ft.has("stop ghr-job-abc") || !ft.has("delete ghr-job-abc") || len(g.deleted) != 1 {
		t.Fatal("cleanup must run on a fresh context:", ft.calls, g.deleted)
	}
}

func TestAcquireLockIsExclusive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "host.lock")
	rel, err := AcquireLock(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := AcquireLock(path); err == nil || !strings.Contains(err.Error(), "another tartrunner") {
		t.Fatal("a second holder must be refused:", err)
	}
	rel()
	rel2, err := AcquireLock(path)
	if err != nil {
		t.Fatal("released lock must be free:", err)
	}
	rel2()
	var pe *fs.PathError
	if _, err := AcquireLock(filepath.Join(path, "x", "y")); !errors.As(err, &pe) || pe.Op != "mkdir" {
		t.Fatal("an unusable directory must fail at mkdir:", err)
	}
	if _, err := AcquireLock(filepath.Dir(path)); !errors.As(err, &pe) || pe.Op != "open" {
		t.Fatal("a directory cannot be a lock file:", err)
	}
}

func TestDefaultLockNeedsACacheDir(t *testing.T) {
	t.Setenv("HOME", "")
	t.Setenv("XDG_CACHE_HOME", "")
	if rel, err := defaultDeps().lock(); err == nil {
		rel()
		t.Fatal("no cache directory must be an error")
	}
}

func TestBakeStaleDeleteFailureStops(t *testing.T) {
	archive := []byte("tarball")
	h := sha256.Sum256(archive)
	ft := &fakeTart{vms: []string{"ghr-image-bake"}, deleteErr: errors.New("busy")}
	r := Recipe{Base: "base", GoVersion: "1.27.3", Out: "ghr-image-new", CacheDir: t.TempDir(), BootWait: time.Second}
	err := Bake(context.Background(), ft, fakeFetch(goFiles(archive, hex.EncodeToString(h[:]))), r, t.Logf)
	if err == nil || ft.has("clone") {
		t.Fatal("a stale VM that cannot be deleted must stop the bake:", err, ft.calls)
	}
}

func TestConfigRefusesForeignImage(t *testing.T) {
	p := testPool(&fakeTart{}, &fakeGH{})
	p.Cfg.Image = "tahoe-claude"
	if p.Cfg.Validate() == nil {
		t.Fatal("an image outside ghr-image- must be refused")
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
	for _, out := range []string{"tahoe-claude", bakeVM} {
		ft := &fakeTart{}
		err := Bake(context.Background(), ft, fakeFetch(goFiles(archive, sum)), Recipe{GoVersion: "1.27.3", Out: out, CacheDir: t.TempDir()}, t.Logf)
		if err == nil || !strings.Contains(err.Error(), "must be named") || len(ft.calls) != 0 {
			t.Fatal("output outside the prefix:", out, err, ft.calls)
		}
	}
	// a stale scratch VM from a crashed bake is removed before the clone
	ft = &fakeTart{vms: []string{"ghr-image-bake", "mine"}}
	if err := Bake(context.Background(), ft, fakeFetch(goFiles(archive, sum)), r, t.Logf); err != nil {
		t.Fatal(err)
	}
	if len(ft.calls) < 3 || ft.calls[0] != "stop ghr-image-bake" || ft.calls[1] != "delete ghr-image-bake" || !strings.HasPrefix(ft.calls[2], "clone base ghr-image-bake") || ft.has("delete mine") {
		t.Fatal(ft.calls)
	}
	if !strings.Contains(ft.execStdin, "PasswordAuthentication no") {
		t.Fatal("password SSH must be disabled in the image")
	}
	ft = &fakeTart{listErr: errors.New("list failed")}
	if err := Bake(context.Background(), ft, fakeFetch(goFiles(archive, sum)), r, t.Logf); err == nil || ft.has("clone") {
		t.Fatal(err, ft.calls)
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

// tmpHome is a home of the test's own, also exported as $HOME because
// go-macos/launchagent finds the user's agent directory there: a test that
// forgot it would write into the real ~/Library/LaunchAgents.
func tmpHome(t *testing.T) func() (string, error) {
	h := t.TempDir()
	t.Setenv("HOME", h)
	return func() (string, error) { return h, nil }
}

func TestWriteAgent(t *testing.T) {
	h := t.TempDir()
	t.Setenv("HOME", h) // go-macos/launchagent keeps agents under the user's home
	p, err := WriteAgent(h, "/bin/tartrunner", 501, "o", "g", "ghr-image-x", 2, "/home/tok")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(h, "Library", "LaunchAgents", AgentLabel+".plist"); p != want {
		t.Fatal(p, want)
	}
	if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != 0o644 {
		t.Fatal(fi, err)
	}
	b, _ := os.ReadFile(p)
	// what an installed runner depends on: every key the earlier writer set
	for _, want := range []string{AgentLabel, "<string>--slots</string>", "<string>2</string>", "/home/tok",
		"<key>RunAtLoad</key>", "<key>KeepAlive</key>", "<integer>30</integer>",
		"<key>PATH</key>", "<string>/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin</string>",
		"<key>StandardOutPath</key>", "<key>StandardErrorPath</key>",
		filepath.Join(h, "Library", "Logs", "tartrunner.log")} {
		if !strings.Contains(string(b), want) {
			t.Fatal("missing", want)
		}
	}
	// no $HOME: launchagent cannot say where agents live, and nothing is written
	t.Setenv("HOME", "")
	// and the error says so, rather than reporting a mismatch against ""
	if p, err := WriteAgent(h, "/bin/tartrunner", 501, "o", "g", "i", 1, "/t"); err == nil || p != "" ||
		!strings.Contains(err.Error(), "$HOME") || strings.Contains(err.Error(), "keeps agents at") {
		t.Fatal("no home", p, err)
	}
	t.Setenv("HOME", h)
	// an agent written under another home would never be found by launchd
	if _, err := WriteAgent(t.TempDir(), "/bin/tartrunner", 501, "o", "g", "i", 1, "/t"); err == nil {
		t.Fatal("home that is not the user's")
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
		home:   tmpHome(t),
		exe:    func() (string, error) { return "/bin/tartrunner", nil },
		cache:  func() (string, error) { return t.TempDir(), nil },
		lock:   func() (func(), error) { return func() {}, nil },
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
	held := d
	// a non-nil release func: a dropped error check then fails the assertions
	// below instead of panicking on a nil call
	held.lock = func() (func(), error) { return func() {}, errors.New("another tartrunner holds it") }
	before := len(ft.calls)
	for _, a := range [][]string{{"run", "--image", "ghr-image-x"}, {"clean"}} {
		// the deadline turns a lock that was ignored into a failure, not a hang
		hctx, hcancel := context.WithTimeout(context.Background(), 3*time.Second)
		hc := rootCmd(held)
		hc.SetArgs(a)
		hc.SetContext(hctx)
		hc.SetOut(io.Discard)
		hc.SetErr(io.Discard)
		err := hc.Execute()
		hcancel()
		if err == nil || !strings.Contains(err.Error(), "another tartrunner") {
			t.Fatal("a held host lock must refuse", a, err)
		}
	}
	if len(ft.calls) != before {
		t.Fatal("a refused command must not touch any VM", ft.calls[before:])
	}
	bad := d
	bad.gh = func(string) (GitHub, error) { return nil, errors.New("no token") }
	for _, a := range [][]string{{"run"}, {"clean"}, {"group"}} {
		if _, err := runCLI(t, bad, a...); err == nil {
			t.Fatal(a)
		}
	}
	// run with a cancelled context returns promptly after cleaning
	ft.vms = nil // nothing left to clean: a cancelled context would fail the delete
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
	saved := os.Args // restored: TestTartCLIArguments re-executes os.Args[0]
	defer func() { os.Args = saved }()
	os.Args = []string{"tartrunner", "bogus"}
	main()
	if code != 1 {
		t.Fatal(code)
	}
}
