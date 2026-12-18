package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"
)

// MaxSlots is Apple's licence limit: two macOS VMs at once per host.
const MaxSlots = 2

// Config configures the pool.
type Config struct {
	Org        string
	Group      string
	Image      string
	Labels     []string
	Slots      int
	BootWait   time.Duration // how long a VM may take to answer tart exec
	JobTimeout time.Duration // upper bound of one job, counted from its start
	IdleMax    time.Duration // an idle runner is recycled after this long
	Backoff    time.Duration // first retry delay after a failed slot cycle
	MaxBackoff time.Duration
}

// DefaultLabels are the labels of a runner; workflows select go-macos-tart.
var DefaultLabels = []string{"self-hosted", "macOS", "ARM64", "go-macos-tart"}

// Validate checks the configuration.
func (c Config) Validate() error {
	switch {
	case c.Org == "" || c.Group == "" || c.Image == "":
		return errors.New("org, group and image are required")
	case c.Slots < 1 || c.Slots > MaxSlots:
		return fmt.Errorf("slots must be 1..%d (Apple licence: two macOS VMs per host)", MaxSlots)
	case !strings.HasPrefix(c.Image, ImagePrefix):
		return fmt.Errorf("image %q must be a baked image named %s*", c.Image, ImagePrefix)
	case c.Backoff <= 0 || c.JobTimeout <= 0 || c.IdleMax <= 0 || c.BootWait <= 0:
		return errors.New("backoff, job timeout, idle max and boot wait must be positive")
	case c.MaxBackoff < c.Backoff:
		return errors.New("max backoff must be at least backoff")
	}
	return nil
}

// Pool keeps Slots idle ephemeral runners.
type Pool struct {
	Cfg    Config
	Tart   Tart
	GH     GitHub
	Log    *log.Logger
	NewID  func() string // injectable for tests
	Sleep  func(ctx context.Context, d time.Duration)
	Now    func() time.Time // injectable for tests
	closed sync.WaitGroup
}

func randomID() string {
	b := make([]byte, 5)
	if _, err := rand.Read(b); err != nil {
		panic(err) // the system source failing is not recoverable
	}
	return hex.EncodeToString(b)
}

