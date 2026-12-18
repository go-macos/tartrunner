package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"
)

// Prefixes. Only VMs named with one of them are ever touched: this machine
// holds many personal VMs.
const (
	JobPrefix   = "ghr-job-"   // ephemeral runner VMs, deleted after one job
	ImagePrefix = "ghr-image-" // baked images, never auto-deleted
)

// Tart is the part of the tart CLI the program drives.
type Tart interface {
	List(ctx context.Context) ([]string, error)
	Clone(ctx context.Context, src, name string) error
	// Start boots the VM headless and returns a function that waits for it to
	// exit; cancelling ctx stops the process.
	Start(ctx context.Context, name string) (wait func() error, err error)
	Exec(ctx context.Context, name string, stdin io.Reader, argv ...string) ([]byte, error)
	Stop(ctx context.Context, name string) error
	Delete(ctx context.Context, name string) error
	Rename(ctx context.Context, from, to string) error
}

// CLI runs the tart binary.
type CLI struct {
	Bin     string
	runArgs func(name string) []string // test seam; nil = startArgs

	softnetCheck func() error // test seam; nil = CheckSoftnet
}

func (t CLI) bin() string {
	if t.Bin == "" {
		return "tart"
	}
	return t.Bin
}

func (t CLI) run(ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, t.bin(), args...)
	cmd.Stdin = stdin
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	if err != nil {
		return out.Bytes(), fmt.Errorf("tart %s: %w: %s", args[0], err, strings.TrimSpace(out.String()))
	}
	return out.Bytes(), nil
}

// List returns the names of the local VMs.
func (t CLI) List(ctx context.Context) ([]string, error) {
	out, err := t.run(ctx, nil, "list", "--source", "local", "--format", "text", "-q")
	if err != nil {
		return nil, err
	}
	return strings.Fields(string(out)), nil
}

func (t CLI) Clone(ctx context.Context, src, name string) error {
	_, err := t.run(ctx, nil, "clone", src, name)
	return err
}

// PrivateBlock is the --net-softnet-block value of every job VM. Measured on
// this host: with --net-softnet alone the guest reaches its vmnet gateway, i.e.
// the Mac itself (ssh 22 and SMB 445 answered); it does not reach the LAN or a
// sibling VM. Blocking the private ranges closes the gateway too, and public
// addresses stay reachable. The gateway was also the guest's DNS server, so the
// guest is given public resolvers (GuestDNS) before the job starts.
const PrivateBlock = "10.0.0.0/8,172.16.0.0/12,192.168.0.0/16,169.254.0.0/16,100.64.0.0/10,224.0.0.0/4"

// GuestDNS are the resolvers installed in the guest (the gateway is blocked).
var GuestDNS = []string{"1.1.1.1", "9.9.9.9"}

// startArgs is the `tart run` command line of a job VM. --net-softnet is not
// optional: Softnet is a userspace packet filter that keeps the guest from
// reaching the LAN and other VMs (ARP/MAC spoofing included); with
// --net-softnet-block it also keeps the guest off the host's gateway address
// and every private range. Tart runs the root-owned set-user-ID copy of
// softnet (softnet.go).
func startArgs(name string) []string {
	return []string{"run", name, "--no-graphics", "--net-softnet", "--net-softnet-block=" + PrivateBlock}
}

// requireSoftnet refuses a `tart run` command line without --net-softnet and
// the private-range block.
func requireSoftnet(args []string) error {
	if !slices.Contains(args, "--net-softnet") {
		return errors.New("refusing to start a VM without --net-softnet")
	}
	if !slices.Contains(args, "--net-softnet-block="+PrivateBlock) {
		return errors.New("refusing to start a VM without --net-softnet-block=" + PrivateBlock)
	}
	return nil
}

// dnsArgv is the guest command that points the guest at GuestDNS.
func dnsArgv() []string {
	return append([]string{"/usr/bin/sudo", "-n", "/usr/sbin/networksetup", "-setdnsservers", "Ethernet"}, GuestDNS...)
}

func (t CLI) checkSoftnet() error {
	if t.softnetCheck != nil {
		return t.softnetCheck()
	}
	return CheckSoftnet()
}

func (t CLI) Start(ctx context.Context, name string) (func() error, error) {
	build := startArgs
	if t.runArgs != nil { // a test seam: proves Start itself refuses
		build = t.runArgs
	}
	args := build(name)
	if err := requireSoftnet(args); err != nil {
		return nil, err
	}
	if err := t.checkSoftnet(); err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, t.bin(), args...)
	cmd.Env = softnetEnv(os.Environ(), SoftnetDir) // the root-owned softnet wins on PATH
	cmd.WaitDelay = 30 * time.Second
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return cmd.Wait, nil
}

func (t CLI) Exec(ctx context.Context, name string, stdin io.Reader, argv ...string) ([]byte, error) {
	args := []string{"exec"}
	if stdin != nil {
		args = append(args, "-i")
	}
	args = append(args, name)
	args = append(args, argv...)
	return t.run(ctx, stdin, args...)
}

func (t CLI) Stop(ctx context.Context, name string) error {
	_, err := t.run(ctx, nil, "stop", name)
	return err
}

func (t CLI) Delete(ctx context.Context, name string) error {
	_, err := t.run(ctx, nil, "delete", name)
	return err
}

func (t CLI) Rename(ctx context.Context, from, to string) error {
	_, err := t.run(ctx, nil, "rename", from, to)
	return err
}
