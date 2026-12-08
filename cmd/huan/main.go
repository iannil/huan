package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"runtime/pprof"
	"strings"
	"syscall"
	"time"

	"github.com/iannil/huan/internal/build"
	"github.com/iannil/huan/internal/config"
	"github.com/iannil/huan/internal/daemon"
	"github.com/iannil/huan/internal/deploy"
	"github.com/iannil/huan/internal/image"
	"github.com/iannil/huan/internal/observability"
	"github.com/iannil/huan/internal/plugin"
	"github.com/iannil/huan/internal/release"
	"github.com/iannil/huan/internal/theme"
	"github.com/iannil/huan/internal/version"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

var (
	sourceDir string
	rootCmd   = &cobra.Command{
		Use:   "huan",
		Short: "A static site generator",
		Long:  "huan is a static site generator written in Go for file-based content publishing.",
	}
	daemonCmd = newCmd("daemon", "Start the production content server", nil, func(cmd *cobra.Command, _ []string) error {
		fmt.Println("huan daemon: starting (v0.6.0) ...")
		cfg, err := config.Load(sourceDir)
		if err != nil {
			return fmt.Errorf("daemon: load config: %w", err)
		}
		disablePlugin := flagBool(cmd, "disable-plugin")
		var reg *plugin.Registry
		if !disablePlugin {
			if reg, err = newPluginRegistry(cfg, sourceDir, ""); err != nil {
				return fmt.Errorf("daemon: register compiled plugins: %w", err)
			}
		}
		return daemon.Run(daemon.Options{
			SourceDir: sourceDir, ConfigPath: flagStr(cmd, "config"), Port: flagStr(cmd, "port"),
			Bind: flagStr(cmd, "bind"), TLSCert: flagStr(cmd, "tls-cert"), TLSKey: flagStr(cmd, "tls-key"),
			Systemd: flagBool(cmd, "systemd"), BuildDrafts: flagBool(cmd, "buildDrafts"),
			PluginDir: flagStr(cmd, "plugin-dir"), DisablePlugin: disablePlugin,
			PluginRegistry: reg, ThemeManager: initThemeManager(cfg, reg, cmd.ErrOrStderr()),
		})
	})
)

func init() {
	rootCmd.PersistentFlags().StringVarP(&sourceDir, "source", "s", ".", "source directory containing huan.yaml and content/")
	rootCmd.AddCommand(devCmd, daemonCmd)
	f := daemonCmd.Flags()
	f.String("port", "8080", "HTTP listen port")
	f.String("bind", "0.0.0.0", "interface to bind")
	f.String("config", "", "daemon config file path (daemon.yaml)")
	f.String("tls-cert", "", "TLS certificate path")
	f.String("tls-key", "", "TLS private key path")
	f.Bool("systemd", false, "enable systemd notify integration")
	f.BoolP("buildDrafts", "D", false, "include draft content")
	f.String("plugin-dir", "", "plugin directory (default: <sourceDir>/plugins)")
	f.Bool("disable-plugin", false, "disable plugin loading")
}

func main() {
	serveCmd := &cobra.Command{Use: "serve", Short: "DEPRECATED: use 'huan dev' instead", Hidden: true, Deprecated: "use 'huan dev' instead", RunE: runDev}
	serveCmd.Flags().AddFlagSet(devCmd.Flags())
	rootCmd.AddCommand(
		newBuildCmd(), serveCmd, newDeployCmd(), newPluginCmd(), newReleaseCmd(),
		newVersionCmd(), newEnvCmd(), newConfigCmd(), newListCmd(), newNewCmd(),
		newSyncCmd(), newTocCmd(), newExportCmd(), newThemeCmd(),
	)
	if err := rootCmd.Execute(); err != nil {
		os.Exit(1)
	}
}

func newCmd(use, short string, args cobra.PositionalArgs, run func(*cobra.Command, []string) error, subs ...*cobra.Command) *cobra.Command {
	c := &cobra.Command{Use: use, Short: short, Args: args, RunE: run}
	c.AddCommand(subs...)
	return c
}

func runServe(cmd *cobra.Command, args []string) error {
	fmt.Println("WARNING: 'huan serve' is deprecated, use 'huan dev' instead")
	return runDev(cmd, args)
}

