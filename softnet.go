package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

// Softnet runs as root (it configures bootpd and the packet filter), and Tart
// runs the first `softnet` it finds on PATH directly, accepting it when it is
// owned by root and has the set-user-ID bit. The binary Homebrew installs is
// owned by the user in a user-writable tree, so a NOPASSWD sudo rule or a
// SUID bit on it would be root for any process of that user, a CI job that
// escaped its VM included. The program therefore uses its own root-owned copy,
// installed by the operator with two commands (README), and refuses to start a
// VM unless every link of the chain below is root-controlled.
const (
	SoftnetDir = "/usr/local/libexec/tartrunner"
	SoftnetBin = SoftnetDir + "/softnet"
)

// fileStat is what the check reads about one path component.
type fileStat struct {
	Mode    fs.FileMode // from Lstat: a symlink shows ModeSymlink
	UID     uint32
	NotRoot bool // set when the owner could not be read
}

// statFunc is the seam the tests replace.
type statFunc func(path string) (fileStat, error)

func lstat(path string) (fileStat, error) {
	fi, err := os.Lstat(path)
	if err == nil {
		return statOfInfo(fi), nil
	}
	return fileStat{}, err
}

// statOfInfo reads the owner from the system-specific part; when it is
// missing the owner is unknown, which the check treats as not root.
func statOfInfo(fi fs.FileInfo) fileStat {
	var uid uint32
	known := false
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		uid, known = st.Uid, true
	}
	return fileStat{Mode: fi.Mode(), UID: uid, NotRoot: !known}
}

// CheckSoftnetPath verifies that bin, the softnet binary Tart will run, cannot
// be replaced or altered by anyone but root: every directory from / to it is a
// real directory owned by root and not group- or world-writable, and the
// binary is a regular file owned by root, set-user-ID, not group- or
// world-writable.
func CheckSoftnetPath(bin string, stat statFunc) error {
	if !filepath.IsAbs(bin) || filepath.Clean(bin) != bin {
		return fmt.Errorf("softnet path %q is not a clean absolute path", bin)
	}
	chain := []string{"/"}
	cur := ""
	for _, p := range strings.Split(strings.TrimPrefix(bin, "/"), "/") {
		cur += "/" + p
		chain = append(chain, cur)
	}
	for i, cur := range chain {
		last := i == len(chain)-1
		st, err := stat(cur)
		if err != nil {
			return fmt.Errorf("softnet: %s: %w (install the root-owned copy, see README)", cur, err)
		}
		if st.Mode&fs.ModeSymlink != 0 {
			return fmt.Errorf("softnet: %s is a symlink", cur)
		}
		if st.NotRoot || st.UID != 0 {
			return fmt.Errorf("softnet: %s is not owned by root", cur)
		}
		if st.Mode.Perm()&0o022 != 0 {
			return fmt.Errorf("softnet: %s is writable by group or others (%v)", cur, st.Mode.Perm())
		}
		if last {
			if !st.Mode.IsRegular() {
				return fmt.Errorf("softnet: %s is not a regular file", cur)
			}
			if st.Mode&fs.ModeSetuid == 0 {
				return fmt.Errorf("softnet: %s lacks the set-user-ID bit", cur)
			}
		} else if !st.Mode.IsDir() {
			return fmt.Errorf("softnet: %s is not a directory", cur)
		}
	}
	return nil
}

// CheckSoftnet checks the root-owned copy.
func CheckSoftnet() error { return CheckSoftnetPath(SoftnetBin, lstat) }

// softnetEnv returns environ with dir first on PATH, so Tart's PATH lookup of
// `softnet` finds the root-owned copy before /opt/homebrew/bin.
func softnetEnv(environ []string, dir string) []string {
	out := make([]string, 0, len(environ)+1)
	path := ""
	for _, kv := range environ {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			path = v
			continue
		}
		out = append(out, kv)
	}
	if path == "" {
		out = append(out, "PATH="+dir)
	} else {
		out = append(out, "PATH="+dir+":"+path)
	}
	return out
}

// softnetVersion runs `bin --version`.
func softnetVersion(ctx context.Context, bin string) (string, error) {
	out, err := exec.CommandContext(ctx, bin, "--version").Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// DoctorReport is the outcome of `tartrunner doctor`.
type DoctorReport struct {
	Lines []string
	Err   error // the path check: non-nil means job VMs must not start
}

// Doctor checks the root-owned softnet and compares its version with the
// Homebrew one (a stale copy is reported, not fatal: the copy is the one that
// runs).
func Doctor(ctx context.Context, stat statFunc, version func(context.Context, string) (string, error), brew string) DoctorReport {
	var r DoctorReport
	if err := CheckSoftnetPath(SoftnetBin, stat); err != nil {
		r.Err = err
		r.Lines = append(r.Lines, "FAIL "+err.Error())
		return r
	}
	r.Lines = append(r.Lines, "ok   "+SoftnetBin+": root-owned, set-user-ID, every parent root-owned and not group/world-writable")
	have, err := version(ctx, SoftnetBin)
	if err != nil {
		r.Lines = append(r.Lines, "warn softnet --version: "+err.Error())
		return r
	}
	r.Lines = append(r.Lines, "ok   installed version: "+have)
	if brew == "" {
		return r
	}
	want, err := version(ctx, brew)
	switch {
	case err != nil:
		if !errors.Is(err, exec.ErrNotFound) && !errors.Is(err, fs.ErrNotExist) {
			r.Lines = append(r.Lines, "warn brew softnet --version: "+err.Error())
		}
	case want != have:
		r.Lines = append(r.Lines, fmt.Sprintf("warn root copy is %q but Homebrew has %q: re-run the install commands (README)", have, want))
	default:
		r.Lines = append(r.Lines, "ok   same version as Homebrew")
	}
	return r
}
