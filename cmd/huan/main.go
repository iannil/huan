package main

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"runtime/pprof"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/iannil/huan/internal/build"
	"github.com/iannil/huan/internal/config"
	"github.com/iannil/huan/internal/content"
	"github.com/iannil/huan/internal/daemon"
	"github.com/iannil/huan/internal/deploy"
	"github.com/iannil/huan/internal/i18n"
	"github.com/iannil/huan/internal/image"
	"github.com/iannil/huan/internal/observability"
	"github.com/iannil/huan/internal/plugin"
	"github.com/iannil/huan/internal/release"
	"github.com/iannil/huan/internal/theme"
	"github.com/iannil/huan/internal/version"
	pkgplugin "github.com/iannil/huan/pkg/plugin"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

var (
	sourceDir         string
	sensitiveKeyParts = []string{"token", "secret", "password", "passwd", "apikey", "api_key", "accesskey", "access_key", "privatekey", "private_key", "credential"}
	partNumberRE      = regexp.MustCompile(`\d+`)
	replaceRE         = regexp.MustCompile(`{{\s*replace\s+(\S+)\s+"([^"]*)"\s+"([^"]*)"\s*\|\s*title\s*}}`)
	imageExts         = map[string]bool{".jpg": true, ".jpeg": true, ".png": true, ".gif": true, ".webp": true, ".avif": true, ".bmp": true, ".svg": true}
	rootCmd           = &cobra.Command{Use: "huan", Short: "A static site generator", Long: "huan is a static site generator written in Go for file-based content publishing."}
	daemonCmd         = newCmd("daemon", "Start the production content server", nil, func(cmd *cobra.Command, _ []string) error {
		fmt.Println("huan daemon: starting (v0.6.0) ...")
		var (
			cfg *config.Config
			reg *plugin.Registry
			err error
		)
		disablePlugin := flagBool(cmd, "disable-plugin")
		step(&err, "daemon: load config", func() (e error) { cfg, e = config.Load(sourceDir); return })
		step(&err, "daemon: register compiled plugins", func() (e error) {
			if !disablePlugin {
				reg, e = newPluginRegistry(cfg, sourceDir, flagStr(cmd, "plugin-dir"))
			}
			return
		})
		step(&err, "", func() error {
			return daemon.Run(daemon.Options{
				SourceDir: sourceDir, ConfigPath: flagStr(cmd, "config"), Port: flagStr(cmd, "port"), Bind: flagStr(cmd, "bind"),
				TLSCert: flagStr(cmd, "tls-cert"), TLSKey: flagStr(cmd, "tls-key"), Systemd: flagBool(cmd, "systemd"),
				BuildDrafts: flagBool(cmd, "buildDrafts"), PluginDir: flagStr(cmd, "plugin-dir"), DisablePlugin: disablePlugin,
				PluginRegistry: reg, ThemeManager: initThemeManager(cfg, reg, cmd.ErrOrStderr()),
			})
		})
		return err
	})
)

type flagSpec struct {
	name, short, usage string
	def                any
}

func addFlags(cmd *cobra.Command, fs ...flagSpec) {
	fl := cmd.Flags()
	for _, f := range fs {
		switch v := f.def.(type) {
		case string:
			fl.StringP(f.name, f.short, v, f.usage)
		case bool:
			fl.BoolP(f.name, f.short, v, f.usage)
		case int:
			fl.Int(f.name, v, f.usage)
		case time.Duration:
			fl.Duration(f.name, v, f.usage)
		}
	}
}
func step(err *error, msg string, fn func() error) {
	if *err == nil {
		if e := fn(); e != nil {
			*err = e
			if msg != "" {
				*err = fmt.Errorf("%s: %w", msg, e)
			}
		}
	}
}
func init() {
	rootCmd.PersistentFlags().StringVarP(&sourceDir, "source", "s", ".", "source directory containing huan.yaml and content/")
	rootCmd.AddCommand(devCmd, daemonCmd)
	addFlags(daemonCmd,
		flagSpec{"port", "", "HTTP listen port", "8080"}, flagSpec{"bind", "", "interface to bind", "0.0.0.0"},
		flagSpec{"config", "", "daemon config file path (daemon.yaml)", ""}, flagSpec{"tls-cert", "", "TLS certificate path", ""},
		flagSpec{"tls-key", "", "TLS private key path", ""}, flagSpec{"plugin-dir", "", "plugin directory (default: <sourceDir>/plugins)", ""},
		flagSpec{"systemd", "", "enable systemd notify integration", false}, flagSpec{"buildDrafts", "D", "include draft content", false},
		flagSpec{"disable-plugin", "", "disable plugin loading", false},
	)
}
func main() {
	serveCmd := &cobra.Command{Use: "serve", Short: "DEPRECATED: use 'huan dev' instead", Hidden: true, Deprecated: "use 'huan dev' instead", RunE: runDev}
	serveCmd.Flags().AddFlagSet(devCmd.Flags())
	rootCmd.AddCommand(newBuildCmd(), serveCmd, newDeployCmd(), newPluginCmd(), newReleaseCmd(), newVersionCmd(), newEnvCmd(), newConfigCmd(), newListCmd(), newNewCmd(), newSyncCmd(), newTocCmd(), newExportCmd(), newThemeCmd())
	if err := rootCmd.Execute(); err != nil {
		os.Exit(1)
	}
}

