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
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

// Fault-injection tests: every error path must change the outcome, not only
// the happy path.

var errBoom = errors.New("boom")

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func reply(code int, body string, hdr ...string) *http.Response {
	h := http.Header{}
	for i := 0; i+1 < len(hdr); i += 2 {
		h.Set(hdr[i], hdr[i+1])
	}
	return &http.Response{StatusCode: code, Header: h, Body: io.NopCloser(strings.NewReader(body))}
}

func skipIfRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("file permissions do not bind root")
	}
}

func TestHTTPSFetchOverTransport(t *testing.T) {
	defer func() { fetchTransport = nil }()
	var seen []string
	fetchTransport = rtFunc(func(r *http.Request) (*http.Response, error) {
		seen = append(seen, r.URL.String())
		switch r.URL.Path {
		case "/ok":
			return reply(200, "body"), nil
		case "/missing":
			return reply(404, "no"), nil
		case "/down":
			return nil, errBoom
		case "/evil":
			return reply(302, "", "Location", "https://evil.example/x"), nil
		case "/plain":
			return reply(302, "", "Location", "http://go.dev/x"), nil
		case "/mirror":
			return reply(302, "", "Location", "https://dl.google.com/ok"), nil
		case "/self":
			return reply(302, "", "Location", "https://go.dev/ok"), nil
		}
		if r.URL.Host == "dl.google.com" {
			return reply(200, "mirrored"), nil
		}
		return reply(500, "?"), nil
	})
	ctx := context.Background()
	read := func(path string) (string, error) {
		rc, err := HTTPSFetch(ctx, "https://go.dev"+path)
		if err != nil {
			return "", err
		}
		defer rc.Close()
		b, err := io.ReadAll(rc)
		return string(b), err
	}
	if got, err := read("/ok"); err != nil || got != "body" {
		t.Fatal(got, err)
	}
	if _, err := read("/missing"); err == nil || !strings.Contains(err.Error(), "HTTP 404") {
		t.Fatal(err)
	}
	if _, err := read("/down"); !errors.Is(err, errBoom) {
		t.Fatal(err)
	}
	for _, p := range []string{"/evil", "/plain"} {
		if _, err := read(p); err == nil || !strings.Contains(err.Error(), "refused") {
			t.Fatal(p, err)
		}
	}
	for _, p := range []string{"/mirror", "/self"} {
		if _, err := read(p); err != nil {
			t.Fatal(p, err)
		}
	}
	var noCtx context.Context
	if _, err := HTTPSFetch(noCtx, "https://go.dev/ok"); err == nil {
		t.Fatal("a nil context cannot build a request")
	}
	for _, u := range []string{"http://go.dev/x", "https://evil.example/x", "::"} {
		before := len(seen)
		if _, err := HTTPSFetch(ctx, u); err == nil || !strings.Contains(err.Error(), "refusing") || len(seen) != before {
			t.Fatal(u, err)
		}
	}
}

