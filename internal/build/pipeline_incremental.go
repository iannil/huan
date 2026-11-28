package build

// pipeline_incremental.go: wiring of the snapshot session (Options.Snapshot)
// and the incremental output-hook contract into the pipeline. Other pipeline
// files only hold the call sites.
//
// Per language the order is fixed (see copyStaticAndFinalize):
//
//	static copy → removeStaleOutput → hooks → scanOutputAfterHooks → asset gates
//
// With Options.Snapshot == nil every helper here is a no-op and the build
// behaves exactly as before.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/iannil/huan/internal/build/snapshot"
	"github.com/iannil/huan/internal/plugin"
	pkgplugin "github.com/iannil/huan/pkg/plugin"
)

// NonIncrementalOutputPlugin returns the name of the first registered plugin
// that post-processes output without implementing IncrementalPostBuildHook.
func NonIncrementalOutputPlugin(reg *plugin.Registry) string {
	if reg == nil {
		return ""
	}
	for _, h := range reg.All() {
		if _, ok := h.(pkgplugin.IncrementalPostBuildHook); ok {
			continue
		}
		_, isHook := h.(Hook)
		_, isPostBuild := h.(pkgplugin.PostBuildHook)
		if isHook || isPostBuild {
			return h.Name()
		}
	}
	return ""
}

// snapshotIncremental reports whether this build may skip unchanged output.
func (p *pipeline) snapshotIncremental() bool {
	return p.snap != nil && p.opts.Snapshot.Incremental()
}

// snapshotAllowsClean reports whether cleanPublishDir may run: only without
// a session or when the session builds full. An incremental build keeps the
// previous output and removes stale files itself (removeStaleOutput).
func (p *pipeline) snapshotAllowsClean() bool {
	return p.opts.Snapshot == nil || !p.opts.Snapshot.Incremental()
}

// bindSnapshot obtains this language's session. It runs first in
// setupTemplatesAndWriter, before the clean decision. A disabled session
// saves nothing, so this pipeline drops it and runs exactly as without a
// session (clean as today, hooks get Full, no recorder, no hashing). A
// language whose output dir lies outside the publish dir cannot be tracked:
// the session is invalidated and dropped the same way.
func (p *pipeline) bindSnapshot() {
	if p.opts.Snapshot == nil {
		return
	}
	if p.opts.Snapshot.Disabled() {
		p.opts.Snapshot = nil
		return
	}
	ls := p.opts.Snapshot.Lang(p.opts.snapshotLang, p.opts.OutputDir)
	if !ls.Tracked() {
		p.logf("  Snapshot:     output dir %s is outside the publish dir; building without a snapshot\n", p.opts.OutputDir)
		p.opts.Snapshot.Invalidate()
		p.opts.Snapshot = nil
		return
	}
	p.snap = ls
}

// attachSnapshot attaches the bound session to the writer. It must run
// after the writer is created and before anything is written.
func (p *pipeline) attachSnapshot() {
	if p.snap == nil {
		return
	}
	p.writer.SetRecorder(p.snap)
	if p.opts.Snapshot.Incremental() {
		p.logf("  Snapshot:     incremental (language %q)\n", p.opts.snapshotLang)
	} else {
		p.logf("  Snapshot:     full build (language %q, reason %s)\n", p.opts.snapshotLang, p.opts.Snapshot.Reason())
	}
}

// removeStaleOutput deletes this language's files the previous build wrote
// and this build did not. It runs before the hooks so they see the final
// core output; RemoveStale is a no-op outside incremental mode.
func (p *pipeline) removeStaleOutput() error {
	if p.snap == nil {
		return nil
	}
	return p.opts.Timings.Measure(p.timingScope, "snapshot/remove stale", func() error {
		removed, err := p.snap.RemoveStale()
		if len(removed) > 0 {
			p.logf("  Snapshot:     removed %d stale files\n", len(removed))
		}
		if err != nil {
			return fmt.Errorf("snapshot remove stale output: %w", err)
		}
		return nil
	})
}