func newCmd(use, short string, args cobra.PositionalArgs, run func(*cobra.Command, []string) error, subs ...*cobra.Command) *cobra.Command {
	c := &cobra.Command{Use: use, Short: short, Args: args, RunE: run}
	c.AddCommand(subs...)
	return c
}
func flagStr(cmd *cobra.Command, name string) string { v, _ := cmd.Flags().GetString(name); return v }
func flagBool(cmd *cobra.Command, name string) bool  { v, _ := cmd.Flags().GetBool(name); return v }
func flagInt(cmd *cobra.Command, name string) int    { v, _ := cmd.Flags().GetInt(name); return v }
func fallback(v, def string) string                  { return map[bool]string{false: def, true: v}[v != ""] }
func resolvePath(base, p string) string {
	return map[bool]string{false: filepath.Join(base, p), true: p}[filepath.IsAbs(p)]
}
func normalizeExportLevel(level string) string {
	return map[bool]string{false: level, true: "volumes"}[level == "seasons"]
}
func newLocalPluginLoader() *plugin.Loader {
	return plugin.NewLoader(fallback(os.Getenv("HUAN_PLUGIN_DIR"), "plugins"))
}
func cmdCtx(cmd *cobra.Command) context.Context {
	if ctx := cmd.Context(); ctx != nil {
		return ctx
	}
	return context.Background()
}
func withRegistry(fn func(*config.Config, *plugin.Registry, []string) error) func(*cobra.Command, []string) error {
	return func(_ *cobra.Command, args []string) (err error) {
		var cfg *config.Config
		var reg *plugin.Registry
		step(&err, "load config", func() (e error) { cfg, e = config.Load(sourceDir); return })
		step(&err, "plugin registry", func() (e error) { reg, e = newPluginRegistry(cfg, sourceDir, ""); return })
		step(&err, "", func() error { return fn(cfg, reg, args) })
		return err
	}
}
func initThemeManager(cfg *config.Config, reg *plugin.Registry, errOut io.Writer) *theme.Manager {
	if reg == nil {
		return nil
	}
	mgr := theme.NewManager(reg)
	if cfg.Theme != "" {
		if err := mgr.Activate(cfg.Theme); err != nil {
			fmt.Fprintf(errOut, "huan: theme activate %q: %v\n", cfg.Theme, err)
		}
	}
	return mgr
}
func findCapabilityPlugin[T any](cfg *config.Config, pluginDir, capName, role, articleRole string) (zero T, err error) {
	reg, err := newPluginRegistry(cfg, sourceDir, pluginDir)
	if err != nil {
		return zero, fmt.Errorf("plugin registry: %w", err)
	}
	found := plugin.Find[T](reg)
	if len(found) == 0 {
		loadConfiguredPlugins(reg, fallback(pluginDir, plugin.DirFromSource(sourceDir)), sourceDir, cfg.Plugins)
		found = plugin.Find[T](reg)
	}
	if len(found) > 0 {
		return found[0], nil
	}
	if hint := diagnoseCapabilityGap(reg, capName); hint != "" {
		return zero, fmt.Errorf("no %s plugin available: %s", role, hint)
	}
	return zero, fmt.Errorf("no %s plugin available (declare %s plugin under huan.yaml plugins)", role, articleRole)
}
func executeSiteBuild(cfg *config.Config, opts build.Options, summary io.Writer, imgRegFn func() *plugin.Registry, imgErrPrefix string) (err error) {
	if cfg.IsMultiLanguage() {
		res, e := build.BuildMultiSite(opts)
		if e != nil {
			return e
		}
		fmt.Fprintln(summary, build.SummarizeMultiSite(res))
	} else if _, err = build.BuildSite(opts); err != nil {
		return err
	}
	imgReg := imgRegFn()
	step(&err, imgErrPrefix, func() error {
		return opts.Timings.Measure("cli", "image processing", func() error { return runImagePipeline(opts.SourceDir, opts.OutputDir, imgReg) })
	})
	return err
}
func startCPUProfile() func() {
	if p := os.Getenv("HUAN_CPUPROFILE"); p != "" {
		if f, err := os.Create(p); err != nil {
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

func newVersionCmd() *cobra.Command {
	return newCmd("version", "Display version", nil, func(*cobra.Command, []string) error { fmt.Printf("huan %s\n", version.StringWithVCS()); return nil })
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
	return newCmd("config", "Display project configuration", nil, func(*cobra.Command, []string) (err error) {
		var cfg *config.Config
		var out []byte
		step(&err, "", func() (e error) { cfg, e = config.Load(sourceDir); return })
		step(&err, "marshal config", func() (e error) { out, e = yaml.Marshal(cfg); return })
		if err == nil {
			fmt.Print(string(out))
		}
		return err
	})
}
func newDeployCmd() *cobra.Command {
	cf := newCmd("cloudflare [target]", "Deploy via Cloudflare (Pages in PR1; R2 in PR2; Worker in PR3)", cobra.MaximumNArgs(1), func(cmd *cobra.Command, args []string) (err error) {
		var cfg *config.Config
		var deployer deploy.Deployer
		var outDir string
		target := "pages"
		if len(args) > 0 {
			target = args[0]
		}
		step(&err, "load config", func() (e error) { cfg, e = config.Load(sourceDir); return })
		step(&err, "build", func() error {
			outDir = filepath.Join(sourceDir, cfg.PublishDir)
			if !flagBool(cmd, "build") {
				return nil
			}
			_, e := build.BuildSite(build.Options{SourceDir: sourceDir, OutputDir: outDir})
			return e
		})
		step(&err, "", func() (e error) {
			deployer, e = findCapabilityPlugin[deploy.Deployer](cfg, flagStr(cmd, "plugin-dir"), "deploy.Deployer", "deployer", "a deployer")
			return
		})
		if err != nil {
			return err
		}
		conc := flagInt(cmd, "concurrency")
		if conc <= 0 {
			conc = min(runtime.GOMAXPROCS(0), 8)
		}
		r, err := deployer.Deploy(context.Background(), deploy.Options{
			SourceDir: sourceDir, OutputDir: outDir, Targets: []string{target}, DryRun: flagBool(cmd, "dry-run"), Concurrency: conc,
			Pages: &deploy.PagesOptions{Branch: flagStr(cmd, "branch"), CommitSHA: flagStr(cmd, "commit-sha"), CommitMessage: flagStr(cmd, "commit-message")},
			R2:    &deploy.R2Options{Prune: flagBool(cmd, "prune")},
		})
		if r != nil {
			fmt.Printf("deploy target=%s trace_id=%s\n  attempted=%d succeeded=%d skipped=%d failed=%d duration_ms=%d\n", r.Target, r.TraceID, r.Attempted, r.Succeeded, r.Skipped, r.Failed, r.DurationMs)
			if len(r.Failures) > 0 {
				fmt.Printf("  failures (%d):\n", len(r.Failures))
				for _, f := range r.Failures {
					fmt.Printf("    %s [%s]: %s\n", f.Path, f.Stage, f.Error)
				}
			}
		}
		return err
	})
	addFlags(cf,
		flagSpec{"build", "", "build the site before deploying", false}, flagSpec{"dry-run", "", "compute manifests but do not perform network calls", false},
		flagSpec{"prune", "", "(r2 only) delete remote objects under your configured to: prefixes that are not in local sync set", false},
		flagSpec{"branch", "", "override yaml pages.branch (use 'preview' for CF Pages preview deployment)", ""},
		flagSpec{"commit-sha", "", "commit SHA to attach to the deployment (default: git HEAD)", ""},
		flagSpec{"commit-message", "", "commit message to attach (default: git log -1)", ""},
		flagSpec{"plugin-dir", "", "directory containing .so plugin files (default: <source>/plugins)", ""},
		flagSpec{"concurrency", "", "max CPU-bound goroutines for hashing/base64 (0 = min(GOMAXPROCS, 8))", 0},
	)
	return newCmd("deploy", "Deploy the site to a remote target", nil, nil, cf)
}
func newReleaseCmd() *cobra.Command {
	cmd := newCmd("release", "Cross-compile huan and package release artifacts", nil, func(cmd *cobra.Command, _ []string) (err error) {
		var targets []release.Target
		ver := version.String()
		step(&err, "--targets", func() (e error) { targets, e = parseTargetsFlag(flagStr(cmd, "targets")); return })
		step(&err, "VERSION file", func() error { return release.ValidateVersion(ver) })
		if err != nil {
			return err
		}
		traceID := observability.NewTraceID()
		logger := observability.NewLogger(traceID)
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		r, err := release.Release(ctx, release.Options{
			Version: ver, OutDir: fallback(flagStr(cmd, "out-dir"), filepath.Join(sourceDir, "release", ver)),
			Targets: targets, SourceDir: sourceDir, DryRun: flagBool(cmd, "dry-run"), TraceID: traceID,
		}, &release.GoBuildBuilder{SourceDir: sourceDir, Logger: logger}, logger)
		if r != nil {
			status := map[bool]string{false: map[bool]string{false: "ok", true: "partial"}[len(r.Failures) > 0], true: "dry-run"}[r.DryRun]
			fmt.Printf("release version=%s trace_id=%s status=%s\n  artifacts=%d failures=%d duration_ms=%d\n", r.Version, r.TraceID, status, len(r.Artifacts), len(r.Failures), r.DurationMs)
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
	addFlags(cmd, flagSpec{"targets", "", "comma-separated GOOS/GOARCH list, 'all' for the 5 standard targets, or 'current' for the host platform", "all"},
		flagSpec{"out-dir", "", "override the output directory (default: <sourceDir>/release/<version>/)", ""},
		flagSpec{"dry-run", "", "build into a temp dir, write nothing to /release/, delete temp at the end", false})
	return cmd
}
func parseTargetsFlag(flag string) (out []release.Target, err error) {
	switch flag {
	case "all":
		return release.StandardTargets, nil
	case "current":
		return []release.Target{release.HostTarget()}, nil
	case "":
		return nil, fmt.Errorf("empty targets flag")
	}
	for _, p := range strings.Split(flag, ",") {
		if p = strings.TrimSpace(p); p == "" {
			continue
		}
		if goos, arch, ok := strings.Cut(p, "/"); !ok || goos == "" || arch == "" {
			return nil, fmt.Errorf("invalid target %q (expected os/arch like darwin/arm64)", p)
		} else {
			out = append(out, release.Target{OS: goos, Arch: arch})
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no targets parsed from %q", flag)
	}
	return out, nil
}

// --- plugins & themes ---

func newPluginRegistry(cfg *config.Config, sourceDir, pluginDirOverride string) (*plugin.Registry, error) {
	reg, err := plugin.NewRegistryFromConfig(cfg, sourceDir, pluginDirOverride)
	if err != nil {
		return nil, err
	}
	plugin.PrintConfigWarnings(os.Stderr, reg.ConfigWarnings)
	plugin.PrintWarnings(os.Stderr, reg.Warnings)
	return reg, nil
}
func loadConfiguredPlugins(registry *plugin.Registry, pluginDir, sourceDir string, plugins map[string]config.PluginConfig) {
	loader := plugin.NewLoader(pluginDir)
	for name, pc := range plugins {
		if _, exists := registry.Get(name); exists {
			continue
		}
		if soPath := loader.Resolve(plugin.SoFileName(name)); soPath != "" {
			cfgMap := maps.Clone(pc.Config)
			if cfgMap == nil {
				cfgMap = map[string]any{}
			}
			cfgMap["_project_root"] = sourceDir
			if p, err := loader.LoadPlugin(soPath, cfgMap); err == nil {
				if _, exists := registry.Get(p.Name()); !exists {
					_ = registry.Register(p)
				}
			}
		}
	}
}
func diagnoseCapabilityGap(registry *plugin.Registry, capability string) string {
	plugins := registry.All()
	if len(plugins) == 0 {
		return ""
	}
	parts := make([]string, len(plugins))
	for i, p := range plugins {
		parts[i] = fmt.Sprintf("%s[%s]", p.Name(), fallback(strings.Join(capabilityLabels(p), ","), "none"))
	}
	return fmt.Sprintf("%d plugin(s) loaded, none satisfy %s: %s; a plugin that should provide it but shows [none] indicates a .so/host contract mismatch — rebuild plugins against current pkg/ contracts (scripts/build-plugins.sh && cp release/plugins/*.so \"$HUAN_HOME\")",
		len(plugins), capability, strings.Join(parts, ", "))
}
func capabilityLabels(p plugin.Plugin) (labels []string) {
	for _, c := range []struct {
		ok    bool
		label string
	}{
		{func() bool { _, ok := p.(deploy.Deployer); return ok }(), "deploy"},
		{func() bool { _, ok := p.(image.ImageProcessor); return ok }(), "image"},
		{func() bool { _, ok := p.(theme.ThemePlugin); return ok }(), "theme"},
		{func() bool { _, a := p.(build.Hook); _, b := p.(plugin.PostBuildHook); return a || b }(), "hook"},
	} {
		if c.ok {
			labels = append(labels, c.label)
		}
	}
	return labels
}
func newPluginCmd() *cobra.Command {
	return newCmd("plugin", "Manage plugins", nil, nil, newPluginListCmd(), newPluginInfoCmd(), newPluginLoadCmd(), newPluginUnloadCmd(), newPluginReloadCmd())
}
func newPluginListCmd() *cobra.Command {
	var showAll bool
	cmd := newCmd("list", "List all configured plugins", nil, withRegistry(func(_ *config.Config, reg *plugin.Registry, _ []string) error {
		if names := reg.SortedNames(); len(names) == 0 {
			fmt.Println("No plugins configured. Add a plugin under plugins: in huan.yaml.")
		} else {
			fmt.Printf("%-20s %-25s %s\n", "NAME", "CAPABILITIES", "STATUS")
			for _, name := range names {
				p, _ := reg.Get(name)
				fmt.Printf("%-20s %-25s %s\n", name, fallback(strings.Join(capabilityLabels(p), ","), "-"), "configured")
			}
		}
		if showAll {
			if err := listRuntimePlugins(); err != nil {
				fmt.Printf("(runtime plugins: %v)\n", err)
			}
		}
		return nil
	}))
	cmd.Flags().BoolVarP(&showAll, "all", "a", false, "also list runtime-loaded plugins from daemon")
	return cmd
}
func newPluginInfoCmd() *cobra.Command {
	var showSecrets bool
	cmd := newCmd("info <name>", "Show detailed info for a plugin", cobra.ExactArgs(1), withRegistry(func(cfg *config.Config, reg *plugin.Registry, args []string) error {
		p, ok := reg.Get(args[0])
		if !ok {
			return fmt.Errorf("plugin %q not configured", args[0])
		}
		printPluginInfo(p, cfg.Plugins[args[0]].Config, showSecrets)
		return nil
	}))
	cmd.Flags().BoolVar(&showSecrets, "show-secrets", false, "show sensitive field values (default: mask as ***)")
	return cmd
}
func newPluginLoadCmd() *cobra.Command {
	return newCmd("load <path>", "Load a .so plugin at runtime", cobra.ExactArgs(1), func(_ *cobra.Command, args []string) error {
		if callPluginAdminAPI("POST", "/admin/api/plugins/load", map[string]string{"path": args[0]}) == nil {
			return nil
		}
		fmt.Printf("plugin: loading %s (local mode)...\n", args[0])
		p, err := newLocalPluginLoader().LoadPlugin(args[0], nil)
		if err != nil {
			return fmt.Errorf("load plugin: %w", err)
		}
		fmt.Printf("plugin: loaded %q (name: %s)\n", args[0], p.Name())
		return nil
	})
}
func newPluginUnloadCmd() *cobra.Command {
	return newCmd("unload <name>", "Unload a loaded plugin at runtime", cobra.ExactArgs(1), func(_ *cobra.Command, args []string) error {
		if callPluginAdminAPI("POST", "/admin/api/plugins/unload", map[string]string{"name": args[0]}) == nil {
			return nil
		}
		return fmt.Errorf("plugin %q: not loaded or daemon not running", args[0])
	})
}
func newPluginReloadCmd() *cobra.Command {
	return newCmd("reload <name> <path>", "Hot-reload a loaded plugin with a new .so file", cobra.ExactArgs(2), func(_ *cobra.Command, args []string) error {
		if callPluginAdminAPI("POST", "/admin/api/plugins/reload", map[string]string{"name": args[0], "path": args[1]}) == nil {
			return nil
		}
		return fmt.Errorf("plugin %q: reload failed or daemon not running", args[0])
	})
}
func printPluginInfo(p plugin.Plugin, rawConfig map[string]any, showSecrets bool) {
	fmt.Printf("name: %s\ncapabilities: %s\nconfig:\n", p.Name(), fallback(strings.Join(capabilityLabels(p), ", "), "-"))
	cfg := rawConfig
	if !showSecrets {
		cfg = maskSensitive(rawConfig)
	}
	out, err := yaml.Marshal(cfg)
	if err != nil {
		fmt.Printf("  <error rendering config: %v>\n", err)
		return
	}
	for _, line := range strings.Split(string(out), "\n") {
		if line != "" {
			fmt.Printf("  %s\n", line)
		}
	}
	if !showSecrets {
		fmt.Println("\n(use --show-secrets to reveal masked values)")
	}
}
func maskSensitive(raw map[string]any) map[string]any {
	if raw == nil {
		return nil
	}
	return maskSensitiveValue(raw).(map[string]any)
}
func maskSensitiveValue(v any) any {
	switch val := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(val))
		for k, sub := range val {
			lower := strings.ToLower(k)
			if s, ok := sub.(string); ok && s != "" && slices.ContainsFunc(sensitiveKeyParts, func(sub string) bool { return strings.Contains(lower, sub) }) {
				out[k] = "***"
			} else {
				out[k] = maskSensitiveValue(sub)
			}
		}
		return out
	case []any:
		out := make([]any, len(val))
		for i, sub := range val {
			out[i] = maskSensitiveValue(sub)
		}
		return out
	}
	return v
}
func adminAPIRequest(method, endpoint string, body any) (*http.Response, error) {
	token := os.Getenv("HUAN_ADMIN_TOKEN")
	if token == "" {
		return nil, fmt.Errorf("HUAN_ADMIN_TOKEN not set")
	}
	var reqBody io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("marshal request: %w", err)
		}
		reqBody = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, "http://127.0.0.1:8080"+endpoint, reqBody)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Huan-Admin-Token", token)
	return (&http.Client{Timeout: 10 * time.Second}).Do(req)
}
func callPluginAdminAPI(method, endpoint string, body any) error {
	resp, err := adminAPIRequest(method, endpoint, body)
	if err != nil {
		return fmt.Errorf("admin API request failed (is daemon running?): %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		respBody, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("admin API: %s", string(respBody))
	}
	return nil
}
func listRuntimePlugins() error {
	resp, err := adminAPIRequest("GET", "/admin/api/plugins", nil)
	if err != nil {
		return fmt.Errorf("admin API request failed: %w", err)
	}
	defer resp.Body.Close()
	var result map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	if plugins, _ := result["plugins"].([]any); len(plugins) == 0 {
		fmt.Println("\nNo runtime-loaded plugins.")
	} else {
		fmt.Println("\nRuntime plugins:")
		for _, p := range plugins {
			if info, ok := p.(map[string]any); ok {
				fmt.Printf("  - %s (source: %s, status: %s)\n", info["name"], info["source"], info["status"])
			}
		}
	}
	return nil
}
func newThemeCmd() *cobra.Command {
	return newCmd("theme", "Manage themes", nil, nil,
		newCmd("activate <name>", "Activate a theme plugin", cobra.ExactArgs(1), withRegistry(func(_ *config.Config, reg *plugin.Registry, args []string) error {
			err := theme.NewManager(reg).Activate(args[0])
			if err == nil {
				fmt.Printf("Theme %q activated\n", args[0])
			}
			return err
		})),
		newCmd("deactivate", "Deactivate the current theme", nil, withRegistry(func(_ *config.Config, reg *plugin.Registry, _ []string) error {
			theme.NewManager(reg).Deactivate()
			fmt.Println("Theme deactivated")
			return nil
		})),
		newCmd("list", "List all available theme plugins", nil, withRegistry(func(_ *config.Config, reg *plugin.Registry, _ []string) error {
			mgr := theme.NewManager(reg)
			if available := mgr.ListAvailable(); len(available) == 0 {
				fmt.Println("No theme plugins available.")
			} else {
				fmt.Printf("%-20s %-10s %-15s %s\n", "NAME", "VERSION", "AUTHOR", "STATUS")
				for _, tp := range available {
					info := theme.DecodeInfo(tp.Info())
					fmt.Printf("%-20s %-10s %-15s %s\n", info.Name, info.Version, info.Author, map[bool]string{false: "AVAILABLE", true: "ACTIVE"}[mgr.ActiveName() == info.Name])
				}
			}
			return nil
		})),
		newCmd("info <name>", "Show detailed info for a theme plugin", cobra.ExactArgs(1), withRegistry(func(_ *config.Config, reg *plugin.Registry, args []string) error {
			p, ok := reg.Get(args[0])
			if !ok {
				return fmt.Errorf("theme %q not found", args[0])
			}
			tp, ok := p.(theme.ThemePlugin)
			if !ok {
				return fmt.Errorf("plugin %q is not a theme", args[0])
			}
			info := theme.DecodeInfo(tp.Info())
			fmt.Printf("Name:        %s\nVersion:     %s\nAuthor:      %s\nDescription: %s\nMin Huan:    %s\nTemplates:   %d\nFuncs:       %d\n",
				info.Name, info.Version, info.Author, info.Description, info.MinHuanVer, len(tp.Templates()), len(tp.FuncMap()))
			return nil
		})),
	)
}

// --- content commands: toc, export, list, new, sync ---

func listMarkdownFiles(dir string) (names []string, err error) {
	entries, err := os.ReadDir(dir)
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".md") && e.Name() != "_index.md" {
			names = append(names, e.Name())
		}
	}
	return names, err
}
func extractTitle(mdPath, fallbackTitle string) string {
	if data, err := os.ReadFile(mdPath); err == nil {
		if fm, _, err := content.ParseFrontmatter(data); err == nil {
			if t, ok := fm["title"].(string); ok && t != "" {
				return t
			}
		}
	}
	return fallbackTitle
}
func newTocCmd() *cobra.Command {
	return newCmd("toc", "Generate table-of-contents markdown for books/practices/products", cobra.NoArgs, func(*cobra.Command, []string) (err error) {
		var cfg *config.Config
		var outDir string
		step(&err, "", func() (e error) { cfg, e = config.Load(sourceDir); return })
		step(&err, "create toc dir", func() error {
			outDir = resolvePath(sourceDir, fallback(cfg.TocDir, "toc"))
			return os.MkdirAll(outDir, 0o755)
		})
		for _, kind := range []string{"books", "practices", "products"} {
			step(&err, "", func() error {
				md, e := generateToc(sourceDir, kind)
				if e == nil {
					p := filepath.Join(outDir, kind+"-toc.md")
					if e = os.WriteFile(p, []byte(md), 0o644); e == nil {
						fmt.Printf("  ✓ %s\n", p)
					}
				}
				return e
			})
		}
		return err
	})
}
func generateToc(srcDir, kind string) (string, error) {
	var sb strings.Builder
	if kind == "products" {
		dir := filepath.Join(srcDir, "content", "products")
		names, err := listMarkdownFiles(dir)
		if err != nil {
			return "# 产品目录\n\n*未找到产品数据*\n", nil
		}
		sort.Strings(names)
		sb.WriteString("# 产品目录\n\n")
		for _, n := range names {
			fmt.Fprintf(&sb, "- %s\n", extractTitle(filepath.Join(dir, n), strings.TrimSuffix(n, ".md")))
		}
		return sb.String(), nil
	}
	yamlPath := filepath.Join(srcDir, "data", kind+".yaml")
	data, err := os.ReadFile(yamlPath)
	if err != nil {
		return fmt.Sprintf("# %s目录\n\n*未找到%s数据*\n", kind, kind), nil
	}
	type item struct {
		Slug  string `yaml:"slug"`
		Title string `yaml:"title"`
	}
	var c struct {
		Collection []struct {
			Volume    string `yaml:"volume"`
			Season    string `yaml:"season"`
			Books     []item `yaml:"books"`
			Practices []item `yaml:"practices"`
		} `yaml:"collection"`
		PartTitles map[string]map[string]string `yaml:"part_titles"`
	}
	if err := yaml.Unmarshal(data, &c); err != nil {
		return "", fmt.Errorf("parse %s: %w", yamlPath, err)
	}
	fmt.Fprintf(&sb, "# %s\n\n", map[bool]string{false: "书籍目录", true: "实践目录"}[kind == "practices"])
	dirPrefix := map[bool]string{false: "volume", true: "season"}[kind == "practices"]
	for i, vol := range c.Collection {
		volDir, entries := filepath.Join(srcDir, "content", kind, fmt.Sprintf("%s-%d", dirPrefix, i+1)), vol.Books
		if kind == "practices" {
			entries = vol.Practices
		}
		fmt.Fprintf(&sb, "## %s\n\n", fallback(vol.Volume, vol.Season))
		for _, e := range entries {
			fmt.Fprintf(&sb, "### %s\n\n", e.Title)
			if entryDir := filepath.Join(volDir, e.Slug); func() bool { _, err := os.Stat(entryDir); return os.IsNotExist(err) }() {
				sb.WriteString("*内容待添加*\n\n")
			} else {
				writeBookToc(&sb, entryDir, e.Slug, c.PartTitles)
			}
		}
	}
	return strings.TrimSuffix(sb.String(), "\n"), nil
}
func writeBookToc(sb *strings.Builder, entryDir, slug string, partTitles map[string]map[string]string) {
	items, err := os.ReadDir(entryDir)
	if err != nil {
		return
	}
	var intros, outros, partDirs []string
	for _, item := range items {
		name := item.Name()
		if item.IsDir() && strings.HasPrefix(name, "part-") {
			partDirs = append(partDirs, name)
		} else if !item.IsDir() && strings.HasSuffix(name, ".md") && name != "_index.md" {
			switch base := strings.TrimSuffix(name, ".md"); base {
			case "introduction":
				intros = append(intros, extractTitle(filepath.Join(entryDir, name), base))
			case "epilogue", "appendix":
				outros = append(outros, extractTitle(filepath.Join(entryDir, name), base))
			}
		}
	}
	sort.Strings(partDirs)
	for _, t := range intros {
		fmt.Fprintf(sb, "- %s\n", t)
	}
	if len(intros) > 0 {
		sb.WriteString("\n")
	}
	rank := map[string]int{"introduction": -1, "epilogue": 1, "appendix": 1}
	for _, partDir := range partDirs {
		partPath := filepath.Join(entryDir, partDir)
		files, _ := listMarkdownFiles(partPath)
		if len(files) == 0 {
			continue
		}
		sort.SliceStable(files, func(i, j int) bool {
			a, b := strings.TrimSuffix(files[i], ".md"), strings.TrimSuffix(files[j], ".md")
			if rank[a] != rank[b] {
				return rank[a] < rank[b]
			}
			na, _ := strconv.Atoi(partNumberRE.FindString(a))
			nb, _ := strconv.Atoi(partNumberRE.FindString(b))
			if na != nb {
				return na < nb
			}
			return a < b
		})
		fmt.Fprintf(sb, "#### %s\n\n", fallback(partTitles[slug][partDir], partDir))
		for _, fn := range files {
			fmt.Fprintf(sb, "- %s\n", extractTitle(filepath.Join(partPath, fn), strings.TrimSuffix(fn, ".md")))
		}
		sb.WriteString("\n")
	}
	for _, t := range outros {
		fmt.Fprintf(sb, "- %s\n", t)
	}
	sb.WriteString("\n")
}
func newExportCmd() *cobra.Command {
	csvCmd := newCmd("csv", "Export content/posts/*.md to a CSV archive", cobra.NoArgs, runExport)
	cmd := newCmd("export", "Export content (default: posts CSV archive; 'ebook' for ebook formats)", cobra.NoArgs, runExport, csvCmd, newExportEbookCmd())
	for _, c := range []*cobra.Command{cmd, csvCmd} {
		addFlags(c, flagSpec{"output-dir", "", "CSV output directory (relative to source, or absolute); defaults to csvOutputDir in huan.yaml", "archive"},
			flagSpec{"filename-prefix", "", "literal CSV filename prefix (non-empty, without path separators)", "posts-"})
	}
	return cmd
}
func newExportEbookCmd() *cobra.Command {
	cmd := newCmd("ebook", "Export books/practices to ebook formats (epub/pdf/docx) via an exporter plugin", cobra.NoArgs, func(cmd *cobra.Command, _ []string) (err error) {
		var cfg *config.Config
		var exporter pkgplugin.Exporter
		var res pkgplugin.ExportResult
		step(&err, "load config", func() (e error) { cfg, e = config.Load(sourceDir); return })
		step(&err, "", func() (e error) {
			exporter, e = findCapabilityPlugin[pkgplugin.Exporter](cfg, flagStr(cmd, "plugin-dir"), "plugin.Exporter", "exporter", "an exporter")
			return
		})
		step(&err, "", func() (e error) {
			res, e = exporter.Export(cmdCtx(cmd), pkgplugin.ExportRequest{
				SourceDir: sourceDir, Type: flagStr(cmd, "type"), Format: flagStr(cmd, "format"), Level: normalizeExportLevel(flagStr(cmd, "level")),
				Slug: flagStr(cmd, "slug"), Volume: flagInt(cmd, "volume"), Force: flagBool(cmd, "force"), Jobs: flagInt(cmd, "jobs"),
			})
			return
		})
		if err != nil {
			return err
		}
		fmt.Printf("export ebook: %d ok, %d failed, %d skipped, %d warnings\n", len(res.Succeeded), len(res.Failed), len(res.Skipped), len(res.Warnings))
		for _, f := range res.Failed {
			fmt.Printf("  failed: %s: %s\n", f.Item.Path, f.Err)
		}
		for _, w := range res.Warnings {
			fmt.Printf("  warning: %s\n", w)
		}
		if len(res.Failed) > 0 {
			return fmt.Errorf("%d item(s) failed", len(res.Failed))
		}
		return nil
	})
	addFlags(cmd,
		flagSpec{"type", "", "content type filter: books, practices, all", "all"}, flagSpec{"format", "", "output format filter: epub, pdf, docx, all", "all"},
		flagSpec{"level", "", "granularity filter: individual, volumes (alias: seasons), complete, all", "all"}, flagSpec{"slug", "", "restrict to a single book/practice slug", ""},
		flagSpec{"plugin-dir", "", "directory containing .so plugin files (default: <source>/plugins)", ""},
		flagSpec{"volume", "", "restrict to one volume/season number, 1-based (0 = all)", 0}, flagSpec{"jobs", "", "parallelism for per-book generation (0 = NumCPU-1)", 0},
		flagSpec{"force", "", "regenerate even when the manifest hash matches", false},
	)
	return cmd
}
func runExport(cmd *cobra.Command, _ []string) (err error) {
	prefix := flagStr(cmd, "filename-prefix")
	if strings.TrimSpace(prefix) == "" || strings.ContainsAny(prefix, "/\\\x00") {
		return fmt.Errorf("filename-prefix must be non-empty and contain no path separators or NUL")
	}
	postsDir, outputDir := filepath.Join(sourceDir, "content", "posts"), flagStr(cmd, "output-dir")
	if !cmd.Flags().Changed("output-dir") {
		if cfg, e := config.Load(sourceDir); e == nil {
			outputDir = fallback(strings.TrimSpace(cfg.CsvOutputDir), outputDir)
		}
	}
	outputDir = resolvePath(sourceDir, outputDir)
	if _, e := os.Stat(postsDir); os.IsNotExist(e) {
		return fmt.Errorf("posts directory does not exist: %s", postsDir)
	}
	var rows [][]string
	step(&err, "create output dir", func() error { return os.MkdirAll(outputDir, 0o755) })
	step(&err, "", func() error {
		return filepath.Walk(postsDir, func(p string, info os.FileInfo, wErr error) error {
			if wErr != nil || info.IsDir() || !strings.HasSuffix(p, ".md") {
				return wErr
			}
			data, e := os.ReadFile(p)
			if e != nil {
				return e
			}
			fm, body, e := content.ParseFrontmatter(data)
			if e != nil {
				return nil
			}
			date, _ := fm["date"].(string)
			if t, ok := fm["date"].(time.Time); date == "" && ok {
				date = t.Format(time.RFC3339)
			}
			for _, old := range []string{"\n", "\r", "> ", "*", "<!--more-->"} {
				body = strings.ReplaceAll(body, old, "")
			}
			if body = strings.TrimSpace(body); date != "" && body != "" {
				rows = append(rows, []string{date, body})
			}
			return nil
		})
	})
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		fmt.Println("export: no eligible posts found")
		return nil
	}
	coll := i18n.BuildCollator("zh-cn")
	sort.SliceStable(rows, func(i, j int) bool {
		return coll.CompareString(rows[i][0]+","+rows[i][1], rows[j][0]+","+rows[j][1]) > 0
	})
	csvName := prefix + time.Now().Format("20060102") + ".csv"
	csvPath := filepath.Join(outputDir, csvName)
	var buf bytes.Buffer
	buf.Write([]byte{0xEF, 0xBB, 0xBF})
	_ = csv.NewWriter(&buf).WriteAll(rows)
	if err = os.WriteFile(csvPath, buf.Bytes(), 0o644); err != nil {
		return err
	}
	pattern, removed := regexp.MustCompile(`^`+regexp.QuoteMeta(prefix)+`[0-9]{8}\.csv$`), 0
	if entries, e := os.ReadDir(outputDir); e == nil {
		for _, e := range entries {
			if e.Name() != csvName && pattern.MatchString(e.Name()) {
				if info, ie := e.Info(); ie == nil && info.Mode().IsRegular() && os.Remove(filepath.Join(outputDir, e.Name())) == nil {
					removed++
				}
			}
		}
	}
	fmt.Printf("export: %d posts → %s (removed %d old CSVs)\n", len(rows), csvPath, removed)
	return nil
}
func newListCmd() *cobra.Command {
	cmd := newCmd("list", "List content", nil, nil)
	byRel := func(a, b *content.Page) bool { return a.RelPath < b.RelPath }
	for _, s := range []struct {
		name   string
		keep   func(*content.Page, time.Time) bool
		before func(*content.Page, *content.Page) bool
	}{
		{"drafts", func(p *content.Page, _ time.Time) bool { return p.Draft }, byRel},
		{"future", func(p *content.Page, now time.Time) bool {
			return !p.PublishDateParsed.IsZero() && p.PublishDateParsed.After(now)
		}, func(a, b *content.Page) bool { return a.PublishDateParsed.Before(b.PublishDateParsed) }},
		{"expired", func(p *content.Page, now time.Time) bool {
			return !p.ExpiryDateParsed.IsZero() && p.ExpiryDateParsed.Before(now)
		}, func(a, b *content.Page) bool { return a.ExpiryDateParsed.After(b.ExpiryDateParsed) }},
		{"all", func(*content.Page, time.Time) bool { return true }, byRel},
	} {
		s := s
		cmd.AddCommand(newCmd(s.name, "list "+s.name+" content", nil, func(*cobra.Command, []string) error {
			pages, err := content.LoadDir(filepath.Join(sourceDir, "content"))
			if err != nil {
				return fmt.Errorf("load content: %w", err)
			}
			now := time.Now()
			var out []*content.Page
			for _, p := range pages {
				if s.keep(p, now) {
					out = append(out, p)
				}
			}
			sort.Slice(out, func(i, j int) bool { return s.before(out[i], out[j]) })
			for _, p := range out {
				fmt.Printf("%s\t%s\t%s\n", p.RelPath, p.Date, p.Title)
			}
			return nil
		}))
	}
	return cmd
}
func newNewCmd() *cobra.Command {
	return newCmd("new <kind>/<path>", "Create new content from archetype", cobra.ExactArgs(1), func(_ *cobra.Command, args []string) (err error) {
		targetPath := filepath.Join(sourceDir, "content", args[0])
		if _, e := os.Stat(targetPath); e == nil {
			return fmt.Errorf("file already exists: %s", targetPath)
		}
		var body string
		step(&err, "create dir", func() error { return os.MkdirAll(filepath.Dir(targetPath), 0o755) })
		step(&err, "", func() (e error) { body, e = renderArchetype(args[0]); return })
		step(&err, "write file", func() error { return os.WriteFile(targetPath, []byte(body), 0o644) })
		if err == nil {
			fmt.Printf("Created %s\n", targetPath)
		}
		return err
	})
}
func renderArchetype(relPath string) (string, error) {
	candidates := []string{"default"}
	if kind := archetypeKind(relPath); kind != "" && kind != "default" {
		candidates = []string{kind, "default"}
	}
	name, now := strings.TrimSuffix(filepath.Base(relPath), filepath.Ext(relPath)), time.Now().Format(time.RFC3339)
	for _, kind := range candidates {
		if tmpl, err := os.ReadFile(filepath.Join(sourceDir, "archetypes", kind+".md")); err == nil {
			out := replaceRE.ReplaceAllStringFunc(strings.ReplaceAll(string(tmpl), "{{ .Date }}", now), func(match string) string {
				m := replaceRE.FindStringSubmatch(match)
				if len(m) != 4 {
					return match
				}
				return strings.Title(strings.ReplaceAll(map[bool]string{false: m[1], true: name}[m[1] == ".Name"], m[2], m[3]))
			})
			return strings.ReplaceAll(out, "{{ .Name }}", name), nil
		}
	}
	return fmt.Sprintf("---\ntitle: %q\ndate: %s\ndraft: true\n---\n", strings.Title(strings.ReplaceAll(name, "-", " ")), now), nil
}
func archetypeKind(relPath string) string {
	if s, _, ok := strings.Cut(filepath.ToSlash(relPath), "/"); ok {
		return s
	}
	return ""
}
func newSyncCmd() *cobra.Command {
	return newCmd("sync", "Scaffold content from existing assets", nil, nil,
		newCmd("gallery", "Generate content/gallery/*.md for new images in static/images/gallery/", cobra.NoArgs, func(*cobra.Command, []string) error {
			galleryDir := filepath.Join(sourceDir, "static", "images", "gallery")
			if _, err := os.Stat(galleryDir); os.IsNotExist(err) {
				return fmt.Errorf("gallery directory does not exist: %s", galleryDir)
			}
			total, generated, skipped, err := syncGalleryDir(galleryDir, filepath.Join(sourceDir, "content", "gallery"))
			if err == nil {
				fmt.Printf("Gallery sync: %d images, %d new markdown, %d existing\n", total, generated, skipped)
			}
			return err
		}))
}
func syncGalleryDir(galleryDir, contentDir string) (total, generated, skipped int, err error) {
	if err = os.MkdirAll(contentDir, 0o755); err != nil {
		return 0, 0, 0, fmt.Errorf("create content dir: %w", err)
	}
	err = filepath.Walk(galleryDir, func(imgPath string, info os.FileInfo, walkErr error) error {
		if walkErr != nil || info.IsDir() || strings.HasPrefix(info.Name(), ".") || !imageExts[strings.ToLower(filepath.Ext(info.Name()))] {
			return walkErr
		}
		total++
		stem := strings.TrimSuffix(info.Name(), filepath.Ext(info.Name()))
		relImg, err := filepath.Rel(galleryDir, imgPath)
		if err != nil {
			return err
		}
		mdPath := filepath.Join(contentDir, stem+".md")
		if _, err := os.Stat(mdPath); err == nil {
			skipped++
			return nil
		}
		body := fmt.Sprintf("---\ntitle: %q\ndate: %s\ndraft: false\ntype: gallery\nfeatured_image: %q\ndescription: \"\"\ntags: []\n---\n", stem, time.Now().Format(time.RFC3339), "/images/gallery/"+filepath.ToSlash(relImg))
		if err := os.WriteFile(mdPath, []byte(body), 0o644); err != nil {
			return fmt.Errorf("write %s: %w", mdPath, err)
		}
		fmt.Printf("  ✓ %s.md\n", stem)
		generated++
		return nil
	})
	return total, generated, skipped, err
}
