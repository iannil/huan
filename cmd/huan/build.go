package main

import (
	"context"
	"crypto/sha256"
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
	"github.com/iannil/huan/internal/release"
	"github.com/iannil/huan/internal/theme"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

const (
	markdownDiskCacheBytes = 512 << 20
	devMarkdownCacheBytes  = 128 << 20
	devGateMaxWait         = 30 * time.Second
	verifyListLimit        = 50
)

var (
	errVerifyDiffers = errors.New("verify: incremental output differs from a clean full build")
	devCmd           = newDevCmd()
	devStartHook     func(gate *dev.Gate, liveDir string)
	executableHash   = sync.OnceValues(func() (string, error) {
		p, err := os.Executable()
		if err != nil {
			return "", err
		}
		return cachedFileSHA256(p)
	})
)

func cachedFileSHA256(p string) (string, error) {
	fi, serr := os.Stat(p)
	if serr != nil {
		return release.SHA256File(p)
	}
	racy := !fi.ModTime().Before(time.Now().Add(-2 * time.Second))
	key := fmt.Sprintf("huan-filehash-%d-%x.json", os.Getuid(), sha256.Sum256([]byte(p)))
	cachePath := filepath.Join(os.TempDir(), key)
	var cached struct {
		Size  int64  `json:"size"`
		ModNS int64  `json:"mod"`
		Hash  string `json:"hash"`
	}
	if !racy {
		if lfi, lerr := os.Lstat(cachePath); lerr == nil && lfi.Mode().IsRegular() {
			if raw, rerr := os.ReadFile(cachePath); rerr == nil && json.Unmarshal(raw, &cached) == nil &&
				cached.Size == fi.Size() && cached.ModNS == fi.ModTime().UnixNano() && len(cached.Hash) == 64 {
				return cached.Hash, nil
			}
		}
	}
	h, herr := release.SHA256File(p)
	if herr != nil {
		return "", herr
	}
	if !racy {
		cached.Size, cached.ModNS, cached.Hash = fi.Size(), fi.ModTime().UnixNano(), h
		if out, merr := json.Marshal(cached); merr == nil {
			if tf, terr := os.CreateTemp(os.TempDir(), fmt.Sprintf("huan-fh-%d-*", os.Getuid())); terr == nil {
				tmp := tf.Name()
				if _, werr := tf.Write(out); werr == nil && tf.Close() == nil && os.Chmod(tmp, 0o600) == nil {
					if lfi, lerr := os.Lstat(cachePath); os.IsNotExist(lerr) || (lerr == nil && lfi.Mode().IsRegular()) {
						_ = os.Rename(tmp, cachePath)
					} else {
						_ = os.Remove(tmp)
					}
				} else {
					_ = tf.Close()
					_ = os.Remove(tmp)
				}
			}
		}
	}
	return h, nil
}

type (
	siteBuildEnv struct {
		cfg                                                                                           *config.Config
		sourceDir, outputDir, baseURLOverride, pluginsDir                                             string
		includeDrafts, includeFuture, includeExpired, parallelLanguages, detachTrash, allowInPlace    bool
		minifyOverride                                                                                *bool
		reg                                                                                           *plugin.Registry
		themeMgr                                                                                      *theme.Manager
		pluginsLoaded                                                                                 bool
	}
	buildSnapshot struct {
		cmd              *cobra.Command
		timings          *build.Timings
		dir              string
		hdr              snapshot.Header
		reason, disabled snapshot.Reason
		unlock           func()
		logger           *observability.Logger
		finished         bool
	}
	buildSnapshotInput struct {
		cfg                              *config.Config
		reg                              *plugin.Registry
		themeMgr                         *theme.Manager
		pluginsDir, sourceDir, outputDir string
		params                           snapshot.Params
		parallel                         bool
	}
	devRebuilder struct {
		cmd              *cobra.Command
		liveDir, nextDir string
		swapper          *build.BuildDirSwapper
		runBuild         func(build.Options) error
		engine           *build.IncrementalEngine
	}
)

func newBuildCmd() *cobra.Command {
	cmd := newCmd("build", "Build the site", nil, runBuild)
	addCommonBuildFlags(cmd)
	addFlags(cmd,
		flagSpec{"verify", "", "after building, compare the output with a clean full build in a temporary directory", false},
		flagSpec{"buildFuture", "F", "include content with publishDate in the future", false},
		flagSpec{"buildExpired", "E", "include expired content", false}, flagSpec{"minify", "", "minify output (overrides config)", false},
		flagSpec{"destination", "d", "filesystem path to write files to (overrides publishDir)", ""}, flagSpec{"baseURL", "b", "hostname to the root (overrides baseURL)", ""},
	)
	cmd.Flags().StringArray("known-instability", nil, "JSON file whose baseline_unstable paths are checked for presence only (requires --verify; repeatable)")
	return cmd
}
func addCommonBuildFlags(cmd *cobra.Command) {
	addBuildCacheFlags(cmd)
	addFlags(cmd, flagSpec{"buildDrafts", "D", "include draft content", false}, flagSpec{"timings", "", "report build stage durations", false},
		flagSpec{"plugins", "", "path to plugins directory (overrides sourceDir/plugins/)", ""})
}
func addBuildCacheFlags(cmd *cobra.Command) {
	addFlags(cmd, flagSpec{"noCache", "", "disable reusable build caches", false}, flagSpec{"full", "", "force a full build, ignoring the previous build snapshot", false},
		flagSpec{"noSnapshot", "", "disable the build snapshot (incremental builds) without disabling other caches", false},
		flagSpec{"cacheDir", "", "build cache root (default: $HUAN_HOME/cache)", ""})
}
func (e *siteBuildEnv) ensurePlugins(cmd *cobra.Command, timings *build.Timings) {
	if e.pluginsLoaded {
		return
	}
	e.pluginsLoaded = true
	_ = timings.Measure("cli", "registry + theme preparation", func() error {
		reg, regErr := newPluginRegistry(e.cfg, e.sourceDir, e.pluginsDir)
		if regErr != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "huan: warning: plugin registry: %v\n", regErr)
		}
		e.reg, e.themeMgr = reg, initThemeManager(e.cfg, reg, os.Stderr)
		return nil
	})
}

