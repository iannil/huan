package main

// build_snapshot.go: the `build` command's side of incremental builds. It
// fingerprints the build environment (snapshotHeader), gathers the facts that
// rule out incremental mode (snapshotBlockers), opens the snapshot session
// (openBuildSnapshot) and finishes it after the image pipeline. A snapshot
// problem never fails the command: it only degrades to a full build.

import (
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"

	"github.com/iannil/huan/internal/build"
	"github.com/iannil/huan/internal/build/snapshot"
	"github.com/iannil/huan/internal/config"
	"github.com/iannil/huan/internal/image"
	"github.com/iannil/huan/internal/observability"
	"github.com/iannil/huan/internal/plugin"
	"github.com/iannil/huan/internal/theme"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

// snapshotHeader fingerprints everything outside content that affects output.
func snapshotHeader(cfg *config.Config, reg *plugin.Registry, pluginsDir string, p snapshot.Params) (snapshot.Header, error) {
	plugins, err := snapshotPluginIDs(reg, pluginsDir)
	if err != nil {
		return snapshot.Header{}, err
	}
	return snapshotHeaderWithPlugins(cfg, plugins, p)
}

// snapshotHeaderWithPlugins is snapshotHeader for plugin identities the
// caller already computed (dev reuses them across rebuilds).
func snapshotHeaderWithPlugins(cfg *config.Config, plugins []snapshot.PluginID, p snapshot.Params) (snapshot.Header, error) {
	exe, err := executableHash()
	if err != nil {
		return snapshot.Header{}, fmt.Errorf("hash executable: %w", err)
	}
	configHash, err := snapshotConfigHash(cfg)
	if err != nil {
		return snapshot.Header{}, err
	}
	return snapshot.Header{
		Format:     snapshot.FormatVersion,
		Executable: exe,
		Plugins:    plugins,
		ConfigHash: configHash,
		Params:     p,
	}, nil
}

// snapshotPluginIDs lists every registered plugin sorted by name, each
// identified by the content hash of its .so. The build registry holds only
// plugins loaded from .so files (plugin.NewRegistryFromConfig), but it does
// not keep the path each one was loaded from, so the file is found again with
// plugin.Loader.Resolve(plugin.SoFileName(Name())). A plugin whose file cannot
// be found that way is an error: a header that cannot see a plugin swap must
// not allow an incremental build.
func snapshotPluginIDs(reg *plugin.Registry, pluginsDir string) ([]snapshot.PluginID, error) {
	if reg == nil {
		return nil, nil
	}
	loader := plugin.NewLoader(pluginsDir)
	all := reg.All()
	ids := make([]snapshot.PluginID, 0, len(all))
	for _, p := range all {
		soFile := plugin.SoFileName(p.Name())
		path := loader.Resolve(soFile)
		if path == "" {
			return nil, fmt.Errorf("plugin %q: cannot identify its .so (no %s in $HUAN_HOME/plugins or %s)", p.Name(), soFile, pluginsDir)
		}
		sum, err := fileSHA256(path)
		if err != nil {
			return nil, fmt.Errorf("hash plugin %q: %w", p.Name(), err)
		}
		ids = append(ids, snapshot.PluginID{Name: p.Name(), Hash: sum})
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i].Name < ids[j].Name })
	return ids, nil
}

// snapshotConfigHash hashes the loaded, environment-expanded config. yaml.v3
// (the library config.Load decodes with) emits struct fields in declaration
// order and map keys sorted, inline maps included, so equal configs always
// serialize to equal bytes. Config has no func or channel fields. yaml.v3
// panics on an inline-map key that collides with a struct field; that only
// disables the snapshot.
func snapshotConfigHash(cfg *config.Config) (h snapshot.Hash, err error) {
	defer func() {
		if r := recover(); r != nil {
			h, err = snapshot.Hash{}, fmt.Errorf("serialize config: %v", r)
		}
	}()
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return snapshot.Hash{}, fmt.Errorf("serialize config: %w", err)
	}
	return sha256.Sum256(data), nil
}

// buildSnapshotParams collects the build parameters that influence output.
func buildSnapshotParams(includeDrafts, includeFuture, includeExpired bool, baseURLOverride string, minifyOverride *bool) snapshot.Params {
	p := snapshot.Params{
		IncludeDrafts:   includeDrafts,
		IncludeFuture:   includeFuture,
		IncludeExpired:  includeExpired,
		BaseURLOverride: baseURLOverride,
		StrictI18N:      os.Getenv("HUAN_STRICT_I18N"),
	}
	if minifyOverride != nil {
		p.MinifyOverride = strconv.FormatBool(*minifyOverride)
	}
	return p
}