func TestFileSumErrors(t *testing.T) {
	if _, err := fileSum(filepath.Join(t.TempDir(), "absent")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	if _, err := fileSum(t.TempDir()); err == nil {
		t.Fatal("a directory has no content to hash")
	}
}

func sumHex(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

func TestDownloadFaults(t *testing.T) {
	ctx := context.Background()
	body := []byte("archive")
	want := sumHex(body)
	good := func(context.Context, string) (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }

	// the cache directory cannot be created: no download is attempted
	file := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	fetched := 0
	count := func(c context.Context, u string) (io.ReadCloser, error) { fetched++; return good(c, u) }
	if _, err := download(ctx, count, "a.tgz", want, filepath.Join(file, "sub")); err == nil || fetched != 0 {
		t.Fatal(err, fetched)
	}
	// the fetch error comes back as it is
	failing := func(context.Context, string) (io.ReadCloser, error) { return nil, errBoom }
	if _, err := download(ctx, failing, "a.tgz", want, t.TempDir()); !errors.Is(err, errBoom) {
		t.Fatal(err)
	}
	// a read error mid-body is reported, not mistaken for a checksum mismatch
	broken := func(context.Context, string) (io.ReadCloser, error) {
		return io.NopCloser(iotest.ErrReader(errBoom)), nil
	}
	if _, err := download(ctx, broken, "a.tgz", want, t.TempDir()); !errors.Is(err, errBoom) {
		t.Fatal(err)
	}
	// a close error on the temporary file is reported, not renamed into place
	createTemp = func(dir, pat string) (*os.File, error) {
		f, err := os.CreateTemp(dir, pat)
		if err == nil {
			f.Close()
		}
		return f, err
	}
	empty := func(context.Context, string) (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(nil)), nil }
	dir := t.TempDir()
	_, err := download(ctx, empty, "a.tgz", sumHex(nil), dir)
	createTemp = os.CreateTemp
	if err == nil || !errors.Is(err, os.ErrClosed) {
		t.Fatal(err)
	}
	if _, serr := os.Stat(filepath.Join(dir, "a.tgz")); serr == nil {
		t.Fatal("a file whose close failed was renamed into the cache")
	}
	// the cache directory refuses a temporary file
	skipIfRoot(t)
	ro := t.TempDir()
	if err := os.Chmod(ro, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(ro, 0o700)
	if _, err := download(ctx, good, "a.tgz", want, ro); !errors.Is(err, fs.ErrPermission) {
		t.Fatal(err)
	}
}

func bakeRecipe(t *testing.T) Recipe {
	return Recipe{Base: "base", GoVersion: "1.27.3", Out: "ghr-image-new", CacheDir: t.TempDir(), BootWait: time.Millisecond}
}

func TestBakeFaults(t *testing.T) {
	ctx := context.Background()
	archive := []byte("tarball")
	files := goFiles(archive, sumHex(archive))

	run := func(ft *fakeTart, r Recipe, fetch Fetcher) error {
		return Bake(ctx, ft, fetch, r, t.Logf)
	}
	deleted := func(ft *fakeTart) bool { return ft.has("delete ghr-image-bake") }

	ft := &fakeTart{cloneErr: errBoom}
	if err := run(ft, bakeRecipe(t), fakeFetch(files)); !errors.Is(err, errBoom) || ft.has("start ") {
		t.Fatal(err, ft.calls)
	}
	ft = &fakeTart{startErr: errBoom}
	if err := run(ft, bakeRecipe(t), fakeFetch(files)); !errors.Is(err, errBoom) || !deleted(ft) {
		t.Fatal(err, ft.calls)
	}
	ft = &fakeTart{readyAt: 1000}
	// The guest wait sleeps 3 s between probes: the context must outlive one
	// sleep on a slow runner, or the error is the deadline, not "not reachable".
	tctx, tcancel := context.WithTimeout(ctx, 60*time.Second)
	defer tcancel()
	if err := Bake(tctx, ft, fakeFetch(files), bakeRecipe(t), t.Logf); err == nil || !strings.Contains(err.Error(), "not reachable") || !deleted(ft) || ft.has("rename") {
		t.Fatal(err, ft.calls)
	}
	// the archive cannot be opened (made unreadable once the VM is cloned)
	if os.Geteuid() != 0 {
		r := bakeRecipe(t)
		ft = &fakeTart{}
		ft.onClone = func() { _ = os.Chmod(filepath.Join(r.CacheDir, "go1.27.3.darwin-arm64.tar.gz"), 0) }
		if err := run(ft, r, fakeFetch(files)); !errors.Is(err, fs.ErrPermission) || !deleted(ft) || ft.has("rename") {
			t.Fatal(err, ft.calls)
		}
	}
	// go.dev answers with something that is not the release list
	bad := map[string][]byte{"https://go.dev/dl/?mode=json&include=all": []byte("<html>")}
	ft = &fakeTart{}
	if err := run(ft, bakeRecipe(t), fakeFetch(bad)); err == nil || len(ft.calls) != 0 {
		t.Fatal(err, ft.calls)
	}
	// no such version: refused with its reason before any VM work
	r := bakeRecipe(t)
	r.GoVersion = "9.9"
	ft = &fakeTart{}
	if err := run(ft, r, fakeFetch(files)); err == nil || !strings.Contains(err.Error(), "no darwin/arm64 archive") || len(ft.calls) != 0 {
		t.Fatal(err, ft.calls)
	}
	// the release list cannot be fetched
	ft = &fakeTart{}
	if err := run(ft, bakeRecipe(t), fakeFetch(nil)); err == nil || len(ft.calls) != 0 {
		t.Fatal(err, ft.calls)
	}
	// the archive cannot be fetched, a corrupt one is refused
	noArchive := goFiles(archive, sumHex(archive))
	delete(noArchive, "https://go.dev/dl/go1.27.3.darwin-arm64.tar.gz")
	ft = &fakeTart{}
	if err := run(ft, bakeRecipe(t), fakeFetch(noArchive)); err == nil || len(ft.calls) != 0 {
		t.Fatal(err, ft.calls)
	}
}

func TestClientTransportFaults(t *testing.T) {
	ctx := context.Background()
	if err := (&Client{Base: "http://x", HTTP: http.DefaultClient}).do(ctx, "POST", "/x", make(chan int), nil); err == nil {
		t.Fatal("an unmarshalable body")
	}
	if err := (&Client{Base: "\x7f", HTTP: http.DefaultClient}).do(ctx, "GET", "/x", nil, nil); err == nil || !strings.Contains(err.Error(), "invalid") {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.NotFoundHandler())
	dead := &Client{Base: srv.URL, HTTP: srv.Client()}
	srv.Close()
	if err := dead.do(ctx, "GET", "/x", nil, nil); err == nil || strings.Contains(err.Error(), "HTTP ") {
		t.Fatal("a refused connection is not an HTTP answer:", err)
	}
	cut := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = w.Write([]byte("abc"))
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}))
	defer cut.Close()
	if err := (&Client{Base: cut.URL, HTTP: cut.Client()}).do(ctx, "GET", "/x", nil, nil); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal(err)
	}
}