func (e *siteBuildEnv) buildOpts(outputDir string, timings *build.Timings, mc *build.MarkdownCache, logf func(string, ...any), pSnapDir string, pHeader *snapshot.Header) build.Options {
	return build.Options{
		Timings: timings, MarkdownCache: mc, Logf: logf, SourceDir: e.sourceDir, OutputDir: outputDir,
		IncludeDrafts: e.includeDrafts, IncludeFuture: e.includeFuture, IncludeExpired: e.includeExpired,
		BaseURLOverride: e.baseURLOverride, MinifyOverride: e.minifyOverride, PluginRegistry: e.reg, ThemeManager: e.themeMgr,
		ParallelLanguages: e.cfg.IsMultiLanguage() && e.parallelLanguages, DetachTrashCleanup: e.detachTrash,
		AllowInPlaceDiff: e.allowInPlace, PersistentSnapDir: pSnapDir, PersistentHeader: pHeader,
	}
}
func runBuild(cmd *cobra.Command, _ []string) (buildErr error) {
	defer startCPUProfile()()
	if os.Getenv("GOGC") == "" {
		debug.SetGCPercent(400)
	}
	timings, start := commandTimings(cmd), time.Now()
	defer func() { reportTimings(cmd, timings, "build total", start, buildErr) }()
	verifyOn := flagBool(cmd, "verify")
	files, _ := cmd.Flags().GetStringArray("known-instability")
	if !verifyOn && len(files) > 0 {
		return errors.New("--known-instability requires --verify")
	}
	var presenceOnly map[string]bool
	var env *siteBuildEnv
	step(&buildErr, "", func() (e error) {
		if verifyOn {
			presenceOnly, e = loadKnownInstability(files)
		}
		return
	})
	step(&buildErr, "", func() (e error) { env, e = prepareSiteBuildLazy(cmd, timings, sourceDir); return })
	if buildErr != nil {
		return buildErr
	}
	env.detachTrash = !verifyOn
	doVerify := func(snapDir string) error {
		if !verifyOn {
			return nil
		}
		env.ensurePlugins(cmd, timings)
		return timings.Measure("cli", "verify", func() error {
			return verifyAgainstFull(env.outputDir, cleanBuildFunc(env), presenceOnly, snapDir, cmd.OutOrStdout())
		})
	}
	return func() (err error) {
		params := buildSnapshotParams(env.includeDrafts, env.includeFuture, env.includeExpired, env.baseURLOverride, env.minifyOverride)
		if env.cfg.ShouldCleanPublishDir() && !snapshotFlagsDisable(cmd) && !flagBool(cmd, "full") {
			sd := snapshot.Dir(absOrClean(env.sourceDir), absOrClean(env.outputDir))
			if wantPlugins, ok := build.PeekPersistentPlugins(sd); ok && verifyLazyPluginHashes(wantPlugins, fallback(env.pluginsDir, plugin.DirFromSource(env.sourceDir))) {
				if h, herr := snapshotHeaderWithPlugins(env.cfg, wantPlugins, params); herr == nil {
					opts := env.buildOpts(env.outputDir, nil, nil, nil, "", nil)
					opts.CfgOverride = env.cfg
					opts.EnsurePlugins = func() (*plugin.Registry, *theme.Manager) {
						env.ensurePlugins(cmd, timings)
						return env.reg, env.themeMgr
					}
					if handled, res, incErr := build.TryPersistentIncremental(opts, sd, h); handled {
						if incErr != nil {
							return incErr
						}
						fmt.Fprintf(cmd.OutOrStdout(), "Snapshot: mode=incremental reason=- written=%d skipped=0 removed=0 (%s, %s)\n", len(res.WrittenFiles), res.Mode, res.Duration.Round(time.Microsecond))
						return doVerify(sd)
					}
				}
			}
		}
		env.ensurePlugins(cmd, timings)
		var snap *buildSnapshot
		if env.reg != nil {
			snap = startBuildSnapshot(cmd, timings, buildSnapshotInput{cfg: env.cfg, reg: env.reg, themeMgr: env.themeMgr, pluginsDir: env.pluginsDir, sourceDir: env.sourceDir, outputDir: env.outputDir, params: params})
		}
		defer finishSnapshot(snap, &err)
		mc := commandMarkdownCache(cmd, timings)
		defer func() { pruneCommandCache(cmd, mc, timings); mc.Close() }()
		pSnapDir, pHeader := "", (*snapshot.Header)(nil)
		if snap != nil && snap.disabled == "" {
			pSnapDir, pHeader = snap.dir, &snap.hdr
			env.allowInPlace = snap.reason != snapshot.ReasonInProgress
		}
		if err = runSiteBuild(env, env.outputDir, timings, mc, func(format string, args ...any) { fmt.Fprintf(cmd.OutOrStdout(), format, args...) }, os.Stdout, pSnapDir, pHeader); err != nil {
			return err
		}
		return doVerify(pSnapDir)
	}()
}
func verifyLazyPluginHashes(want []snapshot.PluginID, pluginsDir string) bool {
	if len(want) == 0 {
		return true
	}
	loader := plugin.NewLoader(pluginsDir)
	for _, pid := range want {
		soPath := loader.Resolve(plugin.SoFileName(pid.Name))
		if soPath == "" {
			return false
		}
		sum, err := cachedFileSHA256(soPath)
		if err != nil || sum != pid.Hash {
			return false
		}
	}
	return true
}