func newVersionCmd() *cobra.Command {
	return newCmd("version", "Display version", nil, func(*cobra.Command, []string) error {
		fmt.Printf("huan %s\n", version.StringWithVCS())
		return nil
	})
}

func newEnvCmd() *cobra.Command {
	return newCmd("env", "Display version and environment info", nil, func(*cobra.Command, []string) error {
		fmt.Printf("huan %s\n", version.StringWithVCS())
		if vcs := version.VCS(); vcs.Available {
			fmt.Printf("vcs %s %s %s\n", vcs.SHA, vcs.CommitTime, map[bool]string{false: "clean", true: "dirty"}[vcs.Dirty])
		} else {
			fmt.Println("vcs (unavailable)")
		}
		fmt.Printf("go %s\nplatform %s/%s\n", runtime.Version(), runtime.GOOS, runtime.GOARCH)
		if info, ok := debug.ReadBuildInfo(); ok {
			for _, mod := range info.Deps {
				fmt.Printf("dep %s %s\n", mod.Path, mod.Version)
			}
		}
		return nil
	})
}

func newConfigCmd() *cobra.Command {
	return newCmd("config", "Display project configuration", nil, func(*cobra.Command, []string) error {
		cfg, err := config.Load(sourceDir)
		if err != nil {
			return err
		}
		out, err := yaml.Marshal(cfg)
		if err != nil {
			return fmt.Errorf("marshal config: %w", err)
		}
		fmt.Print(string(out))
		return nil
	})
}

func newDeployCmd() *cobra.Command {
	cf := newCmd("cloudflare [target]", "Deploy via Cloudflare (Pages in PR1; R2 in PR2; Worker in PR3)", cobra.MaximumNArgs(1), func(cmd *cobra.Command, args []string) error {
		cfg, err := config.Load(sourceDir)
		if err != nil {
			return fmt.Errorf("load config: %w", err)
		}
		target, outputDir := "pages", filepath.Join(sourceDir, cfg.PublishDir)
		if len(args) > 0 {
			target = args[0]
		}
		if flagBool(cmd, "build") {
			if _, err := build.BuildSite(build.Options{SourceDir: sourceDir, OutputDir: outputDir}); err != nil {
				return fmt.Errorf("build: %w", err)
			}
		}
		deployer, err := findCapabilityPlugin[deploy.Deployer](cfg, flagStr(cmd, "plugin-dir"), "deploy.Deployer", "deployer", "a deployer")
		if err != nil {
			return err
		}
		concurrency := flagInt(cmd, "concurrency")
		if concurrency <= 0 {
			concurrency = min(runtime.GOMAXPROCS(0), 8)
		}
		r, err := deployer.Deploy(context.Background(), deploy.Options{
			SourceDir: sourceDir, OutputDir: outputDir, Targets: []string{target},
			DryRun: flagBool(cmd, "dry-run"), Concurrency: concurrency,
			Pages: &deploy.PagesOptions{Branch: flagStr(cmd, "branch"), CommitSHA: flagStr(cmd, "commit-sha"), CommitMessage: flagStr(cmd, "commit-message")},
			R2:    &deploy.R2Options{Prune: flagBool(cmd, "prune")},
		})
		if r != nil {
			fmt.Printf("deploy target=%s trace_id=%s\n  attempted=%d succeeded=%d skipped=%d failed=%d duration_ms=%d\n",
				r.Target, r.TraceID, r.Attempted, r.Succeeded, r.Skipped, r.Failed, r.DurationMs)
			if len(r.Failures) > 0 {
				fmt.Printf("  failures (%d):\n", len(r.Failures))
				for _, f := range r.Failures {
					fmt.Printf("    %s [%s]: %s\n", f.Path, f.Stage, f.Error)
				}
			}
		}
		return err
	})
	f := cf.Flags()
	f.Bool("build", false, "build the site before deploying")
	f.Bool("dry-run", false, "compute manifests but do not perform network calls")
	f.String("branch", "", "override yaml pages.branch (use 'preview' for CF Pages preview deployment)")
	f.Int("concurrency", 0, "max CPU-bound goroutines for hashing/base64 (0 = min(GOMAXPROCS, 8))")
	f.String("commit-sha", "", "commit SHA to attach to the deployment (default: git HEAD)")
	f.String("commit-message", "", "commit message to attach (default: git log -1)")
	f.Bool("prune", false, "(r2 only) delete remote objects under your configured to: prefixes that are not in local sync set")
	f.String("plugin-dir", "", "directory containing .so plugin files (default: <source>/plugins)")
	return newCmd("deploy", "Deploy the site to a remote target", nil, nil, cf)
}