func TestClientAnswersFailAsAPIErrors(t *testing.T) {
	c := apiServer(t, func(w http.ResponseWriter, _ *http.Request, _ map[string]any) { http.Error(w, "down", 500) })
	ctx := context.Background()
	isAPI := func(name string, err error) {
		t.Helper()
		var ae *APIError
		if !errors.As(err, &ae) || ae.Status != 500 {
			t.Fatal(name, err)
		}
	}
	_, _, err := c.JITConfig(ctx, "o", "n", 1, nil)
	isAPI("JITConfig", err)
	_, err = c.GroupID(ctx, "o", "g")
	isAPI("GroupID", err)
	_, err = c.ListRunners(ctx, "o")
	isAPI("ListRunners", err)
	isAPI("DeleteRunner", c.DeleteRunner(ctx, "o", 1))
	isAPI("SetApprovalPolicy", c.SetApprovalPolicy(ctx, "o", "p"))
}

func TestPinnedRef(t *testing.T) {
	sha := strings.Repeat("a1", 20)
	for w, want := range map[string]bool{
		"o/r/w.yml@refs/tags/v1":                             true,
		"o/r/w.yml@" + sha:                                   true,
		"o/r/w.yml@refs/tags/":                               false,
		"o/r/w.yml@main":                                     false,
		"o/r/w.yml@v1":                                       false,
		"refs/tags/v1":                                       false,
		"o/r/w.yml":                                          false,
		"o/r/w.yml@" + sha[:39]:                              false,
		"o/r/w.yml@" + sha[:39] + "G":                        false,
		"o/r/w.yml@" + strings.ToUpper(sha):                  false,
		"o/r/w.yml@refs/heads/main":                          false,
		"o/r/w.yml@" + sha + "a":                             false,
		"o/r/w.yml@" + sha[:39] + "/":                        false,
		"o/r/w.yml@" + sha[:39] + ":":                        false,
		"o/r/w.yml@" + sha[:39] + "`":                        false,
		"o/r/w.yml@0000000000000000000000000000000000000000": true,
		"o/r/w.yml@9999999999999999999999999999999999999999": true,
	} {
		if pinnedRef(w) != want {
			t.Errorf("pinnedRef(%q) = %v", w, !want)
		}
	}
	if _, err := (&Client{}).EnsureGroup(context.Background(), "o", GroupSpec{Name: "g", Repos: []string{"a"}, Workflows: []string{"o/r/w.yml@main"}}); err == nil || !strings.Contains(err.Error(), "not pinned") {
		t.Fatal(err)
	}
}

