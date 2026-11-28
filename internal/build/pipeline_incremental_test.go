package build

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/iannil/huan/internal/build/snapshot"
	iplugin "github.com/iannil/huan/internal/plugin"
	pkgplugin "github.com/iannil/huan/pkg/plugin"
)

// snapTestHeader is shared by every test session so consecutive builds of a
// fixture may run incrementally.
var snapTestHeader = snapshot.Header{Format: snapshot.FormatVersion, Executable: "test"}

func snapQuietLogf(string, ...any) {}

// snapWriteSite is writeSite (two posts) plus one static file.
func snapWriteSite(t *testing.T) (srcDir, outDir string) {
	t.Helper()
	srcDir, outDir = writeSite(t)
	writeFile(t, srcDir, filepath.Join("static", "css", "site.css"), "body{}")
	return srcDir, outDir
}

// snapWriteBilingualSite writes a zh-cn (default, publish root) + en (/en)
// site: one post with an English sidecar, one Chinese-only post and one
// shared static file.
func snapWriteBilingualSite(t *testing.T) (srcDir, outDir string) {
	t.Helper()
	srcDir = t.TempDir()
	outDir = filepath.Join(srcDir, "docs")
	writeFile(t, srcDir, "huan.yaml", `
baseURL: https://example.com/
title: Test
languageCode: zh-cn
publishDir: docs
defaultContentLanguage: zh-cn
languages:
  zh-cn:
    weight: 1
    languageName: 中文
    languageCode: zh-cn
  en:
    weight: 2
    languageName: English
    languageCode: en
    baseURL: /en
`)
	writeFile(t, srcDir, filepath.Join("layouts", "_default", "single.html"),
		`<html><head><title>{{ .Title }}</title></head><body>{{ .Content }}</body></html>`)
	writeFile(t, srcDir, filepath.Join("layouts", "_default", "list.html"),
		`<html><body>{{ range .Data.Pages }}<a href="{{ .Permalink }}">{{ .Title }}</a>{{ end }}</body></html>`)
	writeFile(t, srcDir, filepath.Join("content", "posts", "foo.md"),
		"---\ntitle: \"Foo\"\ndate: 2026-06-14T00:00:00Z\n---\nFoo body.\n")
	writeFile(t, srcDir, filepath.Join("content", "posts", "foo.en.md"),
		"---\ntitle: \"Foo EN\"\ndate: 2026-06-14T00:00:00Z\n---\nFoo English body.\n")
	writeFile(t, srcDir, filepath.Join("content", "posts", "zhonly.md"),
		"---\ntitle: \"Zh only\"\ndate: 2026-06-15T00:00:00Z\n---\nOriginal zh body.\n")
	writeFile(t, srcDir, filepath.Join("static", "css", "site.css"), "body{}")
	return srcDir, outDir
}

// snapOpen opens a session for publishDir whose snapshot lives in snapDir.
func snapOpen(t *testing.T, snapDir, publishDir string, reg *iplugin.Registry) *snapshot.Session {
	t.Helper()
	return snapshot.Open(snapshot.SessionOptions{
		Dir:        snapDir,
		PublishDir: publishDir,
		Header:     snapTestHeader,
		Blockers:   snapshot.Blockers{NonIncrementalPlugin: NonIncrementalOutputPlugin(reg)},
		Logf:       snapQuietLogf,
	})
}

// snapBuild runs BuildSite with a new session and finishes it.
func snapBuild(t *testing.T, srcDir, outDir, snapDir string, reg *iplugin.Registry) *snapshot.Session {
	t.Helper()
	s := snapOpen(t, snapDir, outDir, reg)
	_, err := BuildSite(Options{SourceDir: srcDir, OutputDir: outDir, PluginRegistry: reg, Snapshot: s, Logf: snapQuietLogf})
	if ferr := s.Finish(err); ferr != nil {
		t.Fatalf("Finish: %v", ferr)
	}
	if err != nil {
		t.Fatalf("BuildSite: %v", err)
	}
	return s
}

