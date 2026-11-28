package main

// dev_rebuild.go: where `huan dev` builds. Every rebuild runs under the
// dev request gate (internal/dev.Gate, wired in dev.go); this file only
// decides the output path. dev keeps an in-memory snapshot chain: after a
// build that ended with a saved snapshot, the next rebuild may update the
// served directory in place, skipping unchanged files. Otherwise it builds a
// fresh directory and swaps it in, as dev always did.
//
// A failed in-place rebuild may leave the served directory partly updated.
// That is acceptable only because the gate then serves 503 until the next
// successful rebuild, which takes the full path (prev is nil after a failure).

import (
	"errors"
	"fmt"
	"os"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/iannil/huan/internal/build"
	"github.com/iannil/huan/internal/build/snapshot"
	"github.com/iannil/huan/internal/config"
	"github.com/iannil/huan/internal/dev"
	"github.com/iannil/huan/internal/plugin"
	"github.com/iannil/huan/internal/theme"
	"github.com/spf13/cobra"
)

// devStartHook, when set by a test, receives the dev gate and the served
// directory after the startup build succeeded and before the server starts.
// It is nil in production.
var devStartHook func(gate *dev.Gate, liveDir string)

// devRebuilder owns dev's in-memory snapshot chain. Its methods run serially:
// startup before the rebuild queue exists, rebuild only from the queue's
// callback, which RebuildQueue never runs concurrently.
type devRebuilder struct {
	cmd           *cobra.Command
	sourceDir     string
	liveDir       string // the served directory (dev's tmpDir)
	nextDir       string // where a full rebuild builds before the swap
	pluginsDir    string // --plugins value; "" means <source>/plugins
	reg           *plugin.Registry
	themeMgr      *theme.Manager
	includeDrafts bool
	injectLR      bool
	lrURL         string
	baseURL       string // dev's BaseURLOverride
	swapper       *build.BuildDirSwapper
	runBuild      func(build.Options) error // build + image step

	// prev is the snapshot of the served directory, or nil when the last
	// build did not end with a saved result.
	prev     *snapshot.Snapshot
	lastWarn string

	// pluginIDs caches the plugin identities of the header; pluginStamp is
	// the stat of the registered plugins' .so files they were computed from.
	pluginIDs   []snapshot.PluginID
	pluginStamp string
}

// devPluginStampRacy is how recent a .so file's mtime may be before its stat
// no longer vouches for its content (one coarse timestamp tick).
const devPluginStampRacy = 2 * time.Second

// devSessionInputs is the header and blockers of one build; ok is false when
// the build runs without a snapshot session.
type devSessionInputs struct {
	header   snapshot.Header
	blockers snapshot.Blockers
	ok       bool
}

// startup builds the served directory directly (no swap), with the full
// path's session, so the first rebuild can already run in place.
func (r *devRebuilder) startup(opts build.Options) error {
	in := r.sessionInputs(opts.Timings)
	r.prev = nil
	return r.buildInto(opts, r.liveDir, r.openSession(in, r.liveDir, nil))
}

// safeRebuild is rebuild for the queue callback: a panic anywhere in it
// becomes the error "rebuild panicked: <value>" and is handled like a failed
// rebuild (prev is dropped), so it neither kills dev nor leaves the
// RebuildQueue's running flag stuck.
func (r *devRebuilder) safeRebuild(opts build.Options) (err error) {
	defer r.recoverPanic(&err)
	return r.rebuild(opts)
}

// recoverPanic must itself be the deferred call so recover sees the panic.
func (r *devRebuilder) recoverPanic(err *error) {
	v := recover()
	if v == nil {
		return
	}
	r.prev = nil
	fmt.Fprintf(r.cmd.ErrOrStderr(), "huan: rebuild panic: %v\n%s", v, debug.Stack())
	*err = fmt.Errorf("rebuild panicked: %v", v)
}

// runBuildSafe runs the build and image step with a panic turned into an
// error, so buildInto still finishes the session with it.
func (r *devRebuilder) runBuildSafe(opts build.Options) (err error) {
	defer r.recoverPanic(&err)
	return r.runBuild(opts)
}

// rebuild runs one watch or manual rebuild. opts is dev's build options with
// this rebuild's timings; rebuild sets OutputDir and Snapshot.
func (r *devRebuilder) rebuild(opts build.Options) error {
	in := r.sessionInputs(opts.Timings)
	if in.ok && r.prev != nil && !in.blockers.ForceFull {
		session := r.openSession(in, r.liveDir, r.prev)
		if session.Incremental() {
			return r.buildInto(opts, r.liveDir, session)
		}
		// Nothing was built; Finish only ends the session.
		_ = session.Finish(errors.New("not incremental"))
	}
	r.prev = nil
	return r.rebuildFull(opts, in)
}

