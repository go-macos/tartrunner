package main

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"strings"
	"testing"
)

// goodTree is a root-controlled chain down to the softnet binary.
func goodTree() map[string]fileStat {
	dir := fileStat{Mode: fs.ModeDir | 0o755}
	return map[string]fileStat{
		"/":                  dir,
		"/usr":               dir,
		"/usr/local":         dir,
		"/usr/local/libexec": dir,
		SoftnetDir:           dir,
		SoftnetBin:           {Mode: fs.ModeSetuid | 0o750},
	}
}

func statOf(m map[string]fileStat) statFunc {
	return func(p string) (fileStat, error) {
		st, ok := m[p]
		if !ok {
			return fileStat{}, &fs.PathError{Op: "lstat", Path: p, Err: fs.ErrNotExist}
		}
		return st, nil
	}
}

func TestCheckSoftnetPathAcceptsARootControlledChain(t *testing.T) {
	if err := CheckSoftnetPath(SoftnetBin, statOf(goodTree())); err != nil {
		t.Fatal(err)
	}
}

func TestCheckSoftnetPathRefusesEveryWeakLink(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(m map[string]fileStat)
		want   string
	}{
		{"binary owned by the user", func(m map[string]fileStat) {
			m[SoftnetBin] = fileStat{Mode: fs.ModeSetuid | 0o750, UID: 501}
		}, "not owned by root"},
		{"binary without setuid", func(m map[string]fileStat) {
			m[SoftnetBin] = fileStat{Mode: 0o750}
		}, "set-user-ID"},
		{"binary group writable", func(m map[string]fileStat) {
			m[SoftnetBin] = fileStat{Mode: fs.ModeSetuid | 0o770}
		}, "writable"},
		{"binary world writable", func(m map[string]fileStat) {
			m[SoftnetBin] = fileStat{Mode: fs.ModeSetuid | 0o752}
		}, "writable"},
		{"binary is a symlink", func(m map[string]fileStat) {
			m[SoftnetBin] = fileStat{Mode: fs.ModeSymlink | fs.ModeSetuid | 0o750}
		}, "symlink"},
		{"binary is a directory", func(m map[string]fileStat) {
			m[SoftnetBin] = fileStat{Mode: fs.ModeDir | fs.ModeSetuid | 0o750}
		}, "regular file"},
		{"parent owned by the user", func(m map[string]fileStat) {
			m[SoftnetDir] = fileStat{Mode: fs.ModeDir | 0o755, UID: 501}
		}, "not owned by root"},
		{"parent group writable", func(m map[string]fileStat) {
			m["/usr/local"] = fileStat{Mode: fs.ModeDir | 0o775}
		}, "writable"},
		{"parent is a symlink", func(m map[string]fileStat) {
			m["/usr/local/libexec"] = fileStat{Mode: fs.ModeSymlink | 0o755}
		}, "symlink"},
		{"parent is a file", func(m map[string]fileStat) {
			m["/usr"] = fileStat{Mode: 0o755}
		}, "not a directory"},
		{"owner unreadable", func(m map[string]fileStat) {
			m["/"] = fileStat{Mode: fs.ModeDir | 0o755, NotRoot: true}
		}, "not owned by root"},
		{"missing", func(m map[string]fileStat) { delete(m, SoftnetBin) }, "install"},
	}
	for _, c := range cases {
		m := goodTree()
		c.mutate(m)
		err := CheckSoftnetPath(SoftnetBin, statOf(m))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	// A stat that approves everything: only the path-shape check can refuse.
	anything := func(p string) (fileStat, error) {
		if strings.HasSuffix(p, "softnet") {
			return fileStat{Mode: fs.ModeSetuid | 0o750}, nil
		}
		return fileStat{Mode: fs.ModeDir | 0o755}, nil
	}
	if err := CheckSoftnetPath("/opt/x/softnet", anything); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"relative/softnet", "/usr/local/../softnet", "/usr//softnet", "/usr/softnet/", ""} {
		if CheckSoftnetPath(p, anything) == nil {
			t.Errorf("%q accepted", p)
		}
	}
}

type noSys struct{ fs.FileInfo }

func (noSys) Sys() any          { return nil }
func (noSys) Mode() fs.FileMode { return 0o755 }

func TestUnknownOwnerIsNotRoot(t *testing.T) {
	if st := statOfInfo(noSys{}); !st.NotRoot {
		t.Fatalf("%+v", st)
	}
	fi, err := os.Lstat("/")
	if err != nil {
		t.Fatal(err)
	}
	if st := statOfInfo(fi); st.NotRoot || st.UID != 0 {
		t.Fatalf("/ is owned by root: %+v", st)
	}
}