// snapBuildMulti runs BuildMultiSite with a new session and finishes it.
func snapBuildMulti(t *testing.T, srcDir, outDir, snapDir string, reg *iplugin.Registry) (*snapshot.Session, error) {
	t.Helper()
	s := snapOpen(t, snapDir, outDir, reg)
	_, err := BuildMultiSite(Options{SourceDir: srcDir, OutputDir: outDir, PluginRegistry: reg, Snapshot: s, Logf: snapQuietLogf})
	if ferr := s.Finish(err); ferr != nil {
		t.Fatalf("Finish: %v", ferr)
	}
	return s, err
}

// snapCleanBuild builds srcDir without a session into a fresh directory.
func snapCleanBuild(t *testing.T, srcDir string) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), "public")
	if _, err := BuildSite(Options{SourceDir: srcDir, OutputDir: out, Logf: snapQuietLogf}); err != nil {
		t.Fatalf("clean BuildSite: %v", err)
	}
	return out
}

// snapAssertSameTree fails unless got and want hold the same files with the
// same bytes (empty directories are ignored).
func snapAssertSameTree(t *testing.T, got, want string) {
	t.Helper()
	d, err := snapshot.CompareTrees(got, want, nil)
	if err != nil {
		t.Fatalf("compare %s with %s: %v", got, want, err)
	}
	for _, rel := range d.OnlyInB {
		t.Errorf("missing %s", rel)
	}
	for _, rel := range d.Different {
		t.Errorf("%s differs from the clean full build", rel)
	}
	for _, rel := range d.OnlyInA {
		t.Errorf("extra %s", rel)
	}
}

// snapMTimes maps every regular file below dir to its mtime in nanoseconds.
func snapMTimes(t *testing.T, dir string) map[string]int64 {
	t.Helper()
	times := map[string]int64{}
	err := filepath.WalkDir(dir, func(full string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, full)
		if err != nil {
			return err
		}
		times[filepath.ToSlash(rel)] = info.ModTime().UnixNano()
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", dir, err)
	}
	return times
}

// snapHookCall is one ProcessOutput call.
type snapHookCall struct {
	outputDir string
	delta     pkgplugin.OutputDelta
}

// snapDeltaHook is a fake IncrementalPostBuildHook that records every call.
// It reports unsettledOnce on its first call only and returns fail, if set.
type snapDeltaHook struct {
	name          string
	unsettledOnce []string
	fail          error

	mu         sync.Mutex
	reported   bool
	calls      []snapHookCall
	plainCalls int
}

var _ pkgplugin.IncrementalPostBuildHook = (*snapDeltaHook)(nil)

func (h *snapDeltaHook) Name() string { return h.name }

func (h *snapDeltaHook) OnOutputWritten(context.Context, string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.plainCalls++
	return nil
}

func (h *snapDeltaHook) ProcessOutput(_ context.Context, outputDir string, delta pkgplugin.OutputDelta) (pkgplugin.OutputReport, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var report pkgplugin.OutputReport
	if !h.reported {
		report.Unsettled = h.unsettledOnce
		h.reported = true
	}
	h.calls = append(h.calls, snapHookCall{outputDir: outputDir, delta: delta})
	return report, h.fail
}

// takeCalls returns the calls recorded since the last takeCalls.
func (h *snapDeltaHook) takeCalls() []snapHookCall {
	h.mu.Lock()
	defer h.mu.Unlock()
	calls := h.calls
	h.calls = nil
	return calls
}

// plainCallCount reports how often OnOutputWritten was called.
func (h *snapDeltaHook) plainCallCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.plainCalls
}

// lastDelta returns the delta of the most recent call.
func (h *snapDeltaHook) lastDelta(t *testing.T) pkgplugin.OutputDelta {
	t.Helper()
	calls := h.takeCalls()
	if len(calls) == 0 {
		t.Fatal("hook was not called")
	}
	return calls[len(calls)-1].delta
}

func snapRegistry(t *testing.T, plugins ...iplugin.Plugin) *iplugin.Registry {
	t.Helper()
	reg := iplugin.NewRegistry()
	for _, p := range plugins {
		if err := reg.Register(p); err != nil {
			t.Fatalf("register %s: %v", p.Name(), err)
		}
	}
	return reg
}

// snapFailingPostBuild is a plain PostBuildHook whose OnOutputWritten fails.
type snapFailingPostBuild struct{}

func (snapFailingPostBuild) Name() string { return "plain_failing" }
func (snapFailingPostBuild) OnOutputWritten(context.Context, string) error {
	return errors.New("plain boom")
}