func TestEnsureGroupStopsAtTheFirstFailure(t *testing.T) {
	spec := GroupSpec{Name: "g", Repos: []string{"a", "b"}, Workflows: []string{"o/t/.github/workflows/w.yml@refs/tags/v1"}}
	cases := []struct {
		fail   string
		exists bool
		never  string // a request that must not follow the failure
	}{
		{"GET /repos/o/a", false, "/runner-groups"},
		{"GET /repos/o/b", false, "/runner-groups"},
		{"GET /orgs/o/actions/runner-groups", false, "POST"},
		{"GET /orgs/o/actions/runner-groups", true, "PATCH"},
		{"PATCH ", true, "PUT"},
		{"PUT ", true, ""},
		{"POST ", false, ""},
	}
	for _, tc := range cases {
		var calls []string
		c := apiServer(t, func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
			call := r.Method + " " + r.URL.Path
			calls = append(calls, call)
			if strings.HasPrefix(call, tc.fail) {
				http.Error(w, "down", 500)
				return
			}
			switch {
			case strings.HasPrefix(r.URL.Path, "/repos/o/"):
				fmt.Fprint(w, `{"id":100}`)
			case r.Method == "GET" && tc.exists:
				fmt.Fprint(w, `{"runner_groups":[{"id":9,"name":"g"}]}`)
			case r.Method == "GET":
				fmt.Fprint(w, `{"runner_groups":[]}`)
			case r.Method == "POST":
				fmt.Fprint(w, `{"id":9,"name":"g"}`)
			default:
				w.WriteHeader(204)
			}
		})
		_, err := c.EnsureGroup(context.Background(), "o", spec)
		var ae *APIError
		if !errors.As(err, &ae) || ae.Status != 500 {
			t.Fatal(tc, err)
		}
		last := calls[len(calls)-1]
		if !strings.HasPrefix(last, tc.fail) {
			t.Fatal(tc, "went on after the failure:", calls)
		}
		for _, c := range calls {
			if tc.never != "" && strings.Contains(c, tc.never) {
				t.Fatal(tc, "issued", c, "after failing")
			}
		}
	}
}

func TestReadTokenUnreadable(t *testing.T) {
	skipIfRoot(t)
	p := filepath.Join(t.TempDir(), "tok")
	if err := os.WriteFile(p, []byte("t"), 0o200); err != nil {
		t.Fatal(err)
	}
	if tok, err := ReadToken(p); err == nil || !errors.Is(err, fs.ErrPermission) {
		t.Fatal(tok, err)
	}
}

func TestWriteAgentDirectoryFaults(t *testing.T) {
	// a file stands where a directory must be created
	for _, blocker := range []string{"Library", filepath.Join("Library", "Logs"), filepath.Join("Library", "LaunchAgents")} {
		h := t.TempDir()
		t.Setenv("HOME", h)
		path := filepath.Join(h, blocker)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		p, err := WriteAgent(h, "/bin/tartrunner", 501, "o", "g", "ghr-image-x", 1, "/t")
		if err == nil || p != "" {
			t.Fatal(blocker, p, err)
		}
		if _, serr := os.Stat(filepath.Join(h, "Library", "LaunchAgents", AgentLabel+".plist")); serr == nil {
			t.Fatal(blocker, "plist written although a directory could not be created")
		}
	}
}