// snapshotBlockers gathers the facts that rule out incremental mode.
func snapshotBlockers(cmd *cobra.Command, cfg *config.Config, reg *plugin.Registry, themeMgr *theme.Manager, sourceDir, outputDir string, parallel bool) snapshot.Blockers {
	forceFull, _ := cmd.Flags().GetBool("full")
	noCache, _ := cmd.Flags().GetBool("noCache")
	b := snapshot.Blockers{
		ForceFull:            forceFull,
		NoCache:              noCache,
		ParallelLanguages:    parallel,
		CleanDisabled:        !cfg.ShouldCleanPublishDir(),
		OutputIsSource:       sameResolvedDir(outputDir, sourceDir),
		ThemeHooks:           activeThemeHasHooks(themeMgr),
		NonIncrementalPlugin: build.NonIncrementalOutputPlugin(reg),
	}
	if reg != nil {
		b.ImageProcessor = len(plugin.Find[image.ImageProcessor](reg)) > 0
	}
	return b
}

// activeThemeHasHooks reports whether the active theme implements theme hooks.
func activeThemeHasHooks(m *theme.Manager) bool {
	if m == nil {
		return false
	}
	tp := m.Active()
	if tp == nil {
		return false
	}
	_, ok := tp.(theme.ThemeHooks)
	return ok
}

// sameResolvedDir reports whether a and b name the same directory. It is the
// notion of pipeline_setup.go's sameDir, plus symlink resolution when both
// paths exist.
func sameResolvedDir(a, b string) bool {
	return resolvedDir(a) == resolvedDir(b)
}

func resolvedDir(p string) string {
	abs := absOrClean(p)
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved
	}
	return abs
}

func absOrClean(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return filepath.Clean(p)
}

// snapshotFlagsDisable reports whether --noCache or --noSnapshot turns the
// build snapshot off: no session is opened and nothing is printed.
func snapshotFlagsDisable(cmd *cobra.Command) bool {
	noCache, _ := cmd.Flags().GetBool("noCache")
	noSnapshot, _ := cmd.Flags().GetBool("noSnapshot")
	return noCache || noSnapshot
}

// openBuildSnapshot returns nil when --noCache or --noSnapshot is set or
// languages build in parallel; otherwise it opens the session stored under
// the project root.
func openBuildSnapshot(cmd *cobra.Command, sourceDir, outputDir string, h snapshot.Header, b snapshot.Blockers) *snapshot.Session {
	if snapshotFlagsDisable(cmd) || b.NoCache || b.ParallelLanguages {
		return nil
	}
	root, pub := absOrClean(sourceDir), absOrClean(outputDir)
	errOut := cmd.ErrOrStderr()
	return snapshot.Open(snapshot.SessionOptions{
		Dir:        snapshot.Dir(root, pub),
		PublishDir: pub,
		Header:     h,
		Blockers:   b,
		Logf: func(format string, args ...any) {
			fmt.Fprintf(errOut, "huan: %s\n", fmt.Sprintf(format, args...))
		},
	})
}

// printSnapshotSummary prints the one-line snapshot summary of a build.
func printSnapshotSummary(w io.Writer, s *snapshot.Session) {
	if s == nil {
		return
	}
	if s.Disabled() {
		printSnapshotDisabled(w, s.Reason())
		return
	}
	st := s.Stats()
	mode, reason := snapshotModeReason(s)
	fmt.Fprintf(w, "Snapshot: mode=%s reason=%s written=%d skipped=%d removed=%d\n",
		mode, reason, st.Written, st.Skipped, st.Removed)
}

// printSnapshotDisabled prints the one line a build without a snapshot
// prints in place of the summary.
func printSnapshotDisabled(w io.Writer, reason snapshot.Reason) {
	code := string(reason)
	if code == "" {
		code = "-"
	}
	fmt.Fprintf(w, "Snapshot: disabled reason=%s\n", code)
}

// snapshotModeReason returns the session's mode and reason code ("-" when
// there is none).
func snapshotModeReason(s *snapshot.Session) (mode, reason string) {
	mode, reason = "full", string(s.Reason())
	if s.Incremental() {
		mode, reason = "incremental", "-"
	}
	if reason == "" {
		reason = "-"
	}
	return mode, reason
}