func TestBuildWithNilSnapshotUnchanged(t *testing.T) {
	srcDir, _ := snapWriteSite(t)
	plain := snapCleanBuild(t, srcDir)

	withSession := filepath.Join(t.TempDir(), "public")
	s := snapBuild(t, srcDir, withSession, t.TempDir(), nil)
	if s.Incremental() {
		t.Fatal("a first build must be full")
	}
	snapAssertSameTree(t, withSession, plain)
}

func TestSecondBuildWritesNothing(t *testing.T) {
	srcDir, outDir := snapWriteSite(t)
	snapDir := t.TempDir()
	snapBuild(t, srcDir, outDir, snapDir, nil)
	before := snapMTimes(t, outDir)

	s := snapBuild(t, srcDir, outDir, snapDir, nil)
	if !s.Incremental() {
		t.Fatalf("second build is not incremental: %s", s.Reason())
	}
	if st := s.Stats(); st.Written != 0 {
		t.Fatalf("second build wrote %d files, want 0 (stats %+v)", st.Written, st)
	}
	after := snapMTimes(t, outDir)
	if len(after) != len(before) {
		t.Fatalf("file count changed: %d -> %d", len(before), len(after))
	}
	for rel, mt := range before {
		if after[rel] != mt {
			t.Errorf("%s was touched by a build that changed nothing", rel)
		}
	}
}

func TestEditOnePageRewritesOnlyAffected(t *testing.T) {
	srcDir, outDir := snapWriteSite(t)
	snapDir := t.TempDir()
	snapBuild(t, srcDir, outDir, snapDir, nil)
	before := snapMTimes(t, outDir)

	writeFile(t, srcDir, filepath.Join("content", "posts", "alpha.md"),
		"---\ntitle: \"Alpha\"\ndate: 2026-07-01T00:00:00Z\n---\nUpdated alpha body.\n")
	s := snapBuild(t, srcDir, outDir, snapDir, nil)
	if !s.Incremental() {
		t.Fatalf("build is not incremental: %s", s.Reason())
	}

	alpha, err := os.ReadFile(filepath.Join(outDir, "posts", "alpha", "index.html"))
	if err != nil {
		t.Fatalf("read alpha: %v", err)
	}
	if !strings.Contains(string(alpha), "Updated alpha body.") {
		t.Errorf("alpha was not rewritten:\n%s", alpha)
	}
	after := snapMTimes(t, outDir)
	if beta := "posts/beta/index.html"; after[beta] != before[beta] {
		t.Errorf("%s was rewritten although it did not change", beta)
	}
	snapAssertSameTree(t, outDir, snapCleanBuild(t, srcDir))
}

func TestDeletePageRemovesOutput(t *testing.T) {
	srcDir, outDir := snapWriteSite(t)
	snapDir := t.TempDir()
	snapBuild(t, srcDir, outDir, snapDir, nil)

	if err := os.Remove(filepath.Join(srcDir, "content", "posts", "beta.md")); err != nil {
		t.Fatal(err)
	}
	s := snapBuild(t, srcDir, outDir, snapDir, nil)
	if !s.Incremental() {
		t.Fatalf("build is not incremental: %s", s.Reason())
	}
	if _, err := os.Stat(filepath.Join(outDir, "posts", "beta")); !os.IsNotExist(err) {
		t.Errorf("posts/beta must be gone after its source was deleted, stat err=%v", err)
	}
	snapAssertSameTree(t, outDir, snapCleanBuild(t, srcDir))
}

