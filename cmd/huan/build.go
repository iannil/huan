package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/iannil/huan/internal/admin"
	"github.com/iannil/huan/internal/build"
	"github.com/iannil/huan/internal/build/snapshot"
	"github.com/iannil/huan/internal/config"
	"github.com/iannil/huan/internal/content"
	"github.com/iannil/huan/internal/daemon/eventbus"
	"github.com/iannil/huan/internal/dev"
	"github.com/iannil/huan/internal/image"
	"github.com/iannil/huan/internal/observability"
	"github.com/iannil/huan/internal/plugin"
	"github.com/iannil/huan/internal/theme"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

const (
	markdownDiskCacheBytes = 512 << 20
	devMarkdownCacheBytes  = 128 << 20
	devGateMaxWait         = 30 * time.Second
	devPluginStampRacy     = 2 * time.Second
	verifyListLimit        = 50
)

var (
	errVerifyDiffers = errors.New("verify: incremental output differs from a clean full build")
	devCmd           = newDevCmd()
	devStartHook     func(gate *dev.Gate, liveDir string)
)

type siteBuildEnv struct {
	cfg                                                             *config.Config
	sourceDir, outputDir, baseURLOverride, pluginsDir               string
	includeDrafts, includeFuture, includeExpired, parallelLanguages bool
	minifyOverride                                                  *bool
	reg                                                             *plugin.Registry
	themeMgr                                                        *theme.Manager
}

type buildSnapshot struct {
	cmd      *cobra.Command
	timings  *build.Timings
	session  *snapshot.Session
	logger   *observability.Logger
	disabled snapshot.Reason
}

type buildSnapshotInput struct {
	cfg                              *config.Config
	reg                              *plugin.Registry
	themeMgr                         *theme.Manager
	pluginsDir, sourceDir, outputDir string
	params                           snapshot.Params
	parallel                         bool
}

func newBuildCmd() *cobra.Command {
	cmd := newCmd("build", "Build the site", nil, runBuild)
	addCommonBuildFlags(cmd)
	f := cmd.Flags()
	f.Bool("verify", false, "after building, compare the output with a clean full build in a temporary directory")
	f.StringArray("known-instability", nil, "JSON file whose baseline_unstable paths are checked for presence only (requires --verify; repeatable)")
	f.BoolP("buildFuture", "F", false, "include content with publishDate in the future")
	f.BoolP("buildExpired", "E", false, "include expired content")
	f.StringP("destination", "d", "", "filesystem path to write files to (overrides publishDir)")
	f.StringP("baseURL", "b", "", "hostname to the root (overrides baseURL)")
	f.Bool("minify", false, "minify output (overrides config)")
	return cmd
}

func addCommonBuildFlags(cmd *cobra.Command) {
	addBuildCacheFlags(cmd)
	f := cmd.Flags()
	f.BoolP("buildDrafts", "D", false, "include draft content")
	f.Bool("timings", false, "report build stage durations")
	f.String("plugins", "", "path to plugins directory (overrides sourceDir/plugins/)")
}

func addBuildCacheFlags(cmd *cobra.Command) {
	f := cmd.Flags()
	f.Bool("noCache", false, "disable reusable build caches")
	f.String("cacheDir", "", "build cache root (default: $HUAN_HOME/cache)")
	f.Bool("full", false, "force a full build, ignoring the previous build snapshot")
	f.Bool("noSnapshot", false, "disable the build snapshot (incremental builds) without disabling other caches")
}

func runBuild(cmd *cobra.Command, _ []string) (buildErr error) {
	defer startCPUProfile()()
	if os.Getenv("GOGC") == "" {
		debug.SetGCPercent(200)
	}
	timings, start := commandTimings(cmd), time.Now()
	defer func() { reportTimings(cmd, timings, "build total", start, buildErr) }()
	verifyOn := flagBool(cmd, "verify")
	files, _ := cmd.Flags().GetStringArray("known-instability")
	if !verifyOn && len(files) > 0 {
		return errors.New("--known-instability requires --verify")
	}
	var presenceOnly map[string]bool
	if verifyOn {
		var err error
		if presenceOnly, err = loadKnownInstability(files); err != nil {
			return err
		}
	}
	env, err := prepareSiteBuild(cmd, timings, sourceDir)
	if err != nil {
		return err
	}
	if err := func() (err error) {
		var snap *buildSnapshot
		if env.reg != nil {
			snap = startBuildSnapshot(cmd, timings, buildSnapshotInput{
				cfg: env.cfg, reg: env.reg, themeMgr: env.themeMgr, pluginsDir: env.pluginsDir,
				sourceDir: env.sourceDir, outputDir: env.outputDir,
				params:   buildSnapshotParams(env.includeDrafts, env.includeFuture, env.includeExpired, env.baseURLOverride, env.minifyOverride),
				parallel: env.cfg.IsMultiLanguage() && env.parallelLanguages,
			})
		}
		defer finishSnapshot(snap, &err)
		mc := commandMarkdownCache(cmd, timings)
		defer func() { pruneCommandCache(cmd, mc, timings); mc.Close() }()
		return runSiteBuild(env, env.outputDir, timings, mc, func(format string, args ...any) { fmt.Fprintf(cmd.OutOrStdout(), format, args...) }, os.Stdout, snap.Session())
	}(); err != nil {
		return err
	}
	if !verifyOn {
		return nil
	}
	snapDir := ""
	if !snapshotFlagsDisable(cmd) {
		snapDir = snapshot.Dir(absOrClean(env.sourceDir), absOrClean(env.outputDir))
	}
	return timings.Measure("cli", "verify", func() error {
		return verifyAgainstFull(env.outputDir, cleanBuildFunc(env), presenceOnly, snapDir, cmd.OutOrStdout())
	})
}