// scanOutputAfterHooks records the final on-disk state of this language's
// output once every hook has run. It runs whenever a session exists, in
// full builds too, so the saved snapshot describes what is on disk.
func (p *pipeline) scanOutputAfterHooks() error {
	if p.snap == nil {
		return nil
	}
	return p.opts.Timings.Measure(p.timingScope, "snapshot/scan after hooks", func() error {
		if err := p.snap.ScanAfterHooks(); err != nil {
			return fmt.Errorf("snapshot scan output: %w", err)
		}
		return nil
	})
}

// invalidateOnBuildErrors refuses to save a snapshot after any recorded
// write failed or any page failed to render (Result.Errors > 0, spec 5.7).
// After a failed write the session already counts the new content as current
// while the old bytes may still be on disk, and the next build would skip
// them; a page that failed to render is missing from the output.
func (p *pipeline) invalidateOnBuildErrors() {
	if p.snap == nil {
		return
	}
	if n := p.writer.Failures(); n > 0 {
		p.logf("  Snapshot:     %d output writes failed; no snapshot will be saved\n", n)
		p.opts.Snapshot.Invalidate()
	}
	if n := p.result.Errors; n > 0 {
		p.logf("  Snapshot:     %d page errors; no snapshot will be saved\n", n)
		p.opts.Snapshot.Invalidate()
	}
}

// outputDelta is what an IncrementalPostBuildHook must process: everything
// (Full) unless this build is incremental.
func (p *pipeline) outputDelta() pkgplugin.OutputDelta {
	if !p.snapshotIncremental() {
		return pkgplugin.OutputDelta{Full: true}
	}
	changed, removed := p.snap.Delta()
	return pkgplugin.OutputDelta{Changed: changed, Removed: removed}
}

// runProcessOutput calls an incremental-capable output hook and hands the
// paths it reports as unsettled to the session. Collection-not-interruption:
// an error logs a warning and prevents the snapshot from being saved.
func (p *pipeline) runProcessOutput(h pkgplugin.IncrementalPostBuildHook) {
	delta := p.outputDelta()
	var report pkgplugin.OutputReport
	err := p.opts.Timings.Measure(p.timingScope, "static + finalize/hook "+h.Name(), func() error {
		var err error
		report, err = h.ProcessOutput(context.Background(), p.opts.OutputDir, delta)
		return err
	})
	if err != nil {
		p.logf("  WARN: hook %s ProcessOutput: %v\n", h.Name(), err)
		p.noteHookFailure()
	}
	if p.snap != nil && len(report.Unsettled) > 0 {
		p.snap.MarkUnsettled(report.Unsettled)
	}
}

// noteHookFailure tells the session a hook failed, so Finish saves nothing.
func (p *pipeline) noteHookFailure() {
	if p.opts.Snapshot != nil {
		p.opts.Snapshot.HookFailed()
	}
}

// outputHasFile is the asset gates' existence test for rel, a slash path
// relative to this language's output dir. An incremental build asks the
// session, because files of the previous build are still on disk; otherwise
// the file system is checked as before.
func (p *pipeline) outputHasFile(rel string) bool {
	if p.snapshotIncremental() {
		return p.snap.Present(rel)
	}
	info, err := os.Stat(filepath.Join(p.opts.OutputDir, filepath.FromSlash(rel)))
	return err == nil && !info.IsDir()
}

// registerSnapshotLanguages creates every language's session up front, so
// each language already knows the others' output dirs (their files are never
// taken as its own derived output, nor their dirs pruned) before the first
// language's hooks run.
func registerSnapshotLanguages(s *snapshot.Session, specs []languageSpec) {
	if s == nil || s.Disabled() {
		return
	}
	for i := range specs {
		s.Lang(specs[i].opts.snapshotLang, specs[i].opts.OutputDir)
	}
}

// detachSnapshot invalidates s and clears it from every language build, so a
// caller's Finish(nil) cannot save a snapshot that describes nothing.
func detachSnapshot(s *snapshot.Session, specs []languageSpec) {
	if s != nil {
		s.Invalidate()
	}
	for i := range specs {
		specs[i].opts.Snapshot = nil
	}
}