func TestIncrementalHookReceivesDelta(t *testing.T) {
	srcDir, outDir := snapWriteSite(t)
	snapDir := t.TempDir()
	hook := &snapDeltaHook{name: "delta_hook"}
	reg := snapRegistry(t, hook)

	snapBuild(t, srcDir, outDir, snapDir, reg)
	if d := hook.lastDelta(t); !d.Full || len(d.Changed) != 0 || len(d.Removed) != 0 {
		t.Fatalf("first build delta = %+v, want Full with empty lists", d)
	}

	writeFile(t, srcDir, filepath.Join("content", "posts", "alpha.md"),
		"---\ntitle: \"Alpha\"\ndate: 2026-07-01T00:00:00Z\n---\nUpdated alpha body.\n")
	snapBuild(t, srcDir, outDir, snapDir, reg)
	d := hook.lastDelta(t)
	if d.Full {
		t.Fatal("second build delta is Full, want incremental")
	}
	if !slices.Contains(d.Changed, "posts/alpha/index.html") {
		t.Errorf("Changed = %v, want it to contain posts/alpha/index.html", d.Changed)
	}
	if slices.Contains(d.Changed, "posts/beta/index.html") {
		t.Errorf("Changed = %v, must not contain the unchanged beta page", d.Changed)
	}

	if err := os.Remove(filepath.Join(srcDir, "content", "posts", "beta.md")); err != nil {
		t.Fatal(err)
	}
	snapBuild(t, srcDir, outDir, snapDir, reg)
	if d := hook.lastDelta(t); !slices.Contains(d.Removed, "posts/beta/index.html") {
		t.Errorf("Removed = %v, want it to contain posts/beta/index.html", d.Removed)
	}
	if n := hook.plainCallCount(); n != 0 {
		t.Errorf("OnOutputWritten called %d times; an incremental hook must get ProcessOutput only", n)
	}
}

func TestNonIncrementalHookDetected(t *testing.T) {
	if got := NonIncrementalOutputPlugin(nil); got != "" {
		t.Errorf("nil registry: got %q, want \"\"", got)
	}
	reg := snapRegistry(t, &snapDeltaHook{name: "delta_hook"})
	if got := NonIncrementalOutputPlugin(reg); got != "" {
		t.Errorf("incremental hook only: got %q, want \"\"", got)
	}
	if err := reg.Register(&postBuildStub{}); err != nil {
		t.Fatal(err)
	}
	if got := NonIncrementalOutputPlugin(reg); got != "post_build_stub" {
		t.Errorf("got %q, want post_build_stub", got)
	}
	if got := NonIncrementalOutputPlugin(snapRegistry(t, &pageHookStub{})); got != "page_hook_stub" {
		t.Errorf("build.Hook: got %q, want page_hook_stub", got)
	}
}

func TestHookErrorBlocksSnapshot(t *testing.T) {
	cases := []struct {
		name string
		hook iplugin.Plugin
		warn string
	}{
		{"incremental", &snapDeltaHook{name: "failing", fail: errors.New("boom")}, "WARN: hook failing ProcessOutput"},
		{"plain", snapFailingPostBuild{}, "WARN: hook plain_failing OnOutputWritten"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srcDir, outDir := snapWriteSite(t)
			snapDir := t.TempDir()
			reg := snapRegistry(t, tc.hook)

			var mu sync.Mutex
			var logs strings.Builder
			logf := func(format string, args ...any) {
				mu.Lock()
				defer mu.Unlock()
				fmt.Fprintf(&logs, format, args...)
			}
			s := snapOpen(t, snapDir, outDir, reg)
			_, err := BuildSite(Options{SourceDir: srcDir, OutputDir: outDir, PluginRegistry: reg, Snapshot: s, Logf: logf})
			if err != nil {
				t.Fatalf("a failing hook must not fail the build: %v", err)
			}
			if ferr := s.Finish(nil); ferr != nil {
				t.Fatalf("Finish: %v", ferr)
			}
			mu.Lock()
			got := logs.String()
			mu.Unlock()
			if !strings.Contains(got, tc.warn) {
				t.Errorf("log lacks %q:\n%s", tc.warn, got)
			}
			if s.Result() != nil {
				t.Error("Finish saved a snapshot although a hook failed")
			}
			if _, err := snapshot.Load(snapDir); err == nil {
				t.Error("a snapshot file exists although a hook failed")
			}
		})
	}
}

func TestUnsettledIsReprocessed(t *testing.T) {
	srcDir, outDir := snapWriteSite(t)
	snapDir := t.TempDir()
	hook := &snapDeltaHook{name: "unsettling", unsettledOnce: []string{"posts/alpha/index.html"}}
	reg := snapRegistry(t, hook)

	snapBuild(t, srcDir, outDir, snapDir, reg)
	if d := hook.lastDelta(t); !d.Full {
		t.Fatalf("first build delta = %+v, want Full", d)
	}

	s := snapBuild(t, srcDir, outDir, snapDir, reg)
	if !s.Incremental() {
		t.Fatalf("second build is not incremental: %s", s.Reason())
	}
	d := hook.lastDelta(t)
	if !slices.Contains(d.Changed, "posts/alpha/index.html") {
		t.Errorf("Changed = %v, want the unsettled alpha page reprocessed", d.Changed)
	}
	if slices.Contains(d.Changed, "posts/beta/index.html") {
		t.Errorf("Changed = %v, must not contain the settled beta page", d.Changed)
	}
}