func prepareSiteBuild(cmd *cobra.Command, timings *build.Timings, source string) (*siteBuildEnv, error) {
	var cfg *config.Config
	if err := timings.Measure("cli", "config preparation", func() (err error) { cfg, err = config.Load(source); return }); err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}
	env := &siteBuildEnv{
		cfg: cfg, sourceDir: source, outputDir: fallback(flagStr(cmd, "destination"), filepath.Join(source, cfg.PublishDir)),
		includeDrafts: flagBool(cmd, "buildDrafts"), includeFuture: flagBool(cmd, "buildFuture"),
		includeExpired: flagBool(cmd, "buildExpired"), baseURLOverride: flagStr(cmd, "baseURL"),
		pluginsDir: flagStr(cmd, "plugins"), parallelLanguages: os.Getenv("HUAN_PARALLEL_LANGS") == "1",
	}
	if cmd.Flags().Changed("minify") {
		m := flagBool(cmd, "minify")
		env.minifyOverride = &m
	}
	_ = timings.Measure("cli", "registry + theme preparation", func() error {
		env.reg, _ = newPluginRegistry(cfg, source, env.pluginsDir)
		env.themeMgr = initThemeManager(cfg, env.reg, os.Stderr)
		return nil
	})
	return env, nil
}

func runSiteBuild(env *siteBuildEnv, outputDir string, timings *build.Timings, mc *build.MarkdownCache, logf func(string, ...any), summary io.Writer, session *snapshot.Session) error {
	opts := build.Options{
		Timings: timings, MarkdownCache: mc, Logf: logf, SourceDir: env.sourceDir, OutputDir: outputDir,
		IncludeDrafts: env.includeDrafts, IncludeFuture: env.includeFuture, IncludeExpired: env.includeExpired,
		BaseURLOverride: env.baseURLOverride, MinifyOverride: env.minifyOverride,
		PluginRegistry: env.reg, ThemeManager: env.themeMgr, Snapshot: session,
		ParallelLanguages: env.cfg.IsMultiLanguage() && env.parallelLanguages,
	}
	return executeSiteBuild(env.cfg, opts, summary, func() *plugin.Registry { return env.reg }, map[bool]string{true: "after build"}[env.cfg.IsMultiLanguage()])
}

var executableHash = sync.OnceValues(func() (string, error) {
	p, err := os.Executable()
	if err != nil {
		return "", err
	}
	return fileSHA256(p)
})

func fileSHA256(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err = io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func commandMarkdownCache(cmd *cobra.Command, timings *build.Timings) *build.MarkdownCache {
	if flagBool(cmd, "noCache") {
		return nil
	}
	cache := build.NewMarkdownCache(devMarkdownCacheBytes)
	_ = timings.Measure("cli", "markdown cache preparation", func() error {
		if dir := commandCacheDir(cmd); dir != "" {
			hash, err := executableHash()
			if err == nil {
				cache, err = build.NewPersistentMarkdownCache(devMarkdownCacheBytes, dir, "markdown-v1-"+hash, markdownDiskCacheBytes)
			}
			if err != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "huan: cache unavailable, using memory: %v\n", err)
				cache = build.NewMarkdownCache(devMarkdownCacheBytes)
			}
		}
		return nil
	})
	return cache
}

func pruneCommandCache(cmd *cobra.Command, cache *build.MarkdownCache, timings *build.Timings) {
	_ = timings.Measure("cli", "markdown cache maintenance", func() error {
		if err := cache.PruneDisk(); err != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "huan: cache maintenance: %v\n", err)
		}
		return nil
	})
}