// rebuildFull builds into nextDir and swaps it in. Snapshot entries are
// relative to the publish root and renames keep file mtimes, so the result
// recorded for nextDir stays valid for the served directory.
func (r *devRebuilder) rebuildFull(opts build.Options, in devSessionInputs) error {
	_ = os.RemoveAll(r.nextDir)
	err := r.buildInto(opts, r.nextDir, r.openSession(in, r.nextDir, nil))
	if err == nil {
		err = opts.Timings.Measure("cli", "directory swap", func() error { return r.swapper.Swap(r.liveDir, r.nextDir) })
	}
	if err != nil {
		_ = os.RemoveAll(r.nextDir)
		r.prev = nil
	}
	return err
}

// buildInto runs the build and image step into dir with session (nil for
// none), finishes the session and records its result as prev.
func (r *devRebuilder) buildInto(opts build.Options, dir string, session *snapshot.Session) error {
	opts.OutputDir = dir
	opts.Snapshot = session
	err := r.runBuildSafe(opts)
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

// openSession opens a memory-only session publishing into dir, or returns
// nil when the build runs without one.
func (r *devRebuilder) openSession(in devSessionInputs, dir string, prev *snapshot.Snapshot) *snapshot.Session {
	if !in.ok {
		return nil
	}
	errOut := r.cmd.ErrOrStderr()
	return snapshot.Open(snapshot.SessionOptions{
		Dir:        "",
		PublishDir: dir,
		Header:     in.header,
		Blockers:   in.blockers,
		Prev:       prev,
		Logf: func(format string, args ...any) {
			fmt.Fprintf(errOut, "huan: %s\n", fmt.Sprintf(format, args...))
		},
	})
}

// sessionInputs recomputes the header and blockers from a freshly loaded
// config. With --noCache or --noSnapshot, without a plugin registry (as
// `build` does), or when the config or header cannot be computed, the build
// runs without a session (every rebuild then builds nextDir and swaps); a
// config error is left for the build itself to report.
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
		pluginsDir := r.pluginsDir
		if pluginsDir == "" {
			pluginsDir = plugin.DirFromSource(r.sourceDir)
		}
		h, err := r.headerFor(cfg, pluginsDir)
		if err != nil {
			r.warnOnce(fmt.Sprintf("huan: dev snapshot disabled: %v", err))
			return nil
		}
		r.lastWarn = ""
		in = devSessionInputs{
			header:   h,
			blockers: snapshotBlockers(r.cmd, cfg, r.reg, r.themeMgr, r.sourceDir, r.liveDir, false),
			ok:       true,
		}
		return nil
	})
	return in
}

// headerFor is snapshotHeader with the plugin identities computed once
// and reused while the registered plugins and the stat of their .so files
// stay the same. The registry is shared with the admin API, which can load,
// unload and reload plugins while dev runs, so the identities are never
// trusted blindly. The config hash is recomputed every time.
func (r *devRebuilder) headerFor(cfg *config.Config, pluginsDir string) (snapshot.Header, error) {
	stamp := devPluginStamp(r.reg, pluginsDir)
	if stamp == "" || stamp != r.pluginStamp {
		ids, err := snapshotPluginIDs(r.reg, pluginsDir)
		if err != nil {
			r.pluginIDs, r.pluginStamp = nil, ""
			return snapshot.Header{}, err
		}
		r.pluginIDs, r.pluginStamp = ids, stamp
	}
	return snapshotHeaderWithPlugins(cfg, r.pluginIDs, r.snapshotParams())
}

// devPluginStamp describes the registered plugins by name and by the path,
// size and mtime of the .so file snapshotPluginIDs would hash. It is "" (no
// reuse) when a file cannot be found or stat'ed, or was modified so recently
// that its stat does not vouch for its content.
func devPluginStamp(reg *plugin.Registry, pluginsDir string) string {
	if reg == nil {
		return "-"
	}
	loader := plugin.NewLoader(pluginsDir)
	all := reg.All()
	lines := make([]string, 0, len(all))
	recent := time.Now().Add(-devPluginStampRacy)
	for _, p := range all {
		path := loader.Resolve(plugin.SoFileName(p.Name()))
		if path == "" {
			return ""
		}
		info, err := os.Stat(path)
		if err != nil || !info.ModTime().Before(recent) {
			return ""
		}
		lines = append(lines, p.Name()+"\x00"+path+"\x00"+strconv.FormatInt(info.Size(), 10)+"\x00"+strconv.FormatInt(info.ModTime().UnixNano(), 10))
	}
	sort.Strings(lines)
	return "plugins\n" + strings.Join(lines, "\n")
}

// snapshotParams are dev's build parameters that influence output.
func (r *devRebuilder) snapshotParams() snapshot.Params {
	p := buildSnapshotParams(r.includeDrafts, false, false, r.baseURL, nil)
	p.InjectLiveReload = r.injectLR
	p.LiveReloadURL = r.lrURL
	return p
}

// warnOnce prints msg unless it is the warning printed last.
func (r *devRebuilder) warnOnce(msg string) {
	if msg == r.lastWarn {
		return
	}
	r.lastWarn = msg
	fmt.Fprintln(r.cmd.ErrOrStderr(), msg)
}
