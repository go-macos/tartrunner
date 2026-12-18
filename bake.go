package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Recipe is the committed, reproducible description of the runner image: the
// cirruslabs base image (which ships the actions/runner and the Tart guest
// agent) plus a pinned Go toolchain whose SHA-256 is read from go.dev and
// checked before anything is installed.
type Recipe struct {
	Base      string // OCI image or local VM
	GoVersion string // e.g. 1.27.3, the version the CI of go-macos pins
	Out       string // ghr-image-*
	CacheDir  string
	BootWait  time.Duration
}

// runnerPath is the PATH the runner hands to every job (the runner reads
// .path in its root); GOTOOLCHAIN=local forbids a silent toolchain download.
const runnerPath = "/usr/local/go/bin:/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
const runnerEnv = "GOTOOLCHAIN=local\nGOFLAGS=-buildvcs=false\n"

// sshdHardening refuses password logins over the network (the base image
// ships admin/admin).
const sshdHardening = "PasswordAuthentication no\nKbdInteractiveAuthentication no\n"

// Fetcher downloads over https.
type Fetcher func(ctx context.Context, rawurl string) (io.ReadCloser, error)

// createTemp is os.CreateTemp; tests replace it to fail a close.
var createTemp = os.CreateTemp

// fetchTransport stands in for the network in tests; nil means the default.
var fetchTransport http.RoundTripper

// HTTPSFetch is the production Fetcher: https only, host go.dev, no redirects.
func HTTPSFetch(ctx context.Context, rawurl string) (io.ReadCloser, error) {
	u, err := url.Parse(rawurl)
	if err != nil || u.Scheme != "https" || u.Host != "go.dev" {
		return nil, fmt.Errorf("refusing %q: only https://go.dev is fetched", rawurl)
	}
	req, err := http.NewRequestWithContext(ctx, "GET", rawurl, nil)
	if err != nil {
		return nil, err
	}
	cl := &http.Client{Transport: fetchTransport, CheckRedirect: func(r *http.Request, via []*http.Request) error {
		if r.URL.Scheme != "https" || (r.URL.Host != "go.dev" && r.URL.Host != "dl.google.com") {
			return fmt.Errorf("redirect to %s refused", r.URL.Host)
		}
		return nil
	}}
	resp, err := cl.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != 200 {
		resp.Body.Close()
		return nil, fmt.Errorf("GET %s: HTTP %d", rawurl, resp.StatusCode)
	}
	return resp.Body, nil
}

// goRelease finds the darwin/arm64 archive of a version and its SHA-256.
func goRelease(ctx context.Context, fetch Fetcher, version string) (file, sum string, err error) {
	rc, err := fetch(ctx, "https://go.dev/dl/?mode=json&include=all")
	if err != nil {
		return "", "", err
	}
	defer rc.Close()
	var rels []struct {
		Version string `json:"version"`
		Files   []struct {
			Filename string `json:"filename"`
			OS       string `json:"os"`
			Arch     string `json:"arch"`
			Kind     string `json:"kind"`
			SHA256   string `json:"sha256"`
		} `json:"files"`
	}
	if err := json.NewDecoder(io.LimitReader(rc, 64<<20)).Decode(&rels); err != nil {
		return "", "", err
	}
	for _, r := range rels {
		if r.Version != "go"+version {
			continue
		}
		for _, f := range r.Files {
			if f.OS == "darwin" && f.Arch == "arm64" && f.Kind == "archive" {
				return f.Filename, f.SHA256, nil
			}
		}
	}
	return "", "", fmt.Errorf("go%s has no darwin/arm64 archive on go.dev", version)
}