func TestMultiSiteIncrementalDeltasArePerLanguage(t *testing.T) {
	srcDir, outDir := snapWriteBilingualSite(t)
	snapDir := t.TempDir()
	hook := &snapDeltaHook{name: "delta_hook"}
	reg := snapRegistry(t, hook)
	enDir := filepath.Join(outDir, "en")

	if _, err := snapBuildMulti(t, srcDir, outDir, snapDir, reg); err != nil {
		t.Fatalf("first build: %v", err)
	}
	hook.takeCalls()
	before := snapMTimes(t, enDir)

	writeFile(t, srcDir, filepath.Join("content", "posts", "zhonly.md"),
		"---\ntitle: \"Zh only\"\ndate: 2026-06-15T00:00:00Z\n---\nUpdated zh body.\n")
	s, err := snapBuildMulti(t, srcDir, outDir, snapDir, reg)
	if err != nil {
		t.Fatalf("second build: %v", err)
	}
	if !s.Incremental() {
		t.Fatalf("second build is not incremental: %s", s.Reason())
	}

	deltas := map[string]pkgplugin.OutputDelta{}
	for _, c := range hook.takeCalls() {
		deltas[c.outputDir] = c.delta
	}
	zh, ok := deltas[outDir]
	if !ok {
		t.Fatalf("hook not called for the default language; calls: %v", deltas)
	}
	if !slices.Contains(zh.Changed, "posts/zhonly/index.html") {
		t.Errorf("zh Changed = %v, want posts/zhonly/index.html", zh.Changed)
	}
	for _, rel := range zh.Changed {
		if strings.HasPrefix(rel, "en/") {
			t.Errorf("zh Changed = %v contains the en subtree path %s", zh.Changed, rel)
		}
	}
	en, ok := deltas[enDir]
	if !ok {
		t.Fatalf("hook not called for en; calls: %v", deltas)
	}
	if en.Full || len(en.Changed) != 0 || len(en.Removed) != 0 {
		t.Errorf("en delta = %+v, want an empty incremental delta", en)
	}
	if slices.Contains(en.Changed, "posts/zhonly/index.html") {
		t.Errorf("en Changed = %v contains a Chinese-only path", en.Changed)
	}
	after := snapMTimes(t, enDir)
	for rel, mt := range before {
		if after[rel] != mt {
			t.Errorf("en/%s was rewritten by a Chinese-only edit", rel)
		}
	}
}

