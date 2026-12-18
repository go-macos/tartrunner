package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
)

// TestMain lets the test binary stand in for the tart executable: when
// FAKE_TART is set it prints its arguments (and stdin when -i) and exits.
func TestMain(m *testing.M) {
	if os.Getenv("FAKE_TART") != "" {
		args := os.Args[1:]
		switch args[0] {
		case "list":
			fmt.Println("ghr-job-a\nmine")
		case "fail":
		default:
			fmt.Println(strings.Join(args, " "))
		}
		if args[0] == "clone" && args[2] == "bad" {
			fmt.Fprintln(os.Stderr, "no such image")
			os.Exit(3)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// TestStartAlwaysUsesSoftnet: a job VM never boots on the plain NAT, which
// reaches the LAN, the host and sibling VMs.
func TestStartAlwaysUsesSoftnet(t *testing.T) {
	args := startArgs("ghr-job-1")
	want := []string{"run", "ghr-job-1", "--no-graphics", "--net-softnet",
		"--net-softnet-block=10.0.0.0/8,172.16.0.0/12,192.168.0.0/16,169.254.0.0/16,100.64.0.0/10,224.0.0.0/4"}
	if strings.Join(args, " ") != strings.Join(want, " ") {
		t.Fatalf("%v", args)
	}
	if err := requireSoftnet([]string{"run", "vm", "--net-softnet"}); err == nil || !strings.Contains(err.Error(), "--net-softnet-block") {
		t.Fatal("a command line without the private block must be refused:", err)
	}
	if got := strings.Join(dnsArgv(), " "); got != "/usr/bin/sudo -n /usr/sbin/networksetup -setdnsservers Ethernet 1.1.1.1 9.9.9.9" {
		t.Fatal(got)
	}
	if requireSoftnet(args) != nil {
		t.Fatal("softnet args refused")
	}
	if err := requireSoftnet([]string{"run", "vm", "--no-graphics"}); err == nil {
		t.Fatal("a command line without softnet must be refused")
	}
	if requireSoftnet([]string{"--net-softnet-block=10.0.0.0/8"}) == nil {
		t.Fatal("only the exact flag counts")
	}
	plain := CLI{Bin: "/nonexistent/tart", runArgs: func(n string) []string { return []string{"run", n} }}
	if _, err := plain.Start(context.Background(), "vm"); err == nil || !strings.Contains(err.Error(), "--net-softnet") {
		t.Fatal("Start must refuse a command line without softnet:", err)
	}
}

func TestTartCLIArguments(t *testing.T) {
	t.Setenv("FAKE_TART", "1")
	c := CLI{Bin: os.Args[0], softnetCheck: func() error { return nil }}
	ctx := context.Background()
	if vms, err := c.List(ctx); err != nil || len(vms) != 2 || vms[0] != "ghr-job-a" {
		t.Fatal(vms, err)
	}
	if err := c.Clone(ctx, "src", "ghr-job-x"); err != nil {
		t.Fatal(err)
	}
	if err := c.Clone(ctx, "bad", "bad"); err == nil || !strings.Contains(err.Error(), "no such image") {
		t.Fatal(err)
	}
	out, err := c.Exec(ctx, "vm", strings.NewReader("in"), "a", "b")
	if err != nil || strings.TrimSpace(string(out)) != "exec -i vm a b" {
		t.Fatalf("%q %v", out, err)
	}
	out, _ = c.Exec(ctx, "vm", nil, "a")
	if strings.TrimSpace(string(out)) != "exec vm a" {
		t.Fatalf("%q", out)
	}
	if c.Stop(ctx, "vm") != nil || c.Delete(ctx, "vm") != nil || c.Rename(ctx, "a", "b") != nil {
		t.Fatal("stop/delete/rename")
	}
	wait, err := c.Start(ctx, "vm")
	if err != nil || wait() != nil {
		t.Fatal(err)
	}
	if _, err := (CLI{Bin: "/nonexistent/tart", softnetCheck: c.softnetCheck}).Start(ctx, "vm"); err == nil {
		t.Fatal("missing binary")
	}
	bad := errors.New("softnet not root-owned")
	if _, err := (CLI{Bin: os.Args[0], softnetCheck: func() error { return bad }}).Start(ctx, "vm"); !errors.Is(err, bad) {
		t.Fatal("Start must refuse when the softnet check fails:", err)
	}
	if (CLI{}).bin() != "tart" {
		t.Fatal("default binary")
	}
	if _, err := (CLI{Bin: "/nonexistent/tart"}).List(ctx); err == nil {
		t.Fatal("list failure")
	}
}

func TestDefaultDeps(t *testing.T) {
	d := defaultDeps()
	if _, err := d.gh("/nonexistent/token"); err == nil {
		t.Fatal("missing token file")
	}
	f := t.TempDir() + "/tok"
	os.WriteFile(f, []byte("t"), 0o600)
	if g, err := d.gh(f); err != nil || g == nil {
		t.Fatal(err)
	}
	if d.launch("this-is-not-a-launchctl-verb-xyz") == nil {
		t.Fatal("launchctl accepted a bogus verb")
	}
	if RootCmd() == nil {
		t.Fatal("RootCmd")
	}
}
