package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/go-hamadryad/hamadryad/cobra"
)

var osExit = os.Exit

// deps are the seams the tests replace.
type deps struct {
	tart   Tart
	gh     func(tokenFile string) (GitHub, error)
	fetch  Fetcher
	launch func(args ...string) error // launchctl
	home   func() (string, error)
	exe    func() (string, error) // os.Executable
	cache  func() (string, error) // os.UserCacheDir
	lock   func() (release func(), err error)
	doctor func(ctx context.Context) DoctorReport
}

// BrewSoftnet is where Homebrew links softnet; only its version is read.
const BrewSoftnet = "/opt/homebrew/bin/softnet"

func defaultDeps() deps {
	return deps{
		tart: CLI{},
		gh: func(tf string) (GitHub, error) {
			tok, err := ReadToken(tf)
			if err != nil {
				return nil, err
			}
			return NewClient(tok), nil
		},
		fetch: HTTPSFetch,
		launch: func(args ...string) error {
			return exec.Command("launchctl", args...).Run()
		},
		home:  os.UserHomeDir,
		exe:   os.Executable,
		cache: os.UserCacheDir,
		lock: func() (func(), error) {
			c, err := os.UserCacheDir()
			if err != nil {
				return nil, err
			}
			return AcquireLock(filepath.Join(c, "tartrunner", "host.lock"))
		},
		doctor: func(ctx context.Context) DoctorReport {
			return Doctor(ctx, lstat, softnetVersion, BrewSoftnet)
		},
	}
}

// RootCmd builds the command tree.
func RootCmd() *cobra.Command { return rootCmd(defaultDeps()) }