func sleepCtx(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

func (p *Pool) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func (p *Pool) logf(f string, a ...any) {
	if p.Log != nil {
		p.Log.Printf(f, a...)
	}
}

// CleanOrphans removes the job VMs and the runners a previous run left behind.
// Only names with the ghr-job- prefix are touched.
func (p *Pool) CleanOrphans(ctx context.Context) error {
	vms, err := p.Tart.List(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, vm := range vms {
		if !strings.HasPrefix(vm, JobPrefix) {
			continue
		}
		p.logf("orphan VM %s: deleting", vm)
		_ = p.Tart.Stop(ctx, vm) // not running is fine
		if err := p.Tart.Delete(ctx, vm); err != nil {
			errs = append(errs, err)
		}
	}
	rs, err := p.GH.ListRunners(ctx, p.Cfg.Org)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	for _, r := range rs {
		if strings.HasPrefix(r.Name, JobPrefix) && !r.Busy {
			p.logf("orphan runner %s (%d): deleting", r.Name, r.ID)
			if err := p.GH.DeleteRunner(ctx, p.Cfg.Org, r.ID); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// Run keeps the slots filled until ctx is cancelled.
func (p *Pool) Run(ctx context.Context) error {
	if err := p.Cfg.Validate(); err != nil {
		return err
	}
	if p.NewID == nil {
		p.NewID = randomID
	}
	if p.Sleep == nil {
		p.Sleep = sleepCtx
	}
	if err := p.CleanOrphans(ctx); err != nil {
		return fmt.Errorf("cleaning orphans: %w", err)
	}
	var wg sync.WaitGroup
	for i := 0; i < p.Cfg.Slots; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p.slot(ctx)
		}()
	}
	wg.Wait()
	return nil
}

func (p *Pool) slot(ctx context.Context) {
	delay := p.Cfg.Backoff
	for ctx.Err() == nil {
		name, err := p.RunOne(ctx)
		if err == nil || ctx.Err() != nil {
			delay = p.Cfg.Backoff
			p.logf("%s: done", name)
			continue
		}
		p.logf("%s: %v (retry in %s)", name, err, delay)
		p.Sleep(ctx, delay)
		if delay *= 2; delay > p.Cfg.MaxBackoff {
			delay = p.Cfg.MaxBackoff
		}
	}
}

// RunOne is one runner's life: clone, boot, register, one job, destroy.
func (p *Pool) RunOne(ctx context.Context) (name string, err error) {
	name = JobPrefix + p.NewID()
	var runnerID int64
	defer func() {
		// The parent context may be cancelled: clean up on a fresh one.
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		_ = p.Tart.Stop(cctx, name)
		if derr := p.Tart.Delete(cctx, name); derr != nil && !strings.Contains(derr.Error(), "does not exist") {
			err = errors.Join(err, derr)
		}
		if runnerID != 0 {
			err = errors.Join(err, p.GH.DeleteRunner(cctx, p.Cfg.Org, runnerID))
		}
	}()

	if err = p.Tart.Clone(ctx, p.Cfg.Image, name); err != nil {
		return name, err
	}
	vmctx, stopVM := context.WithCancel(ctx)
	defer stopVM()
	wait, err := p.Tart.Start(vmctx, name)
	if err != nil {
		return name, err
	}
	exited := make(chan struct{})
	go func() { _ = wait(); close(exited) }()
	defer func() { stopVM(); <-exited }()

	if err = p.waitReady(ctx, name, exited); err != nil {
		return name, err
	}
	// The gateway (also the default resolver) is blocked: use public DNS.
	dctx, dcancel := context.WithTimeout(ctx, time.Minute)
	_, err = p.Tart.Exec(dctx, name, nil, dnsArgv()...)
	dcancel()
	if err != nil {
		return name, fmt.Errorf("set guest DNS: %w", err)
	}
	gid, err := p.GH.GroupID(ctx, p.Cfg.Org, p.Cfg.Group)
	if err != nil {
		return name, err
	}
	var cfg string
	cfg, runnerID, err = p.GH.JITConfig(ctx, p.Cfg.Org, name, gid, p.Cfg.Labels)
	if err != nil {
		return name, err
	}
	p.logf("%s: registered as runner %d", name, runnerID)
	// The JIT config goes in on stdin: not in argv, not in a file on the share.
	// The exec itself has no deadline: the watcher bounds the idle wait
	// (IdleMax) and the job (JobTimeout, counted from when it starts).
	jctx, cancel := context.WithCancel(ctx)
	defer cancel()
	why := make(chan string, 1)
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		p.watch(jctx, cancel, name, why)
	}()
	_, err = p.Tart.Exec(jctx, name, strings.NewReader(cfg+"\n"), "/bin/sh", "-c", startScript)
	cancel()
	<-watched
	select {
	case w := <-why:
		if w == "idle" {
			p.logf("%s: no job within %s, recycling", name, p.Cfg.IdleMax)
			return name, nil
		}
		return name, fmt.Errorf("job exceeded %s", p.Cfg.JobTimeout)
	default:
	}
	return name, err
}

// watchPoll is how often the watcher asks GitHub whether the runner is busy.
const watchPoll = 30 * time.Second

// watch cancels the exec when the runner stayed idle for IdleMax ("idle") or
// has been busy for longer than JobTimeout ("timeout").
func (p *Pool) watch(ctx context.Context, cancel func(), name string, why chan<- string) {
	start := p.now()
	var busySince time.Time
	for {
		p.Sleep(ctx, watchPoll)
		if ctx.Err() != nil {
			return
		}
		if rs, err := p.GH.ListRunners(ctx, p.Cfg.Org); err == nil && busySince.IsZero() {
			for _, r := range rs {
				if r.Name == name && r.Busy {
					busySince = p.now()
				}
			}
		}
		now := p.now()
		switch {
		case busySince.IsZero() && now.Sub(start) >= p.Cfg.IdleMax:
			why <- "idle"
			cancel()
			return
		case !busySince.IsZero() && now.Sub(busySince) >= p.Cfg.JobTimeout:
			why <- "timeout"
			cancel()
			return
		}
	}
}

// startScript reads the JIT config from stdin and runs the runner, which exits
// after its single job.
const startScript = `export PATH=/usr/local/go/bin:/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin; IFS= read -r c; cd /Users/admin/actions-runner && exec ./run.sh --jitconfig "$c"`

// waitReady polls tart exec until the guest answers. exited, when non-nil, is
// closed when the `tart run` process ends: waiting on is then pointless.
func (p *Pool) waitReady(ctx context.Context, name string, exited <-chan struct{}) error {
	deadline := time.Now().Add(p.Cfg.BootWait)
	for {
		select {
		case <-exited:
			return errors.New("tart run exited before the VM became reachable")
		default:
		}
		ectx, cancel := context.WithTimeout(ctx, 30*time.Second)
		_, err := p.Tart.Exec(ectx, name, nil, "/usr/bin/true")
		cancel()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("VM not reachable by tart exec after %s: %w", p.Cfg.BootWait, err)
		}
		p.Sleep(ctx, 3*time.Second)
	}
}