func commandCacheDir(cmd *cobra.Command) string {
	dir := flagStr(cmd, "cacheDir")
	if dir == "" {
		home := plugin.HuanHome()
		if home == "" {
			return ""
		}
		dir = filepath.Join(home, "cache")
	}
	return absOrClean(filepath.Join(dir, "markdown"))
}

// --- snapshot & verify ---

func snapshotHeader(cfg *config.Config, reg *plugin.Registry, pluginsDir string, p snapshot.Params) (snapshot.Header, error) {
	plugins, err := snapshotPluginIDs(reg, pluginsDir)
	if err != nil {
		return snapshot.Header{}, err
	}
	return snapshotHeaderWithPlugins(cfg, plugins, p)
}

func snapshotHeaderWithPlugins(cfg *config.Config, plugins []snapshot.PluginID, p snapshot.Params) (hdr snapshot.Header, err error) {
	exe, err := executableHash()
	if err != nil {
		return hdr, fmt.Errorf("hash executable: %w", err)
	}
	defer func() {
		if r := recover(); r != nil {
			hdr, err = snapshot.Header{}, fmt.Errorf("serialize config: %v", r)
		}
	}()
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return hdr, fmt.Errorf("serialize config: %w", err)
	}
	return snapshot.Header{Format: snapshot.FormatVersion, Executable: exe, Plugins: plugins, ConfigHash: sha256.Sum256(data), Params: p}, nil
}

func snapshotPluginIDs(reg *plugin.Registry, pluginsDir string) ([]snapshot.PluginID, error) {
	if reg == nil {
		return nil, nil
	}
	loader, all := plugin.NewLoader(pluginsDir), reg.All()
	ids := make([]snapshot.PluginID, 0, len(all))
	for _, p := range all {
		soFile := plugin.SoFileName(p.Name())
		soPath := loader.Resolve(soFile)
		if soPath == "" {
			return nil, fmt.Errorf("plugin %q: cannot identify its .so (no %s in $HUAN_HOME/plugins or %s)", p.Name(), soFile, pluginsDir)
		}
		sum, err := fileSHA256(soPath)
		if err != nil {
			return nil, fmt.Errorf("hash plugin %q: %w", p.Name(), err)
		}
		ids = append(ids, snapshot.PluginID{Name: p.Name(), Hash: sum})
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i].Name < ids[j].Name })
	return ids, nil
}

func buildSnapshotParams(includeDrafts, includeFuture, includeExpired bool, baseURLOverride string, minifyOverride *bool) snapshot.Params {
	p := snapshot.Params{
		IncludeDrafts: includeDrafts, IncludeFuture: includeFuture, IncludeExpired: includeExpired,
		BaseURLOverride: baseURLOverride, StrictI18N: os.Getenv("HUAN_STRICT_I18N"),
	}
	if minifyOverride != nil {
		p.MinifyOverride = strconv.FormatBool(*minifyOverride)
	}
	return p
}

func snapshotBlockers(cmd *cobra.Command, cfg *config.Config, reg *plugin.Registry, themeMgr *theme.Manager, sourceDir, outputDir string, parallel bool) snapshot.Blockers {
	hasThemeHooks := false
	if themeMgr != nil {
		_, hasThemeHooks = themeMgr.Active().(theme.ThemeHooks)
	}
	resolve := func(p string) string {
		if r, err := filepath.EvalSymlinks(absOrClean(p)); err == nil {
			return r
		}
		return absOrClean(p)
	}
	return snapshot.Blockers{
		ForceFull: flagBool(cmd, "full"), NoCache: flagBool(cmd, "noCache"),
		ParallelLanguages: parallel, CleanDisabled: !cfg.ShouldCleanPublishDir(),
		OutputIsSource: resolve(outputDir) == resolve(sourceDir), ThemeHooks: hasThemeHooks,
		NonIncrementalPlugin: build.NonIncrementalOutputPlugin(reg),
		ImageProcessor:       reg != nil && len(plugin.Find[image.ImageProcessor](reg)) > 0,
	}
}

func absOrClean(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return filepath.Clean(p)
}

func snapshotFlagsDisable(cmd *cobra.Command) bool {
	return flagBool(cmd, "noCache") || flagBool(cmd, "noSnapshot")
}

func snapshotLogf(errOut io.Writer) func(string, ...any) {
	return func(format string, args ...any) { fmt.Fprintf(errOut, "huan: %s\n", fmt.Sprintf(format, args...)) }
}

func snapshotModeReason(s *snapshot.Session) (string, string) {
	if s.Incremental() {
		return "incremental", "-"
	}
	return "full", fallback(string(s.Reason()), "-")
}