func rootCmd(d deps) *cobra.Command {
	var tokenFile string
	root := &cobra.Command{
		Use:           "tartrunner",
		Short:         "Ephemeral Tart macOS VMs as just-in-time GitHub Actions runners",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	home, _ := d.home()
	root.PersistentFlags().StringVar(&tokenFile, "token-file", filepath.Join(home, ".github-token"), "file holding the GitHub token (mode 600)")

	var cfg Config
	var labels []string
	run := &cobra.Command{
		Use:   "run",
		Short: "Keep idle ephemeral runners: clone, boot, register, one job, destroy, replace",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg.Labels = labels
			if err := cfg.Validate(); err != nil {
				return err
			}
			gh, err := d.gh(tokenFile)
			if err != nil {
				return err
			}
			unlock, err := d.lock()
			if err != nil {
				return err
			}
			defer unlock()
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			p := &Pool{Cfg: cfg, Tart: d.tart, GH: gh, Log: log.New(cmd.ErrOrStderr(), "tartrunner: ", log.LstdFlags)}
			return p.Run(ctx)
		},
	}
	f := run.Flags()
	f.StringVar(&cfg.Org, "org", "go-macos", "organisation")
	f.StringVar(&cfg.Group, "group", "macos-tart", "runner group the runners join")
	f.StringVar(&cfg.Image, "image", "ghr-image-tahoe-go1.27.3", "baked image (ghr-image-*)")
	f.StringSliceVar(&labels, "label", DefaultLabels, "runner labels")
	f.IntVar(&cfg.Slots, "slots", 1, "idle runners kept (1..2, Apple licence)")
	f.DurationVar(&cfg.BootWait, "boot-wait", 10*time.Minute, "how long a VM may take to answer tart exec")
	f.DurationVar(&cfg.JobTimeout, "job-timeout", 6*time.Hour+30*time.Minute, "upper bound of one job, counted from its start")
	f.DurationVar(&cfg.IdleMax, "idle-max", time.Hour, "an idle runner is recycled after this long")
	f.DurationVar(&cfg.Backoff, "backoff", 30*time.Second, "first retry delay after a failure")
	f.DurationVar(&cfg.MaxBackoff, "max-backoff", 5*time.Minute, "longest retry delay")

	clean := &cobra.Command{
		Use:   "clean",
		Short: "Delete orphan ghr-job-* VMs and runners",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			unlock, err := d.lock()
			if err != nil {
				return err
			}
			defer unlock()
			gh, err := d.gh(tokenFile)
			if err != nil {
				return err
			}
			org, _ := cmd.Flags().GetString("org")
			p := &Pool{Cfg: Config{Org: org}, Tart: d.tart, GH: gh, Log: log.New(cmd.ErrOrStderr(), "tartrunner: ", 0)}
			return p.CleanOrphans(cmd.Context())
		},
	}
	clean.Flags().String("org", "go-macos", "organisation")

	var rec Recipe
	bake := &cobra.Command{
		Use:   "bake",
		Short: "Build the runner image from the committed recipe (base image + pinned Go)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if rec.CacheDir == "" {
				c, err := d.cache()
				if err != nil {
					return err
				}
				rec.CacheDir = filepath.Join(c, "tartrunner")
			}
			lg := log.New(cmd.ErrOrStderr(), "tartrunner: ", log.LstdFlags)
			return Bake(cmd.Context(), d.tart, d.fetch, rec, lg.Printf)
		},
	}
	bf := bake.Flags()
	bf.StringVar(&rec.Base, "base", "ghcr.io/cirruslabs/macos-tahoe-base:latest", "base image")
	bf.StringVar(&rec.GoVersion, "go", "1.27.3", "Go version (the one go-macos CI pins)")
	bf.StringVar(&rec.Out, "out", "ghr-image-tahoe-go1.27.3", "image name (ghr-image-*)")
	bf.DurationVar(&rec.BootWait, "boot-wait", 10*time.Minute, "how long the VM may take to answer tart exec")

	var spec GroupSpec
	var org string
	var approval bool
	group := &cobra.Command{
		Use:   "group",
		Short: "Create or reconcile the runner group (restricted repositories and pinned workflow)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			gh, err := d.gh(tokenFile)
			if err != nil {
				return err
			}
			g, err := gh.EnsureGroup(cmd.Context(), org, spec)
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "group %s (%d): repositories %s; workflows %s\n",
				g.Name, g.ID, strings.Join(spec.Repos, ","), strings.Join(spec.Workflows, ","))
			if approval {
				if err := gh.SetApprovalPolicy(cmd.Context(), org, "all_external_contributors"); err != nil {
					return err
				}
				fmt.Fprintln(cmd.OutOrStdout(), "fork pull request approval: all_external_contributors")
			}
			return nil
		},
	}
	gf := group.Flags()
	gf.StringVar(&org, "org", "go-macos", "organisation")
	gf.StringVar(&spec.Name, "name", "macos-tart", "group name")
	gf.StringSliceVar(&spec.Repos, "repos", nil, "repositories admitted (names)")
	gf.StringSliceVar(&spec.Workflows, "workflow", nil, "pinned reusable workflow owner/repo/path@ref (repeatable)")
	gf.BoolVar(&approval, "require-approval", true, "also set the org fork-PR approval policy to all_external_contributors")

	install := &cobra.Command{
		Use:   "install-agent",
		Short: "Install and start a user LaunchAgent that runs `tartrunner run` (no root)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			exe, err := d.exe()
			if err != nil {
				return err
			}
			h, err := d.home()
			if err != nil {
				return err
			}
			path, err := WriteAgent(h, exe, os.Getuid(), cfg.Org, cfg.Group, cfg.Image, cfg.Slots, tokenFile)
			if err != nil {
				return err
			}
			target := fmt.Sprintf("gui/%d", os.Getuid())
			_ = d.launch("bootout", target+"/"+AgentLabel)
			if err := d.launch("bootstrap", target, path); err != nil {
				return fmt.Errorf("launchctl bootstrap: %w", err)
			}
			fmt.Fprintln(cmd.OutOrStdout(), "installed", path)
			return nil
		},
	}
	install.Flags().StringVar(&cfg.Org, "org", "go-macos", "organisation")
	install.Flags().StringVar(&cfg.Group, "group", "macos-tart", "runner group")
	install.Flags().StringVar(&cfg.Image, "image", "ghr-image-tahoe-go1.27.3", "baked image")
	install.Flags().IntVar(&cfg.Slots, "slots", 1, "idle runners (1..2)")

	doctor := &cobra.Command{
		Use:   "doctor",
		Short: "Check the root-owned softnet that job VMs need; fails if VMs must not start",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			r := d.doctor(cmd.Context())
			for _, l := range r.Lines {
				fmt.Fprintln(cmd.OutOrStdout(), l)
			}
			return r.Err
		},
	}

	root.AddCommand(run, clean, bake, group, install, doctor)
	return root
}

func execute() int {
	ctx := context.Background()
	cmd := RootCmd()
	cmd.SetContext(ctx)
	if err := cmd.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "tartrunner:", err)
		return 1
	}
	return 0
}

func main() { osExit(execute()) }