func TestCleanOrphansReportsListFailures(t *testing.T) {
	ctx := context.Background()
	ft, g := &fakeTart{listErr: errBoom, vms: []string{"ghr-job-1"}}, &fakeGH{runners: []Runner{{ID: 3, Name: "ghr-job-3"}}}
	if err := testPool(ft, g).CleanOrphans(ctx); !errors.Is(err, errBoom) || len(g.deleted) != 0 {
		t.Fatal(err, g.deleted)
	}
	ft, g = &fakeTart{}, &fakeGH{listErr: errBoom}
	if err := testPool(ft, g).CleanOrphans(ctx); !errors.Is(err, errBoom) {
		t.Fatal(err)
	}
}

func TestCLIFaults(t *testing.T) {
	mk := func() (deps, *fakeGH, *int) {
		g, n := &fakeGH{}, new(int)
		return deps{
			tart: &fakeTart{}, gh: func(string) (GitHub, error) { *n++; return g, nil },
			fetch:  func(context.Context, string) (io.ReadCloser, error) { *n++; return nil, errBoom },
			launch: func(...string) error { return nil },
			home:   tmpHome(t),
			exe:    func() (string, error) { return "/bin/tartrunner", nil },
			cache:  func() (string, error) { return t.TempDir(), nil },
		}, g, n
	}
	// run: an invalid configuration is refused before the token is read
	d, _, n := mk()
	if _, err := runCLI(t, d, "run", "--slots", "5"); err == nil || *n != 0 {
		t.Fatal(err, *n)
	}
	// group: failures are returned and the success line is not printed
	d, g, _ := mk()
	g.ensureErr = errBoom
	if out, err := runCLI(t, d, "group", "--repos", "a", "--workflow", "w"); !errors.Is(err, errBoom) || strings.Contains(out, "group macos-tart") {
		t.Fatal(out, err)
	}
	d, g, _ = mk()
	g.policyErr = errBoom
	if out, err := runCLI(t, d, "group", "--repos", "a", "--workflow", "w"); !errors.Is(err, errBoom) || strings.Contains(out, "approval: all_external") {
		t.Fatal(out, err)
	}
	// install-agent: each step's failure stops it
	d, _, _ = mk()
	d.exe = func() (string, error) { return "", errBoom }
	if out, err := runCLI(t, d, "install-agent", "--token-file", "/t"); !errors.Is(err, errBoom) || strings.Contains(out, "installed") {
		t.Fatal(out, err)
	}
	d, _, _ = mk()
	calls := 0
	d.launch = func(...string) error { calls++; return nil }
	d.home = func() (string, error) { return "", errBoom }
	if out, err := runCLI(t, d, "install-agent", "--token-file", "/t"); !errors.Is(err, errBoom) || calls != 0 || strings.Contains(out, "installed") {
		t.Fatal(out, err, calls)
	}
	d, _, _ = mk()
	calls = 0
	d.launch = func(...string) error { calls++; return nil }
	if out, err := runCLI(t, d, "install-agent", "--token-file", "relative"); err == nil || calls != 0 || strings.Contains(out, "installed") {
		t.Fatal(out, err, calls)
	}
	d, _, _ = mk()
	d.launch = func(a ...string) error {
		if a[0] == "bootstrap" {
			return errBoom
		}
		return nil
	}
	if out, err := runCLI(t, d, "install-agent", "--token-file", "/t"); !errors.Is(err, errBoom) || !strings.Contains(err.Error(), "bootstrap") || strings.Contains(out, "installed") {
		t.Fatal(out, err)
	}
	// bake: no cache directory, no download
	d, _, n = mk()
	d.cache = func() (string, error) { return "", errBoom }
	if _, err := runCLI(t, d, "bake"); !errors.Is(err, errBoom) || *n != 0 {
		t.Fatal(err, *n)
	}
}

func TestTartCLIFailsWithoutTheBinary(t *testing.T) {
	c := CLI{Bin: filepath.Join(t.TempDir(), "no-such-tart")}
	ctx := context.Background()
	if vms, err := c.List(ctx); err == nil || vms != nil || !strings.HasPrefix(err.Error(), "tart list:") {
		t.Fatal(vms, err)
	}
	if wait, err := c.Start(ctx, "ghr-job-x"); err == nil || wait != nil {
		t.Fatal("starting a missing binary")
	}
	if c.Clone(ctx, "a", "b") == nil || c.Stop(ctx, "a") == nil || c.Delete(ctx, "a") == nil || c.Rename(ctx, "a", "b") == nil {
		t.Fatal("a missing binary must fail every verb")
	}
	if _, err := c.Exec(ctx, "a", nil, "true"); err == nil {
		t.Fatal("exec")
	}
}