func prepareSiteBuildLazy(cmd *cobra.Command, timings *build.Timings, source string) (*siteBuildEnv, error) {
	var cfg *config.Config
	if err := timings.Measure("cli", "config preparation", func() (err error) { cfg, err = config.Load(source); return }); err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}
	env := &siteBuildEnv{
		cfg: cfg, sourceDir: source, outputDir: fallback(flagStr(cmd, "destination"), filepath.Join(source, cfg.PublishDir)),
		includeDrafts: flagBool(cmd, "buildDrafts"), includeFuture: flagBool(cmd, "buildFuture"), includeExpired: flagBool(cmd, "buildExpired"),
		baseURLOverride: flagStr(cmd, "baseURL"), pluginsDir: flagStr(cmd, "plugins"), parallelLanguages: os.Getenv("HUAN_PARALLEL_LANGS") != "0",
	}
	if cmd.Flags().Changed("minify") {
		m := flagBool(cmd, "minify")
		env.minifyOverride = &m
	}
	return env, nil
}

func prepareSiteBuild(cmd *cobra.Command, timings *build.Timings, source string) (*siteBuildEnv, error) {
	env, err := prepareSiteBuildLazy(cmd, timings, source)
	if err != nil {
		return nil, err
	}
	env.ensurePlugins(cmd, timings)
	return env, nil
}
func runSiteBuild(env *siteBuildEnv, outputDir string, timings *build.Timings, mc *build.MarkdownCache, logf func(string, ...any), summary io.Writer, pSnapDir string, pHeader *snapshot.Header) error {
	return executeSiteBuild(env.cfg, env.buildOpts(outputDir, timings, mc, logf, pSnapDir, pHeader), summary, func() *plugin.Registry { return env.reg }, map[bool]string{true: "after build"}[env.cfg.IsMultiLanguage()])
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
				cache, err = build.NewPackedMarkdownCache(devMarkdownCacheBytes, dir, "markdown-v1-"+hash, markdownDiskCacheBytes)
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
		if err := cache.PruneDiskIfNeeded(); err != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "huan: cache maintenance: %v\n", err)
		}
		return nil
	})
}
func commandCacheDir(cmd *cobra.Command) string {
	dir := flagStr(cmd, "cacheDir")
	if dir == "" {
		if home := plugin.HuanHome(); home != "" {
			dir = filepath.Join(home, "cache")
		} else {
			return ""
		}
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
		sum, err := cachedFileSHA256(soPath)
		if err != nil {
			return nil, fmt.Errorf("hash plugin %q: %w", p.Name(), err)
		}
		ids = append(ids, snapshot.PluginID{Name: p.Name(), Hash: sum})
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i].Name < ids[j].Name })
	return ids, nil
}
func buildSnapshotParams(includeDrafts, includeFuture, includeExpired bool, baseURLOverride string, minifyOverride *bool) snapshot.Params {
	p := snapshot.Params{IncludeDrafts: includeDrafts, IncludeFuture: includeFuture, IncludeExpired: includeExpired, BaseURLOverride: baseURLOverride, StrictI18N: os.Getenv("HUAN_STRICT_I18N")}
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
		ForceFull: flagBool(cmd, "full"), NoCache: flagBool(cmd, "noCache"), ParallelLanguages: parallel,
		CleanDisabled: !cfg.ShouldCleanPublishDir(), OutputIsSource: resolve(outputDir) == resolve(sourceDir), ThemeHooks: hasThemeHooks,
		NonIncrementalPlugin: build.NonIncrementalOutputPlugin(reg), ImageProcessor: reg != nil && len(plugin.Find[image.ImageProcessor](reg)) > 0,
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
func startBuildSnapshot(cmd *cobra.Command, timings *build.Timings, in buildSnapshotInput) *buildSnapshot {
	if snapshotFlagsDisable(cmd) {
		return nil
	}
	if in.parallel {
		return &buildSnapshot{cmd: cmd, timings: timings, disabled: snapshot.ReasonParallelLanguages}
	}
	var bs *buildSnapshot
	_ = timings.Measure("cli", "snapshot open", func() error {
		h, err := snapshotHeader(in.cfg, in.reg, fallback(in.pluginsDir, plugin.DirFromSource(in.sourceDir)), in.params)
		if err != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "huan: build snapshot disabled: %v\n", err)
			return nil
		}
		blockers := snapshotBlockers(cmd, in.cfg, in.reg, in.themeMgr, in.sourceDir, in.outputDir, in.parallel)
		if r := snapshot.Decide(nil, nil, h, blockers, false, true); r.DisablesSnapshot() {
			bs = &buildSnapshot{cmd: cmd, timings: timings, disabled: r}
			return nil
		}
		root, pub := absOrClean(in.sourceDir), absOrClean(in.outputDir)
		dir := snapshot.Dir(root, pub)
		unlock, ok, lerr := snapshot.Lock(dir)
		if lerr != nil || !ok {
			fmt.Fprintf(cmd.ErrOrStderr(), "huan: snapshot lock %s not acquired (err=%v); building full without a snapshot\n", dir, lerr)
			bs = &buildSnapshot{cmd: cmd, timings: timings, disabled: snapshot.ReasonLocked}
			return nil
		}
		prevHdr, loadErr := build.ReadPersistentHeader(dir)
		var prevSnap *snapshot.Snapshot
		if prevHdr != nil {
			prevSnap = &snapshot.Snapshot{Header: *prevHdr}
		}
		outInfo, statErr := os.Stat(pub)
		reason := snapshot.Decide(prevSnap, loadErr, h, blockers, snapshot.InProgress(dir), statErr == nil && outInfo.IsDir())
		if reason == "" {
			reason = snapshot.ReasonNoSnapshot
		}
		if err := snapshot.MarkInProgress(dir); err != nil {
			unlock()
			bs = &buildSnapshot{cmd: cmd, timings: timings, disabled: snapshot.ReasonUnreadable}
			return nil
		}
		logger := observability.NewLoggerWithWriter("", cmd.ErrOrStderr())
		logger.Log("snapshot_mode", observability.EventPoint, map[string]any{"mode": "full", "reason": string(reason)})
		bs = &buildSnapshot{cmd: cmd, timings: timings, dir: dir, hdr: h, reason: reason, unlock: unlock, logger: logger}
		return nil
	})
	return bs
}
func finishSnapshot(snap *buildSnapshot, buildErr *error) {
	if r := recover(); r != nil {
		snap.Finish(fmt.Errorf("build panicked: %v", r))
		panic(r)
	}
	snap.Finish(*buildErr)
}
func (bs *buildSnapshot) Disabled() bool { return bs == nil || bs.disabled != "" }
func (bs *buildSnapshot) Finish(buildErr error) {
	if bs == nil || bs.finished {
		return
	}
	bs.finished = true
	if bs.unlock != nil {
		defer bs.unlock()
		bs.unlock = nil
	}
	if bs.disabled != "" {
		if buildErr == nil {
			fmt.Fprintf(bs.cmd.OutOrStdout(), "Snapshot: disabled reason=%s\n", fallback(string(bs.disabled), "-"))
		}
		return
	}
	if buildErr != nil {
		return
	}
	if bs.dir != "" {
		if err := snapshot.ClearInProgress(bs.dir); err != nil {
			fmt.Fprintf(bs.cmd.ErrOrStderr(), "huan: build snapshot not saved: %v\n", err)
		}
	}
	fmt.Fprintf(bs.cmd.OutOrStdout(), "Snapshot: mode=full reason=%s written=0 skipped=0 removed=0\n", fallback(string(bs.reason), "-"))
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
		cleanEnv := *env
		if reg, err := newPluginRegistry(env.cfg, env.sourceDir, env.pluginsDir); err == nil {
			cleanEnv.reg, cleanEnv.themeMgr = reg, initThemeManager(env.cfg, reg, io.Discard)
		}
		return runSiteBuild(&cleanEnv, dir, nil, nil, func(string, ...any) {}, io.Discard, "", nil)
	}
}
func verifyAgainstFull(publishDir string, runFull func(dir string) error, presenceOnly map[string]bool, snapshotDir string, out io.Writer) error {
	tmp, err := os.MkdirTemp("", "huan-verify-*")
	if err != nil {
		return fmt.Errorf("verify: create temp dir: %w", err)
	}
	defer os.RemoveAll(tmp)
	var diff snapshot.TreeDiff
	step(&err, "verify: clean full build", func() error { return runFull(tmp) })
	step(&err, "verify", func() (e error) { diff, e = snapshot.CompareTrees(publishDir, tmp, presenceOnly); return })
	if err != nil {
		return err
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
	addFlags(cmd,
		flagSpec{"port", "", "port to serve on", "1313"}, flagSpec{"bind", "", "interface to bind", "127.0.0.1"},
		flagSpec{"adminDev", "", "admin UI Vite dev server URL (e.g. http://localhost:5173) for hot reload", ""},
		flagSpec{"disableLiveReload", "", "disable browser auto-refresh", false}, flagSpec{"disableWatch", "", "do not watch files for changes", false},
		flagSpec{"debounce", "", "file change debounce delay", 400 * time.Millisecond},
	)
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
	var (
		cfg          *config.Config
		token, tmp   string
		fromEnv, req bool
		err          error
	)
	step(&err, "load config", func() error {
		return startupTimings.Measure("cli", "config preparation", func() (e error) { cfg, e = config.Load(sourceDir); return })
	})
	step(&err, "", func() error {
		req = cfg.Admin.RequireTokenEnabled()
		token, fromEnv = admin.ResolveToken()
		return admin.CheckBindSafety(bind, token, req)
	})
	step(&err, "generate admin token", func() (e error) {
		if !req {
			admin.PrintAuthDisabledNotice()
		} else if !fromEnv {
			if token, e = admin.GenerateToken(); e == nil {
				admin.MustPrintAutoGeneratedToken(token, true)
			}
		}
		return e
	})
	step(&err, "mkdtemp", func() (e error) { tmp, e = os.MkdirTemp("", "huan-dev-*"); return })
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp); _ = os.RemoveAll(tmp + ".next") }()
	browserHost := map[bool]string{false: bind, true: "localhost"}[bind == "0.0.0.0" || bind == "::"]
	devBaseURL, lrURL := "http://"+browserHost+":"+port+"/", ""
	var hub *dev.LiveReloadHub
	if !disableLR {
		lrURL, hub = "ws://"+browserHost+":"+port+"/livereload", dev.NewHub()
	}
	logf := func(format string, a ...any) { fmt.Printf(format, a...) }
	buildOpts := build.Options{
		Timings: startupTimings, MarkdownCache: commandMarkdownCache(cmd, startupTimings), SourceDir: sourceDir, OutputDir: tmp,
		IncludeDrafts: includeDrafts, InjectLiveReload: !disableLR, LiveReloadURL: lrURL, BaseURLOverride: devBaseURL, Logf: logf,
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
		cmd: cmd, liveDir: tmp, nextDir: tmp + ".next", swapper: &swapper,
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
		devStartHook(gate, tmp)
	}
	var watcherWG sync.WaitGroup
	queue := dev.NewRebuildQueue(func(paths []string) {
		gen := gate.Dirty()
		if !dev.MarkdownOnlyChanges(sourceDir, paths) {
			buildOpts.MarkdownCache.Clear()
		}
		fmt.Println("[watch] change detected, rebuilding...")
		start, opts := time.Now(), buildOpts
		opts.Timings = commandTimings(cmd)
		before := opts.MarkdownCache.Stats()
		rebuildErr := func() (e error) {
			defer func() { reportTimings(cmd, opts.Timings, "rebuild total", start, e) }()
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
		fmt.Printf("[watch] markdown cache: %d hits, %d misses, %.1f MiB\n[watch] rebuild complete in %v\n", after.Hits-before.Hits, after.Misses-before.Misses, float64(after.Bytes)/(1<<20), time.Since(start))
		if gate.Open(gen) && hub != nil {
			hub.BroadcastReload()
		}
	})
	defer func() { cancel(); queue.Close(); watcherWG.Wait(); queue.Wait(); swapper.Wait() }()
	if !flagBool(cmd, "disableWatch") {
		debounce, _ := cmd.Flags().GetDuration("debounce")
		wOpts := dev.WatcherOptions{SourceDir: sourceDir, Debounce: debounce, OnChanges: queue.Submit, OnDirty: func() { gate.Dirty() }, Logf: logf, IgnoreDirs: []string{".huan"}}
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
		Cfg: cfg, SourceDir: sourceDir, Rebuild: func() { gate.Dirty(); queue.Submit(nil) }, ServeURL: devBaseURL, BindAddr: bind,
		Token: token, RequireToken: req, MemoryDir: filepath.Join(sourceDir, "memory", "daily"), PluginManager: adminPluginMgr, ThemeManager: themeMgr,
	})
	if adminDevURL := flagStr(cmd, "adminDev"); adminDevURL != "" {
		fmt.Printf("Admin UI dev mode: proxying to %s\n", adminDevURL)
		adminHandler = dev.NewAdminDevProxy(adminDevURL, adminHandler)
	}
	return dev.New(dev.ServerOptions{OutputDir: tmp, Bind: bind, Port: port, Hub: hub, AdminHandler: adminHandler, Gate: gate, Logf: logf}).Run(ctx)
}