func newReleaseCmd() *cobra.Command {
	cmd := newCmd("release", "Cross-compile huan and package release artifacts", nil, func(cmd *cobra.Command, _ []string) error {
		targets, err := parseTargetsFlag(flagStr(cmd, "targets"))
		if err != nil {
			return fmt.Errorf("--targets: %w", err)
		}
		ver := version.String()
		if err := release.ValidateVersion(ver); err != nil {
			return fmt.Errorf("VERSION file: %w", err)
		}
		outDir := fallback(flagStr(cmd, "out-dir"), filepath.Join(sourceDir, "release", ver))
		traceID := observability.NewTraceID()
		logger := observability.NewLogger(traceID)
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		r, err := release.Release(ctx, release.Options{
			Version: ver, OutDir: outDir, Targets: targets, SourceDir: sourceDir,
			DryRun: flagBool(cmd, "dry-run"), TraceID: traceID,
		}, &release.GoBuildBuilder{SourceDir: sourceDir, Logger: logger}, logger)
		if r != nil {
			status := map[bool]string{false: "ok", true: "partial"}[len(r.Failures) > 0]
			if r.DryRun {
				status = "dry-run"
			}
			fmt.Printf("release version=%s trace_id=%s status=%s\n  artifacts=%d failures=%d duration_ms=%d\n",
				r.Version, r.TraceID, status, len(r.Artifacts), len(r.Failures), r.DurationMs)
			if r.GitSHA != "" {
				fmt.Printf("  git_sha=%s%s go=%s\n", r.GitSHA, map[bool]string{true: " (dirty)"}[r.GitDirty], r.GoVersion)
			}
			if !r.DryRun {
				fmt.Printf("  out_dir=%s\n", r.OutDir)
			}
			for _, a := range r.Artifacts {
				fmt.Printf("  artifact %s sha256=%s size=%d\n", a.Name, a.SHA256, a.Size)
			}
			for _, fl := range r.Failures {
				fmt.Printf("  failure target=%s phase=%s error=%s\n", fl.Target, fl.Phase, fl.Error)
			}
			_ = json.NewEncoder(os.Stderr).Encode(r)
		}
		return err
	})
	f := cmd.Flags()
	f.String("targets", "all", "comma-separated GOOS/GOARCH list, 'all' for the 5 standard targets, or 'current' for the host platform")
	f.Bool("dry-run", false, "build into a temp dir, write nothing to /release/, delete temp at the end")
	f.String("out-dir", "", "override the output directory (default: <sourceDir>/release/<version>/)")
	return cmd
}

func parseTargetsFlag(flag string) ([]release.Target, error) {
	switch flag {
	case "all":
		return release.StandardTargets, nil
	case "current":
		return []release.Target{release.HostTarget()}, nil
	case "":
		return nil, fmt.Errorf("empty targets flag")
	}
	var out []release.Target
	for _, p := range strings.Split(flag, ",") {
		if p = strings.TrimSpace(p); p == "" {
			continue
		}
		goos, arch, ok := strings.Cut(p, "/")
		if !ok || goos == "" || arch == "" {
			return nil, fmt.Errorf("invalid target %q (expected os/arch like darwin/arm64)", p)
		}
		out = append(out, release.Target{OS: goos, Arch: arch})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no targets parsed from %q", flag)
	}
	return out, nil
}

func startCPUProfile() func() {
	if p := os.Getenv("HUAN_CPUPROFILE"); p != "" {
		f, err := os.Create(p)
		if err != nil {
			fmt.Fprintf(os.Stderr, "cpuprofile: %v\n", err)
		} else if err := pprof.StartCPUProfile(f); err != nil {
			fmt.Fprintf(os.Stderr, "cpuprofile: %v\n", err)
			_ = f.Close()
		} else {
			return func() { pprof.StopCPUProfile(); _ = f.Close() }
		}
	}
	return func() {}
}