func startBuildSnapshot(cmd *cobra.Command, timings *build.Timings, in buildSnapshotInput) *buildSnapshot {
	if snapshotFlagsDisable(cmd) {
		return nil
	}
	if in.parallel {
		return &buildSnapshot{cmd: cmd, timings: timings, disabled: snapshot.ReasonParallelLanguages}
	}
	var session *snapshot.Session
	_ = timings.Measure("cli", "snapshot open", func() error {
		h, err := snapshotHeader(in.cfg, in.reg, fallback(in.pluginsDir, plugin.DirFromSource(in.sourceDir)), in.params)
		if err != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "huan: build snapshot disabled: %v\n", err)
			return nil
		}
		b := snapshotBlockers(cmd, in.cfg, in.reg, in.themeMgr, in.sourceDir, in.outputDir, in.parallel)
		root, pub := absOrClean(in.sourceDir), absOrClean(in.outputDir)
		session = snapshot.Open(snapshot.SessionOptions{
			Dir: snapshot.Dir(root, pub), PublishDir: pub, Header: h, Blockers: b, Logf: snapshotLogf(cmd.ErrOrStderr()),
		})
		return nil
	})
	if session == nil {
		return nil
	}
	bs := &buildSnapshot{cmd: cmd, timings: timings, session: session, logger: observability.NewLoggerWithWriter("", cmd.ErrOrStderr())}
	if session.Disabled() {
		bs.disabled = snapshot.Reason(fallback(string(session.Reason()), string(snapshot.ReasonUnreadable)))
		return bs
	}
	mode, reason := snapshotModeReason(session)
	bs.logger.Log("snapshot_mode", observability.EventPoint, map[string]any{"mode": mode, "reason": reason, "untrusted": session.Stats().Untrusted})
	return bs
}

func finishSnapshot(snap *buildSnapshot, buildErr *error) {
	if r := recover(); r != nil {
		snap.Finish(fmt.Errorf("build panicked: %v", r))
		panic(r)
	}
	snap.Finish(*buildErr)
}

func (bs *buildSnapshot) Session() *snapshot.Session {
	if bs == nil || bs.disabled != "" {
		return nil
	}
	return bs.session
}

func (bs *buildSnapshot) Finish(buildErr error) {
	if bs == nil {
		return
	}
	if bs.disabled != "" {
		if bs.session != nil {
			_ = bs.session.Finish(buildErr)
		}
		if buildErr == nil {
			fmt.Fprintf(bs.cmd.OutOrStdout(), "Snapshot: disabled reason=%s\n", fallback(string(bs.disabled), "-"))
		}
		return
	}
	_ = bs.timings.Measure("cli", "snapshot finish", func() error {
		if err := bs.session.Finish(buildErr); err != nil {
			fmt.Fprintf(bs.cmd.ErrOrStderr(), "huan: build snapshot not saved: %v\n", err)
		}
		return nil
	})
	for _, removed := range bs.session.RemovedPaths() {
		bs.logger.Log("snapshot_removed", observability.EventPoint, map[string]any{"path": removed})
	}
	if buildErr == nil {
		if bs.session.Disabled() {
			fmt.Fprintf(bs.cmd.OutOrStdout(), "Snapshot: disabled reason=%s\n", fallback(string(bs.session.Reason()), "-"))
		} else {
			st := bs.session.Stats()
			mode, reason := snapshotModeReason(bs.session)
			fmt.Fprintf(bs.cmd.OutOrStdout(), "Snapshot: mode=%s reason=%s written=%d skipped=%d removed=%d\n", mode, reason, st.Written, st.Skipped, st.Removed)
		}
	}
}