func (r *devRebuilder) useEngine() bool {
	return !snapshotFlagsDisable(r.cmd) && !flagBool(r.cmd, "full")
}
func (r *devRebuilder) startup(opts build.Options) error {
	if r.useEngine() {
		r.engine = build.NewIncrementalEngine(opts)
		opts.Engine = r.engine
	}
	return r.buildInto(opts, r.liveDir)
}
func (r *devRebuilder) safeRebuild(opts build.Options) error { return r.safeRebuildPaths(opts, nil) }
func (r *devRebuilder) safeRebuildPaths(opts build.Options, paths []string) (err error) {
	defer r.recoverPanic(&err)
	if r.useEngine() && r.engine != nil && len(paths) > 0 {
		if handled, _, err := r.engine.TryIncremental(paths); handled {
			if err != nil {
				r.engine.Reset()
			}
			return err
		}
	}
	_ = os.RemoveAll(r.nextDir)
	if r.useEngine() {
		if r.engine == nil {
			r.engine = build.NewIncrementalEngine(opts)
		}
		opts.Engine = r.engine
	}
	if err = r.buildInto(opts, r.nextDir); err == nil {
		err = opts.Timings.Measure("cli", "directory swap", func() error { return r.swapper.Swap(r.liveDir, r.nextDir) })
	}
	if err == nil {
		r.engine.RebindOutputDir(r.liveDir)
	} else {
		_ = os.RemoveAll(r.nextDir)
		r.engine.Reset()
	}
	return err
}
func (r *devRebuilder) recoverPanic(err *error) {
	if v := recover(); v != nil {
		r.engine.Reset()
		fmt.Fprintf(r.cmd.ErrOrStderr(), "huan: rebuild panic: %v\n%s", v, debug.Stack())
		*err = fmt.Errorf("rebuild panicked: %v", v)
	}
}
func (r *devRebuilder) buildInto(opts build.Options, dir string) (err error) {
	opts.OutputDir = dir
	defer r.recoverPanic(&err)
	return r.runBuild(opts)
}