func commandTimings(cmd *cobra.Command) *build.Timings {
	if flagBool(cmd, "timings") {
		return build.NewTimings()
	}
	return nil
}

func reportTimings(cmd *cobra.Command, c *build.Timings, stage string, start time.Time, err error) {
	c.Record("cli", stage, time.Since(start), err != nil)
	c.Report(func(format string, args ...any) { fmt.Fprintf(cmd.OutOrStdout(), format, args...) })
}

func runImagePipeline(sourceDir, outputDir string, registry *plugin.Registry) error {
	if registry == nil {
		return nil
	}
	return image.RunProcessors(outputDir, sourceDir, registry)
}

func flagStr(cmd *cobra.Command, name string) string { v, _ := cmd.Flags().GetString(name); return v }
func flagBool(cmd *cobra.Command, name string) bool  { v, _ := cmd.Flags().GetBool(name); return v }
func flagInt(cmd *cobra.Command, name string) int    { v, _ := cmd.Flags().GetInt(name); return v }

func fallback(v, def string) string {
	if v != "" {
		return v
	}
	return def
}

func resolvePath(base, p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(base, p)
}

func cmdCtx(cmd *cobra.Command) context.Context {
	if ctx := cmd.Context(); ctx != nil {
		return ctx
	}
	return context.Background()
}

func withRegistry(fn func(*config.Config, *plugin.Registry, []string) error) func(*cobra.Command, []string) error {
	return func(_ *cobra.Command, args []string) error {
		cfg, err := config.Load(sourceDir)
		if err != nil {
			return fmt.Errorf("load config: %w", err)
		}
		reg, err := newPluginRegistry(cfg, sourceDir, "")
		if err != nil {
			return fmt.Errorf("plugin registry: %w", err)
		}
		return fn(cfg, reg, args)
	}
}

func initThemeManager(cfg *config.Config, reg *plugin.Registry, errOut io.Writer) *theme.Manager {
	mgr := theme.NewManager(reg)
	if cfg.Theme != "" {
		if err := mgr.Activate(cfg.Theme); err != nil {
			fmt.Fprintf(errOut, "huan: theme activate %q: %v\n", cfg.Theme, err)
		}
	}
	return mgr
}

func findCapabilityPlugin[T any](cfg *config.Config, pluginDir, capName, role, articleRole string) (T, error) {
	var zero T
	reg, err := newPluginRegistry(cfg, sourceDir, "")
	if err != nil {
		return zero, fmt.Errorf("plugin registry: %w", err)
	}
	found := plugin.Find[T](reg)
	if len(found) == 0 {
		loadConfiguredPlugins(reg, fallback(pluginDir, plugin.DirFromSource(sourceDir)), sourceDir, cfg.Plugins)
		found = plugin.Find[T](reg)
	}
	if len(found) == 0 {
		if hint := diagnoseCapabilityGap(reg, capName); hint != "" {
			return zero, fmt.Errorf("no %s plugin available: %s", role, hint)
		}
		return zero, fmt.Errorf("no %s plugin available (declare %s plugin under huan.yaml plugins)", role, articleRole)
	}
	return found[0], nil
}

func executeSiteBuild(cfg *config.Config, opts build.Options, summary io.Writer, imgRegFn func() *plugin.Registry, imgErrPrefix string) error {
	if cfg.IsMultiLanguage() {
		res, err := build.BuildMultiSite(opts)
		if err != nil {
			return err
		}
		fmt.Fprintln(summary, build.SummarizeMultiSite(res))
	} else if _, err := build.BuildSite(opts); err != nil {
		return err
	}
	imgReg := imgRegFn()
	if err := opts.Timings.Measure("cli", "image processing", func() error {
		return runImagePipeline(opts.SourceDir, opts.OutputDir, imgReg)
	}); err != nil {
		if imgErrPrefix != "" {
			return fmt.Errorf("%s: %w", imgErrPrefix, err)
		}
		return err
	}
	return nil
}