// download fetches name into dir and verifies its SHA-256; a cached file that
// verifies is reused.
func download(ctx context.Context, fetch Fetcher, name, want, dir string) (string, error) {
	if filepath.Base(name) != name || strings.HasPrefix(name, ".") {
		return "", fmt.Errorf("unsafe archive name %q", name)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	dst := filepath.Join(dir, name)
	if got, err := fileSum(dst); err == nil && got == want {
		return dst, nil
	}
	rc, err := fetch(ctx, "https://go.dev/dl/"+name)
	if err != nil {
		return "", err
	}
	defer rc.Close()
	tmp, err := createTemp(dir, ".dl-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(rc, 1<<30)); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return "", fmt.Errorf("%s: sha256 %s, go.dev says %s", name, got, want)
	}
	return dst, os.Rename(tmp.Name(), dst)
}

func fileSum(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

const bakeVM = ImagePrefix + "bake"

// Bake builds the image described by the recipe.
func Bake(ctx context.Context, t Tart, fetch Fetcher, r Recipe, logf func(string, ...any)) (err error) {
	if !strings.HasPrefix(r.Out, ImagePrefix) || r.Out == bakeVM {
		return fmt.Errorf("output %q must be named %s<something>", r.Out, ImagePrefix)
	}
	file, sum, err := goRelease(ctx, fetch, r.GoVersion)
	if err != nil {
		return err
	}
	archive, err := download(ctx, fetch, file, sum, r.CacheDir)
	if err != nil {
		return err
	}
	logf("go%s: %s verified (sha256 %s)", r.GoVersion, file, sum)
	// A crashed earlier bake leaves its scratch VM behind: remove it.
	if vms, lerr := t.List(ctx); lerr != nil {
		return lerr
	} else if slices.Contains(vms, bakeVM) {
		logf("removing stale %s", bakeVM)
		_ = t.Stop(ctx, bakeVM)
		if derr := t.Delete(ctx, bakeVM); derr != nil {
			return derr
		}
	}
	if err := t.Clone(ctx, r.Base, bakeVM); err != nil {
		return err
	}
	defer func() {
		if err != nil { // a failed bake leaves nothing behind
			cctx := context.WithoutCancel(ctx)
			_ = t.Stop(cctx, bakeVM)
			_ = t.Delete(cctx, bakeVM)
		}
	}()
	vmctx, stopVM := context.WithCancel(ctx)
	defer stopVM()
	wait, err := t.Start(vmctx, bakeVM)
	if err != nil {
		return err
	}
	exited := make(chan struct{})
	go func() { _ = wait(); close(exited) }()
	pool := &Pool{Cfg: Config{BootWait: r.BootWait}, Tart: t, Sleep: sleepCtx}
	if err = pool.waitReady(ctx, bakeVM, exited); err != nil {
		stopVM()
		<-exited
		return err
	}
	f, err := os.Open(archive)
	if err != nil {
		stopVM()
		<-exited
		return err
	}
	defer f.Close()
	steps := []struct {
		in   io.Reader
		argv []string
	}{
		{nil, []string{"/bin/sh", "-c", "sudo rm -rf /usr/local/go && sudo mkdir -p /usr/local"}},
		{f, []string{"/bin/sh", "-c", "sudo tar -xzf - -C /usr/local"}},
		{strings.NewReader(runnerPath), []string{"/bin/sh", "-c", "cat > /Users/admin/actions-runner/.path"}},
		{strings.NewReader(runnerEnv), []string{"/bin/sh", "-c", "cat > /Users/admin/actions-runner/.env"}},
		// Password SSH off: the admin password stays (autologin and the exec
		// agent session need it) but it can no longer be used over the network.
		{strings.NewReader(sshdHardening), []string{"/bin/sh", "-c", "sudo mkdir -p /etc/ssh/sshd_config.d && sudo tee /etc/ssh/sshd_config.d/000-ghr.conf >/dev/null && sudo launchctl disable system/com.openssh.sshd"}},
	}
	for _, s := range steps {
		if _, err = t.Exec(ctx, bakeVM, s.in, s.argv...); err != nil {
			break
		}
	}
	var out []byte
	if err == nil {
		out, err = t.Exec(ctx, bakeVM, nil, "/usr/local/go/bin/go", "version")
	}
	if err == nil && !strings.Contains(string(out), "go"+r.GoVersion) {
		err = fmt.Errorf("guest reports %q, wanted go%s", strings.TrimSpace(string(out)), r.GoVersion)
	}
	_, _ = t.Exec(ctx, bakeVM, nil, "/bin/sh", "-c", "sudo shutdown -h now")
	stopVM()
	<-exited
	if err != nil {
		return err
	}
	logf("baked %s (%s)", r.Out, strings.TrimSpace(string(out)))
	return t.Rename(ctx, bakeVM, r.Out)
}