func TestGoReleaseRejectsMalformedJSON(t *testing.T) {
	fetch := func(context.Context, string) (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader("not json")), nil
	}
	_, _, err := goRelease(context.Background(), fetch, "1.27.3")
	if err == nil || strings.Contains(err.Error(), "no darwin") || strings.Contains(err.Error(), "not found") {
		t.Fatalf("want the decode error, got %v", err)
	}
	var se *json.SyntaxError
	if !errors.As(err, &se) {
		t.Fatalf("want a json syntax error, got %T %v", err, err)
	}
}

func TestDoRefusesUnmarshalableBody(t *testing.T) {
	c := &Client{Base: "http://127.0.0.1:1", Token: "t", HTTP: http.DefaultClient}
	err := c.do(context.Background(), "POST", "/x", make(chan int), nil)
	var ue *json.UnsupportedTypeError
	if !errors.As(err, &ue) {
		t.Fatalf("want a marshal error, got %T %v", err, err)
	}
}

func TestRunOneFaultsAreReported(t *testing.T) {
	ctx := context.Background()
	t.Run("start", func(t *testing.T) {
		ft := &fakeTart{startErr: errBoom}
		_, err := testPool(ft, &fakeGH{}).RunOne(ctx)
		if !errors.Is(err, errBoom) || ft.has("exec ") {
			t.Fatal(err, ft.calls)
		}
	})
	t.Run("group", func(t *testing.T) {
		ft, g := &fakeTart{}, &fakeGH{groupErr: errBoom}
		_, err := testPool(ft, g).RunOne(ctx)
		if !errors.Is(err, errBoom) || len(g.deleted) != 0 {
			t.Fatal(err, g.deleted)
		}
	})
	t.Run("cancelled while waiting for the guest", func(t *testing.T) {
		ft := &fakeTart{readyAt: 1 << 30}
		p := testPool(ft, &fakeGH{})
		p.Cfg.BootWait = time.Hour
		cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		n := 0
		p.Sleep = func(context.Context, time.Duration) {
			if n++; n == 3 {
				cancel()
			}
		}
		_, err := p.RunOne(cctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("want context.Canceled, got %v", err)
		}
	})
	t.Run("guest never answers", func(t *testing.T) {
		ft := &fakeTart{readyAt: 1 << 30}
		p := testPool(ft, &fakeGH{})
		p.Cfg.BootWait = 0
		p.Sleep = func(context.Context, time.Duration) { time.Sleep(time.Millisecond) }
		cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		_, err := p.RunOne(cctx)
		if err == nil || !strings.Contains(err.Error(), "not reachable") {
			t.Fatal(err)
		}
	})
}

func TestRunFaults(t *testing.T) {
	t.Run("invalid config", func(t *testing.T) {
		p := testPool(&fakeTart{}, &fakeGH{})
		p.Cfg.Slots = 3
		cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := p.Run(cctx); err == nil {
			t.Fatal("3 slots must be refused")
		}
	})
	t.Run("orphan cleanup fails", func(t *testing.T) {
		p := testPool(&fakeTart{listErr: errBoom}, &fakeGH{})
		cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		err := p.Run(cctx)
		if !errors.Is(err, errBoom) || !strings.Contains(err.Error(), "cleaning orphans") {
			t.Fatal(err)
		}
	})
	t.Run("a failing slot backs off", func(t *testing.T) {
		p := testPool(&fakeTart{cloneErr: errBoom}, &fakeGH{})
		cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		n := 0
		p.Sleep = func(context.Context, time.Duration) {
			if n++; n == 3 {
				cancel()
			}
		}
		if err := p.Run(cctx); err != nil || n < 3 {
			t.Fatal(err, n)
		}
	})
}