// buildSnapshot is the snapshot session of one `build` run together with
// what it needs to finish and report. A nil *buildSnapshot means no session
// and no output; its methods are then no-ops. When disabled is set the build
// runs exactly as without a session (session, if any, is only finished to
// release it) and Finish prints one "Snapshot: disabled" line.
type buildSnapshot struct {
	cmd      *cobra.Command
	timings  *build.Timings
	session  *snapshot.Session
	logger   *observability.Logger
	disabled snapshot.Reason // non-empty: no snapshot for this build
}

// buildSnapshotInput is everything startBuildSnapshot needs from runBuild.
type buildSnapshotInput struct {
	cfg        *config.Config
	reg        *plugin.Registry
	themeMgr   *theme.Manager
	pluginsDir string // --plugins value; "" means <source>/plugins
	sourceDir  string
	outputDir  string
	params     snapshot.Params
	parallel   bool // languages build in parallel
}

// startBuildSnapshot opens the session of one build, or returns nil when the
// build runs without one and prints nothing about it (--noCache,
// --noSnapshot, or a header that cannot be computed — the latter with one
// warning). Parallel languages and a disabled session run without a session
// too, but report it in one "Snapshot: disabled" line.
func startBuildSnapshot(cmd *cobra.Command, timings *build.Timings, in buildSnapshotInput) *buildSnapshot {
	if snapshotFlagsDisable(cmd) {
		return nil
	}
	if in.parallel {
		return &buildSnapshot{cmd: cmd, timings: timings, disabled: snapshot.ReasonParallelLanguages}
	}
	pluginsDir := in.pluginsDir
	if pluginsDir == "" {
		pluginsDir = plugin.DirFromSource(in.sourceDir)
	}
	var session *snapshot.Session
	_ = timings.Measure("cli", "snapshot open", func() error {
		h, err := snapshotHeader(in.cfg, in.reg, pluginsDir, in.params)
		if err != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "huan: build snapshot disabled: %v\n", err)
			return nil
		}
		b := snapshotBlockers(cmd, in.cfg, in.reg, in.themeMgr, in.sourceDir, in.outputDir, in.parallel)
		session = openBuildSnapshot(cmd, in.sourceDir, in.outputDir, h, b)
		return nil
	})
	if session == nil {
		return nil
	}
	bs := &buildSnapshot{
		cmd:     cmd,
		timings: timings,
		session: session,
		logger:  observability.NewLoggerWithWriter("", cmd.ErrOrStderr()),
	}
	if session.Disabled() {
		// Today's behavior: no session in the build, no structured events.
		bs.disabled = session.Reason()
		if bs.disabled == "" {
			bs.disabled = snapshot.ReasonUnreadable
		}
		return bs
	}
	mode, reason := snapshotModeReason(session)
	bs.logger.Log("snapshot_mode", observability.EventPoint, map[string]any{
		"mode":      mode,
		"reason":    reason,
		"untrusted": session.Stats().Untrusted,
	})
	return bs
}

// finishSnapshot is runBuild's deferred end of the session; it must itself
// be the deferred call (defer finishSnapshot(snap, &buildErr)) so recover
// works. During a panic the named result is still nil, so the panic is
// passed to Finish as an error (nothing is saved, the in-progress marker
// stays) and then re-raised.
func finishSnapshot(snap *buildSnapshot, buildErr *error) {
	if r := recover(); r != nil {
		snap.Finish(fmt.Errorf("build panicked: %v", r))
		panic(r)
	}
	snap.Finish(*buildErr)
}

// Session returns the session to pass in build.Options.Snapshot: nil when
// the build runs without one.
func (bs *buildSnapshot) Session() *snapshot.Session {
	if bs == nil || bs.disabled != "" {
		return nil
	}
	return bs.session
}

// Finish ends the session with the build result and, on success, prints the
// summary line (or the disabled line). A Finish error is only a warning: the
// command's result stays.
func (bs *buildSnapshot) Finish(buildErr error) {
	if bs == nil {
		return
	}
	if bs.disabled != "" {
		if bs.session != nil {
			_ = bs.session.Finish(buildErr) // saves nothing; releases the session
		}
		if buildErr == nil {
			printSnapshotDisabled(bs.cmd.OutOrStdout(), bs.disabled)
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
		printSnapshotSummary(bs.cmd.OutOrStdout(), bs.session)
	}
}