func TestSoftnetVersionRunsTheBinary(t *testing.T) {
	t.Setenv("FAKE_TART", "1") // the test binary prints its arguments
	v, err := softnetVersion(context.Background(), os.Args[0])
	if err != nil || v != "--version" {
		t.Fatalf("%q %v", v, err)
	}
	if _, err := softnetVersion(context.Background(), "/nonexistent/softnet"); err == nil {
		t.Fatal("a missing binary")
	}
}

// The real chain on this host cannot be root-owned in a test, but the real
// lstat must read an owner and a mode.
func TestLstatReadsOwnerAndMode(t *testing.T) {
	f := t.TempDir() + "/f"
	if err := os.WriteFile(f, nil, 0o640); err != nil {
		t.Fatal(err)
	}
	st, err := lstat(f)
	if err != nil || st.NotRoot || st.UID != uint32(os.Getuid()) || st.Mode.Perm() != 0o640 {
		t.Fatalf("%+v %v", st, err)
	}
	if _, err := lstat(f + "/nope"); err == nil {
		t.Fatal("missing file")
	}
	if CheckSoftnet() == nil && os.Getuid() != 0 {
		t.Log("a root-owned softnet is installed on this host")
	}
}

func TestSoftnetEnvPutsTheRootCopyFirst(t *testing.T) {
	got := softnetEnv([]string{"A=1", "PATH=/opt/homebrew/bin:/usr/bin", "B=2"}, SoftnetDir)
	want := []string{"A=1", "B=2", "PATH=" + SoftnetDir + ":/opt/homebrew/bin:/usr/bin"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("%v", got)
	}
	got = softnetEnv([]string{"A=1"}, SoftnetDir)
	if got[len(got)-1] != "PATH="+SoftnetDir {
		t.Fatalf("%v", got)
	}
}

func TestDoctor(t *testing.T) {
	ctx := context.Background()
	ver := func(v map[string]string) func(context.Context, string) (string, error) {
		return func(_ context.Context, bin string) (string, error) {
			s, ok := v[bin]
			if !ok {
				return "", errors.New("exec: not found")
			}
			return s, nil
		}
	}
	// A weak chain fails and does not even run the binary.
	m := goodTree()
	m[SoftnetBin] = fileStat{Mode: fs.ModeSetuid | 0o750, UID: 501}
	ran := false
	r := Doctor(ctx, statOf(m), func(context.Context, string) (string, error) { ran = true; return "", nil }, BrewSoftnet)
	if r.Err == nil || ran || !strings.HasPrefix(r.Lines[0], "FAIL") {
		t.Fatalf("%+v ran=%v", r, ran)
	}
	good := statOf(goodTree())
	r = Doctor(ctx, good, ver(map[string]string{SoftnetBin: "softnet 0.26.0", BrewSoftnet: "softnet 0.26.0"}), BrewSoftnet)
	if r.Err != nil || !strings.Contains(strings.Join(r.Lines, "\n"), "same version") {
		t.Fatalf("%+v", r)
	}
	r = Doctor(ctx, good, ver(map[string]string{SoftnetBin: "softnet 0.25.0", BrewSoftnet: "softnet 0.26.0"}), BrewSoftnet)
	if r.Err != nil || !strings.Contains(strings.Join(r.Lines, "\n"), "re-run the install") {
		t.Fatalf("a stale copy must be reported: %+v", r)
	}
	r = Doctor(ctx, good, ver(map[string]string{}), BrewSoftnet)
	if r.Err != nil || !strings.Contains(r.Lines[len(r.Lines)-1], "warn softnet --version") {
		t.Fatalf("%+v", r)
	}
	r = Doctor(ctx, good, ver(map[string]string{SoftnetBin: "softnet 0.26.0"}), BrewSoftnet)
	if r.Err != nil || !strings.Contains(r.Lines[len(r.Lines)-1], "warn brew softnet") {
		t.Fatalf("%+v", r)
	}
	r = Doctor(ctx, good, ver(map[string]string{SoftnetBin: "softnet 0.26.0"}), "")
	if r.Err != nil || len(r.Lines) != 2 {
		t.Fatalf("%+v", r)
	}
}

func TestDoctorCommand(t *testing.T) {
	d := deps{home: func() (string, error) { return "/h", nil }}
	d.doctor = func(context.Context) DoctorReport { return DoctorReport{Lines: []string{"ok x"}} }
	out, err := runCLI(t, d, "doctor")
	if err != nil || !strings.Contains(out, "ok x") {
		t.Fatal(out, err)
	}
	bad := errors.New("weak")
	d.doctor = func(context.Context) DoctorReport { return DoctorReport{Lines: []string{"FAIL y"}, Err: bad} }
	out, err = runCLI(t, d, "doctor")
	if !errors.Is(err, bad) || !strings.Contains(out, "FAIL y") {
		t.Fatal(out, err)
	}
}