func TestAssetGateNotSatisfiedByStaleOtherLanguage(t *testing.T) {
	srcDir, outDir := snapWriteBilingualSite(t)
	writeFile(t, srcDir, filepath.Join("static", "css", "x.css"), "x{}")
	snapDir := t.TempDir()
	if _, err := snapBuildMulti(t, srcDir, outDir, snapDir, nil); err != nil {
		t.Fatalf("first build: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outDir, "en", "css", "x.css")); err != nil {
		t.Fatalf("fixture: en/css/x.css must be left on disk by the first build: %v", err)
	}

	// The default language now references a file only the en build writes,
	// later in the run. A clean full build fails the gate, so must this one.
	writeFile(t, srcDir, filepath.Join("content", "posts", "zhonly.md"),
		"---\ntitle: \"Zh only\"\ndate: 2026-06-15T00:00:00Z\n---\nSee [x](/en/css/x.css).\n")
	s, err := snapBuildMulti(t, srcDir, outDir, snapDir, nil)
	if !s.Incremental() {
		t.Fatalf("second build is not incremental: %s", s.Reason())
	}
	if err == nil || !strings.Contains(err.Error(), "asset check failed") || !strings.Contains(err.Error(), "/en/css/x.css") {
		t.Fatalf("incremental build: want the asset gate to fail on /en/css/x.css, got %v", err)
	}

	cleanOut := filepath.Join(t.TempDir(), "docs")
	_, err = BuildMultiSite(Options{SourceDir: srcDir, OutputDir: cleanOut, Logf: snapQuietLogf})
	if err == nil || !strings.Contains(err.Error(), "/en/css/x.css") {
		t.Fatalf("clean full build: want the asset gate to fail on /en/css/x.css, got %v", err)
	}
}

func TestFailedWriteBlocksSnapshot(t *testing.T) {
	srcDir, outDir := snapWriteSite(t)
	snapDir := t.TempDir()
	snapBuild(t, srcDir, outDir, snapDir, nil)

	writeFile(t, srcDir, filepath.Join("content", "posts", "alpha.md"),
		"---\ntitle: \"Alpha\"\ndate: 2026-07-01T00:00:00Z\n---\nUpdated alpha body.\n")
	s := snapOpen(t, snapDir, outDir, nil)
	if !s.Incremental() {
		t.Fatalf("fixture: build is not incremental: %s", s.Reason())
	}
	// After Open has verified the disk, put a non-empty directory where the
	// changed alpha page must go (a full build's clean would remove it): the
	// write fails, the build only warns and still returns nil.
	alpha := filepath.Join(outDir, "posts", "alpha", "index.html")
	if err := os.Remove(alpha); err != nil {
		t.Fatal(err)
	}
	writeFile(t, alpha, "keep.txt", "keep")

	res, err := BuildSite(Options{SourceDir: srcDir, OutputDir: outDir, Snapshot: s, Logf: snapQuietLogf})
	if ferr := s.Finish(err); ferr != nil {
		t.Fatalf("Finish: %v", ferr)
	}
	if err != nil {
		t.Fatalf("a failed page write must not fail the build: %v", err)
	}
	if res.Errors == 0 {
		t.Fatal("fixture: the alpha page write was expected to fail")
	}
	if s.Result() != nil {
		t.Error("Finish saved a snapshot after a failed write")
	}
	next := snapOpen(t, snapDir, outDir, nil)
	defer func() { _ = next.Finish(errors.New("stop")) }()
	if next.Incremental() {
		t.Error("the build after a failed write must be full")
	}
	if next.Reason() != snapshot.ReasonInProgress {
		t.Errorf("next Reason() = %q, want %q", next.Reason(), snapshot.ReasonInProgress)
	}
}

func TestUntrackedLanguageDirFallsBackToFull(t *testing.T) {
	srcDir, outDir := snapWriteSite(t)
	snapDir := t.TempDir()
	publishDir := t.TempDir() // the session tracks a different dir than OutputDir
	stray := filepath.Join(outDir, "stray.txt")
	writeFile(t, outDir, "stray.txt", "old")
	hook := &snapDeltaHook{name: "delta_hook"}
	reg := snapRegistry(t, hook)

	s := snapOpen(t, snapDir, publishDir, reg)
	_, err := BuildSite(Options{SourceDir: srcDir, OutputDir: outDir, PluginRegistry: reg, Snapshot: s, Logf: snapQuietLogf})
	if ferr := s.Finish(err); ferr != nil {
		t.Fatalf("Finish: %v", ferr)
	}
	if err != nil {
		t.Fatalf("BuildSite: %v", err)
	}
	if _, err := os.Stat(stray); !os.IsNotExist(err) {
		t.Errorf("stray file must be cleaned as without a session, stat err=%v", err)
	}
	if d := hook.lastDelta(t); !d.Full {
		t.Errorf("hook delta = %+v, want Full", d)
	}
	if s.Result() != nil {
		t.Error("Finish saved a snapshot for an untracked language dir")
	}
	if _, err := snapshot.Load(snapDir); err == nil {
		t.Error("a snapshot file exists for an untracked language dir")
	}
}

// A page that fails to render (Result.Errors > 0) does not fail the build,
// but the output lacks that page, so no snapshot may be saved (spec 5.7).
func TestRenderErrorsBlockSnapshot(t *testing.T) {
	srcDir, outDir := snapWriteSite(t)
	writeFile(t, srcDir, filepath.Join("layouts", "_default", "single.html"),
		`<html><body>{{ if eq .Title "Beta" }}{{ .DoesNotExist }}{{ end }}<h1>{{ .Title }}</h1>{{ .Content }}</body></html>`)
	snapDir := t.TempDir()
	s := snapOpen(t, snapDir, outDir, nil)
	res, err := BuildSite(Options{SourceDir: srcDir, OutputDir: outDir, Snapshot: s, Logf: snapQuietLogf})
	if ferr := s.Finish(err); ferr != nil {
		t.Fatalf("Finish: %v", ferr)
	}
	if err != nil {
		t.Fatalf("a page render error must not fail the build: %v", err)
	}
	if res.Errors == 0 {
		t.Fatal("fixture: the beta page was expected to fail to render")
	}
	if _, err := os.Stat(filepath.Join(outDir, "posts", "alpha", "index.html")); err != nil {
		t.Fatalf("fixture: the alpha page must still render: %v", err)
	}
	if s.Result() != nil {
		t.Error("Finish saved a snapshot after a page failed to render")
	}
	if _, err := snapshot.Load(snapDir); err == nil {
		t.Error("a snapshot file exists after a page failed to render")
	}
}

// A disabled session (here: an image processor is registered) leaves the
// pipeline exactly as without a session: no recorder, no snapshot log line,
// hooks get Full, and the publish dir is cleaned as today.
func TestDisabledSessionIsDetached(t *testing.T) {
	srcDir, outDir := snapWriteSite(t)
	writeFile(t, outDir, "stray.txt", "old")
	snapDir := filepath.Join(t.TempDir(), "snap")
	hook := &snapDeltaHook{name: "delta_hook"}
	reg := snapRegistry(t, hook)
	s := snapshot.Open(snapshot.SessionOptions{
		Dir:        snapDir,
		PublishDir: outDir,
		Header:     snapTestHeader,
		Blockers:   snapshot.Blockers{ImageProcessor: true},
		Logf:       snapQuietLogf,
	})
	if !s.Disabled() {
		t.Fatalf("fixture: session not disabled (reason %q)", s.Reason())
	}
	var mu sync.Mutex
	var logs strings.Builder
	logf := func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		fmt.Fprintf(&logs, format, args...)
	}
	cache := NewPipelineCache()
	_, err := BuildSite(Options{SourceDir: srcDir, OutputDir: outDir, PluginRegistry: reg, Snapshot: s, Logf: logf, PipelineCache: cache})
	if ferr := s.Finish(err); ferr != nil {
		t.Fatalf("Finish: %v", ferr)
	}
	if err != nil {
		t.Fatalf("BuildSite: %v", err)
	}
	mu.Lock()
	got := logs.String()
	mu.Unlock()
	if strings.Contains(got, "Snapshot:") {
		t.Errorf("a disabled session logged snapshot lines:\n%s", got)
	}
	if d := hook.lastDelta(t); !d.Full {
		t.Errorf("hook delta = %+v, want Full", d)
	}
	if _, err := os.Stat(filepath.Join(outDir, "stray.txt")); !os.IsNotExist(err) {
		t.Errorf("stray file must be cleaned as without a session, stat err=%v", err)
	}
	if st := s.Stats(); st != (snapshot.Stats{}) {
		t.Errorf("Stats() = %+v, want zero: nothing may be recorded", st)
	}
	if cache.Writer == nil {
		t.Error("a pipeline without a recorder must still cache its Writer")
	}
	if _, err := os.Lstat(snapDir); !os.IsNotExist(err) {
		t.Errorf("snapshot dir created for a disabled session, Lstat err = %v", err)
	}
}

// The Writer of a recorded build is bound to its session and must not be
// handed to a later build through the PipelineCache.
func TestPipelineCacheSkipsRecordedWriter(t *testing.T) {
	srcDir, outDir := snapWriteSite(t)
	s := snapOpen(t, t.TempDir(), outDir, nil)
	cache := NewPipelineCache()
	_, err := BuildSite(Options{SourceDir: srcDir, OutputDir: outDir, Snapshot: s, Logf: snapQuietLogf, PipelineCache: cache})
	if ferr := s.Finish(err); ferr != nil {
		t.Fatalf("Finish: %v", ferr)
	}
	if err != nil {
		t.Fatalf("BuildSite: %v", err)
	}
	if cache.Writer != nil {
		t.Error("PipelineCache kept a Writer with a snapshot recorder attached")
	}
	if cache.Templates == nil {
		t.Error("the rest of the cache must still be populated")
	}
}