func loadKnownInstability(files []string) (map[string]bool, error) {
	known := map[string]bool{}
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			return nil, fmt.Errorf("known instability: %w", err)
		}
		var report map[string]any
		if err := json.Unmarshal(data, &report); err != nil {
			return nil, fmt.Errorf("known instability %s: %w", file, err)
		}
		if report == nil {
			return nil, fmt.Errorf("known instability %s: expected a JSON object", file)
		}
		if inner, present := report["build"]; present {
			var ok bool
			if report, ok = inner.(map[string]any); !ok {
				return nil, fmt.Errorf("known instability %s: expected \"build\" to be an object", file)
			}
		}
		entries, ok := report["baseline_unstable"].([]any)
		if !ok {
			return nil, fmt.Errorf("known instability %s: expected baseline_unstable array", file)
		}
		for _, entry := range entries {
			rel, ok := entry.(string)
			if !ok || rel == "" || strings.ContainsAny(rel, `*?[]\`) || strings.HasPrefix(rel, "/") || filepath.IsAbs(rel) || slices.Contains(strings.Split(rel, "/"), "..") || path.Clean(rel) != rel {
				return nil, fmt.Errorf("known instability %s: invalid exact output path %#v", file, entry)
			}
			known[rel] = true
		}
	}
	return known, nil
}

func cleanBuildFunc(env *siteBuildEnv) func(dir string) error {
	return func(dir string) error {
		return runSiteBuild(env, dir, nil, nil, func(string, ...any) {}, io.Discard, nil)
	}
}

func verifyAgainstFull(publishDir string, runFull func(dir string) error, presenceOnly map[string]bool, snapshotDir string, out io.Writer) error {
	tmp, err := os.MkdirTemp("", "huan-verify-*")
	if err != nil {
		return fmt.Errorf("verify: create temp dir: %w", err)
	}
	defer os.RemoveAll(tmp)
	if err := runFull(tmp); err != nil {
		return fmt.Errorf("verify: clean full build: %w", err)
	}
	diff, err := snapshot.CompareTrees(publishDir, tmp, presenceOnly)
	if err != nil {
		return fmt.Errorf("verify: %w", err)
	}
	if err = reportVerify(out, diff); errors.Is(err, errVerifyDiffers) && snapshotDir != "" {
		if info, statErr := os.Stat(snapshotDir); statErr == nil && info.IsDir() {
			if mErr := snapshot.MarkInProgress(snapshotDir); mErr != nil {
				fmt.Fprintf(out, "  the build snapshot could not be invalidated: %v; run the next build with --full\n", mErr)
			} else {
				fmt.Fprintln(out, "  the build snapshot was invalidated; the next build will be full")
			}
		}
	}
	return err
}

func reportVerify(out io.Writer, diff snapshot.TreeDiff) error {
	if diff.Empty() {
		fmt.Fprintf(out, "Verify: OK (%d files, %d exempt)\n", diff.Compared+len(diff.Exempt), len(diff.Exempt))
		for _, rel := range diff.Exempt {
			fmt.Fprintf(out, "  exempt: %s\n", rel)
		}
		return nil
	}
	fmt.Fprintln(out, "Verify: FAILED")
	for _, sec := range []struct {
		label string
		paths []string
	}{{"only in output", diff.OnlyInA}, {"only in clean build", diff.OnlyInB}, {"different", diff.Different}} {
		for i, rel := range sec.paths {
			if i == verifyListLimit {
				fmt.Fprintf(out, "  ... and %d more\n", len(sec.paths)-i)
				break
			}
			fmt.Fprintf(out, "  %s: %s\n", sec.label, rel)
		}
	}
	return fmt.Errorf("%w (%d paths)", errVerifyDiffers, len(diff.OnlyInA)+len(diff.OnlyInB)+len(diff.Different))
}

// --- dev & incremental rebuilder ---

func newDevCmd() *cobra.Command {
	cmd := newCmd("dev", "Start the development server", nil, runDev)
	cmd.Long = "Start the development server with LiveReload, file watching, and admin panel."
	addCommonBuildFlags(cmd)
	f := cmd.Flags()
	f.String("port", "1313", "port to serve on")
	f.String("bind", "127.0.0.1", "interface to bind")
	f.Bool("disableLiveReload", false, "disable browser auto-refresh")
	f.Duration("debounce", 400*time.Millisecond, "file change debounce delay")
	f.Bool("disableWatch", false, "do not watch files for changes")
	f.String("adminDev", "", "admin UI Vite dev server URL (e.g. http://localhost:5173) for hot reload")
	return cmd
}

func runDev(cmd *cobra.Command, _ []string) (devErr error) {
	port, bind, pluginsDir := flagStr(cmd, "port"), flagStr(cmd, "bind"), flagStr(cmd, "plugins")
	disableLR, includeDrafts := flagBool(cmd, "disableLiveReload"), flagBool(cmd, "buildDrafts")
	startupTimings, startupStart, startupReported := commandTimings(cmd), time.Now(), false
	defer func() {
		if !startupReported {
			reportTimings(cmd, startupTimings, "build total", startupStart, devErr)
		}
	}()
	var cfg *config.Config
	if err := startupTimings.Measure("cli", "config preparation", func() (err error) { cfg, err = config.Load(sourceDir); return }); err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	requireToken := cfg.Admin.RequireTokenEnabled()
	token, tokenFromEnv := admin.ResolveToken()
	if err := admin.CheckBindSafety(bind, token, requireToken); err != nil {
		return err
	}
	if !requireToken {
		admin.PrintAuthDisabledNotice()
	} else if !tokenFromEnv {
		var err error
		if token, err = admin.GenerateToken(); err != nil {
			return fmt.Errorf("generate admin token: %w", err)
		}
		admin.MustPrintAutoGeneratedToken(token, true)
	}
	browserHost := bind
	if bind == "0.0.0.0" || bind == "::" {
		browserHost = "localhost"
	}
	devBaseURL := "http://" + browserHost + ":" + port + "/"
	var lrURL string
	var hub *dev.LiveReloadHub
	if !disableLR {
		lrURL, hub = "ws://"+browserHost+":"+port+"/livereload", dev.NewHub()
	}
	tmpDir, err := os.MkdirTemp("", "huan-dev-*")
	if err != nil {
		return fmt.Errorf("mkdtemp: %w", err)
	}
	defer os.RemoveAll(tmpDir)
	defer os.RemoveAll(tmpDir + ".next")

	logf := func(format string, a ...any) { fmt.Printf(format, a...) }
	buildOpts := build.Options{
		Timings: startupTimings, MarkdownCache: commandMarkdownCache(cmd, startupTimings),
		SourceDir: sourceDir, OutputDir: tmpDir, IncludeDrafts: includeDrafts,
		InjectLiveReload: !disableLR, LiveReloadURL: lrURL, BaseURLOverride: devBaseURL, Logf: logf,
	}
	defer buildOpts.MarkdownCache.Close()
	if !flagBool(cmd, "noCache") {
		buildOpts.ParseCache = content.NewParseCache(128 << 20)
	}
	var reg *plugin.Registry
	var themeMgr *theme.Manager
	_ = startupTimings.Measure("cli", "registry + theme preparation", func() error {
		reg, _ = newPluginRegistry(cfg, sourceDir, pluginsDir)
		themeMgr = initThemeManager(cfg, reg, cmd.ErrOrStderr())
		buildOpts.PluginRegistry, buildOpts.ThemeManager = reg, themeMgr
		return nil
	})
	var swapper build.BuildDirSwapper
	rebuilder := &devRebuilder{
		cmd: cmd, sourceDir: sourceDir, liveDir: tmpDir, nextDir: tmpDir + ".next",
		pluginsDir: pluginsDir, reg: reg, themeMgr: themeMgr, includeDrafts: includeDrafts,
		injectLR: !disableLR, lrURL: lrURL, baseURL: devBaseURL, swapper: &swapper,
		runBuild: func(opts build.Options) error {
			defer pruneCommandCache(cmd, opts.MarkdownCache, opts.Timings)
			return executeSiteBuild(cfg, opts, os.Stdout, func() *plugin.Registry {
				var imgReg *plugin.Registry
				_ = opts.Timings.Measure("cli", "image registry preparation", func() error { imgReg, _ = newPluginRegistry(cfg, sourceDir, pluginsDir); return nil })
				return imgReg
			}, "image pipeline")
		},
	}
	startupErr := rebuilder.startup(buildOpts)
	reportTimings(cmd, startupTimings, "build total", startupStart, startupErr)
	startupReported = true
	if startupErr != nil {
		return startupErr
	}

	ctx, cancel := context.WithCancel(cmdCtx(cmd))
	defer cancel()
	gate := dev.NewGate(devGateMaxWait)
	gate.SetLiveReloadURL(lrURL)
	if devStartHook != nil {
		devStartHook(gate, tmpDir)
	}
	var watcherWG sync.WaitGroup
	queue := dev.NewRebuildQueue(func(paths []string) {
		gen := gate.Dirty()
		if !devMarkdownOnlyChanges(sourceDir, paths) {
			buildOpts.MarkdownCache.Clear()
		}
		fmt.Println("[watch] change detected, rebuilding...")
		start, opts := time.Now(), buildOpts
		opts.Timings = commandTimings(cmd)
		before := opts.MarkdownCache.Stats()
		rebuildErr := func() (err error) {
			defer func() { reportTimings(cmd, opts.Timings, "rebuild total", start, err) }()
			return rebuilder.safeRebuildPaths(opts, paths)
		}()
		if rebuildErr != nil {
			fmt.Printf("[watch] rebuild error: %v\n", rebuildErr)
			gate.Fail(gen, rebuildErr)
			if hub != nil {
				hub.BroadcastAlert(fmt.Sprintf("huan rebuild error: %v", rebuildErr))
			}
			return
		}
		after := opts.MarkdownCache.Stats()
		fmt.Printf("[watch] markdown cache: %d hits, %d misses, %.1f MiB\n[watch] rebuild complete in %v\n",
			after.Hits-before.Hits, after.Misses-before.Misses, float64(after.Bytes)/(1<<20), time.Since(start))
		if gate.Open(gen) && hub != nil {
			hub.BroadcastReload()
		}
	})
	defer func() { cancel(); queue.Close(); watcherWG.Wait(); queue.Wait(); swapper.Wait() }()

	if !flagBool(cmd, "disableWatch") {
		debounce, _ := cmd.Flags().GetDuration("debounce")
		wOpts := dev.WatcherOptions{
			SourceDir: sourceDir, Debounce: debounce, OnChanges: queue.Submit,
			OnDirty: func() { gate.Dirty() }, Logf: logf, IgnoreDirs: []string{".huan"},
		}
		if dir := filepath.Clean(cfg.PublishDir); dir != "" && dir != "." && !filepath.IsAbs(dir) {
			wOpts.IgnoreDirs = append(wOpts.IgnoreDirs, dir)
		}
		if dir := commandCacheDir(cmd); dir != "" {
			wOpts.IgnoreDirs = append(wOpts.IgnoreDirs, dir)
		}
		if watcher, err := dev.NewWatcher(wOpts); err != nil {
			fmt.Printf("WARNING: file watcher unavailable: %v\nWARNING: use --disableWatch to suppress this message\n", err)
		} else {
			watcherWG.Add(1)
			go func() { defer watcherWG.Done(); _ = watcher.Run(ctx) }()
		}
	}
	fmt.Println("Press Ctrl+C to stop")
	adminPluginMgr := plugin.NewLifecycleManager(reg, plugin.NewLoader(fallback(pluginsDir, plugin.DirFromSource(sourceDir))), eventbus.NewChannelBus())
	adminPluginMgr.OnWarnings = func(ws []plugin.LoadWarning) { plugin.PrintWarnings(os.Stderr, ws) }
	adminHandler := admin.NewHandler(admin.HandlerOptions{
		Cfg: cfg, SourceDir: sourceDir, Rebuild: func() { gate.Dirty(); queue.Submit(nil) },
		ServeURL: devBaseURL, BindAddr: bind, Token: token, RequireToken: requireToken,
		MemoryDir: filepath.Join(sourceDir, "memory", "daily"), PluginManager: adminPluginMgr, ThemeManager: themeMgr,
	})
	if adminDevURL := flagStr(cmd, "adminDev"); adminDevURL != "" {
		fmt.Printf("Admin UI dev mode: proxying to %s\n", adminDevURL)
		adminHandler = dev.NewAdminDevProxy(adminDevURL, adminHandler)
	}
	return dev.New(dev.ServerOptions{
		OutputDir: tmpDir, Bind: bind, Port: port, Hub: hub, AdminHandler: adminHandler, Gate: gate, Logf: logf,
	}).Run(ctx)
}

func devMarkdownOnlyChanges(source string, paths []string) bool {
	return dev.MarkdownOnlyChanges(source, paths)
}

type devRebuilder struct {
	cmd                                                     *cobra.Command
	sourceDir, liveDir, nextDir, pluginsDir, lrURL, baseURL string
	lastWarn, pluginStamp                                   string
	includeDrafts, injectLR                                 bool
	reg                                                     *plugin.Registry
	themeMgr                                                *theme.Manager
	swapper                                                 *build.BuildDirSwapper
	runBuild                                                func(build.Options) error
	prev                                                    *snapshot.Snapshot
	engine                                                  *build.IncrementalEngine
	pluginIDs                                               []snapshot.PluginID
}

type devSessionInputs struct {
	header   snapshot.Header
	blockers snapshot.Blockers
	ok       bool
}

func (r *devRebuilder) startup(opts build.Options) error {
	in := r.sessionInputs(opts.Timings)
	r.prev = nil
	if !snapshotFlagsDisable(r.cmd) {
		r.engine = build.NewIncrementalEngine(opts)
		opts.Engine = r.engine
	}
	return r.buildInto(opts, r.liveDir, r.openSession(in, r.liveDir, nil))
}

func (r *devRebuilder) safeRebuild(opts build.Options) error { return r.safeRebuildPaths(opts, nil) }

func (r *devRebuilder) safeRebuildPaths(opts build.Options, paths []string) (err error) {
	defer r.recoverPanic(&err)
	if !snapshotFlagsDisable(r.cmd) && r.engine != nil && len(paths) > 0 {
		if handled, _, err := r.engine.TryIncremental(paths); handled {
			r.prev = nil
			if err != nil {
				r.engine.Reset()
			}
			return err
		}
	}
	in := r.sessionInputs(opts.Timings)
	if in.ok && r.prev != nil && !in.blockers.ForceFull {
		session := r.openSession(in, r.liveDir, r.prev)
		if session.Incremental() {
			opts.Engine = r.engine
			return r.buildInto(opts, r.liveDir, session)
		}
		_ = session.Finish(errors.New("not incremental"))
	}
	r.prev = nil
	_ = os.RemoveAll(r.nextDir)
	if !snapshotFlagsDisable(r.cmd) {
		if r.engine == nil {
			r.engine = build.NewIncrementalEngine(opts)
		}
		opts.Engine = r.engine
	}
	if err = r.buildInto(opts, r.nextDir, r.openSession(in, r.nextDir, nil)); err == nil {
		err = opts.Timings.Measure("cli", "directory swap", func() error { return r.swapper.Swap(r.liveDir, r.nextDir) })
	}
	if err == nil {
		r.engine.RebindOutputDir(r.liveDir)
	} else {
		_ = os.RemoveAll(r.nextDir)
		r.prev = nil
		r.engine.Reset()
	}
	return err
}

func (r *devRebuilder) recoverPanic(err *error) {
	if v := recover(); v != nil {
		r.prev = nil
		r.engine.Reset()
		fmt.Fprintf(r.cmd.ErrOrStderr(), "huan: rebuild panic: %v\n%s", v, debug.Stack())
		*err = fmt.Errorf("rebuild panicked: %v", v)
	}
}

func (r *devRebuilder) buildInto(opts build.Options, dir string, session *snapshot.Session) error {
	opts.OutputDir, opts.Snapshot = dir, session
	err := func() (e error) { defer r.recoverPanic(&e); return r.runBuild(opts) }()
	r.prev = nil
	if session == nil {
		return err
	}
	_ = opts.Timings.Measure("cli", "snapshot finish", func() error {
		if ferr := session.Finish(err); ferr != nil {
			fmt.Fprintf(r.cmd.ErrOrStderr(), "huan: dev snapshot not saved: %v\n", ferr)
		}
		return nil
	})
	if err == nil {
		r.prev = session.Result()
	}
	return err
}

func (r *devRebuilder) openSession(in devSessionInputs, dir string, prev *snapshot.Snapshot) *snapshot.Session {
	if !in.ok {
		return nil
	}
	return snapshot.Open(snapshot.SessionOptions{
		PublishDir: dir, Header: in.header, Blockers: in.blockers, Prev: prev, Logf: snapshotLogf(r.cmd.ErrOrStderr()),
	})
}

func (r *devRebuilder) sessionInputs(timings *build.Timings) devSessionInputs {
	if snapshotFlagsDisable(r.cmd) || r.reg == nil {
		return devSessionInputs{}
	}
	var in devSessionInputs
	_ = timings.Measure("cli", "snapshot open", func() error {
		cfg, err := config.Load(r.sourceDir)
		if err != nil {
			return nil
		}
		h, err := r.headerFor(cfg, fallback(r.pluginsDir, plugin.DirFromSource(r.sourceDir)))
		if err != nil {
			if msg := fmt.Sprintf("huan: dev snapshot disabled: %v", err); msg != r.lastWarn {
				r.lastWarn = msg
				fmt.Fprintln(r.cmd.ErrOrStderr(), msg)
			}
			return nil
		}
		r.lastWarn = ""
		in = devSessionInputs{header: h, blockers: snapshotBlockers(r.cmd, cfg, r.reg, r.themeMgr, r.sourceDir, r.liveDir, false), ok: true}
		return nil
	})
	return in
}

func (r *devRebuilder) headerFor(cfg *config.Config, pluginsDir string) (snapshot.Header, error) {
	if stamp := devPluginStamp(r.reg, pluginsDir); stamp == "" || stamp != r.pluginStamp {
		ids, err := snapshotPluginIDs(r.reg, pluginsDir)
		if err != nil {
			r.pluginIDs, r.pluginStamp = nil, ""
			return snapshot.Header{}, err
		}
		r.pluginIDs, r.pluginStamp = ids, stamp
	}
	p := buildSnapshotParams(r.includeDrafts, false, false, r.baseURL, nil)
	p.InjectLiveReload, p.LiveReloadURL = r.injectLR, r.lrURL
	return snapshotHeaderWithPlugins(cfg, r.pluginIDs, p)
}

func devPluginStamp(reg *plugin.Registry, pluginsDir string) string {
	if reg == nil {
		return "-"
	}
	loader, all := plugin.NewLoader(pluginsDir), reg.All()
	lines, recent := make([]string, 0, len(all)), time.Now().Add(-devPluginStampRacy)
	for _, p := range all {
		soPath := loader.Resolve(plugin.SoFileName(p.Name()))
		if soPath == "" {
			return ""
		}
		info, err := os.Stat(soPath)
		if err != nil || !info.ModTime().Before(recent) {
			return ""
		}
		lines = append(lines, p.Name()+"\x00"+soPath+"\x00"+strconv.FormatInt(info.Size(), 10)+"\x00"+strconv.FormatInt(info.ModTime().UnixNano(), 10))
	}
	sort.Strings(lines)
	return "plugins\n" + strings.Join(lines, "\n")
}
