package snapshot

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// localRecorder mirrors output.Recorder; this package must not import
// internal/output, so LangSession satisfies it structurally.
type localRecorder interface {
	CheckCore(relPath string, contentHash [32]byte) (write bool)
	CheckStatic(relPath string, srcSize, srcModNS int64, hash func() ([32]byte, error)) (write bool, err error)
	Atomic() bool
	StalePath(relPath string) bool
	WriteFailed(relPath string)
}

var _ localRecorder = (*LangSession)(nil)

// sessionEnv is a publish dir plus the snapshot dir that tracks it.
type sessionEnv struct {
	pub string
	dir string
}

func newSessionEnv(t *testing.T) sessionEnv {
	t.Helper()
	root := t.TempDir()
	pub := filepath.Join(root, "public")
	if err := os.MkdirAll(pub, 0o755); err != nil {
		t.Fatal(err)
	}
	return sessionEnv{pub: pub, dir: filepath.Join(root, "snap")}
}

func (e sessionEnv) open(t *testing.T, b Blockers) *Session {
	t.Helper()
	return Open(SessionOptions{
		Dir:        e.dir,
		PublishDir: e.pub,
		Header:     baseHeader(),
		Blockers:   b,
		Workers:    2,
		Logf:       t.Logf,
	})
}

func hashOf(content string) [32]byte {
	return sha256.Sum256([]byte(content))
}

// emitCore mimics the Writer: it asks the recorder and writes on true.
func emitCore(t *testing.T, l *LangSession, langDir, rel, content string) bool {
	t.Helper()
	write := l.CheckCore(rel, hashOf(content))
	if write {
		writeOut(t, langDir, rel, content)
	}
	return write
}

// emitStatic mimics the Writer's static copy of src to rel.
func emitStatic(t *testing.T, l *LangSession, langDir, rel, src string) bool {
	t.Helper()
	info, err := os.Stat(src)
	if err != nil {
		t.Fatal(err)
	}
	write, err := l.CheckStatic(rel, info.Size(), info.ModTime().UnixNano(), func() ([32]byte, error) {
		data, err := os.ReadFile(src)
		if err != nil {
			return [32]byte{}, err
		}
		return sha256.Sum256(data), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if write {
		writeOut(t, langDir, rel, readOut(t, filepath.Dir(src), filepath.Base(src)))
	}
	return write
}

// writeSource writes a static source file and returns its path.
func writeSource(t *testing.T, dir, name, content string) string {
	t.Helper()
	writeOut(t, dir, name, content)
	return diskPath(dir, name)
}

func readOut(t *testing.T, root, rel string) string {
	t.Helper()
	data, err := os.ReadFile(diskPath(root, rel))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// withClockOffset makes the session clock run offset ahead of the real one
// until the test ends.
func withClockOffset(t *testing.T, offset time.Duration) {
	t.Helper()
	orig := nowNS
	nowNS = func() int64 { return time.Now().Add(offset).UnixNano() }
	t.Cleanup(func() { nowNS = orig })
}

// setOld gives the file at path the modification time at.
func setOld(t *testing.T, path string, at time.Time) {
	t.Helper()
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

func finishOK(t *testing.T, s *Session) {
	t.Helper()
	if err := s.Finish(nil); err != nil {
		t.Fatalf("Finish: %v", err)
	}
}

func scanOK(t *testing.T, l *LangSession) {
	t.Helper()
	if err := l.ScanAfterHooks(); err != nil {
		t.Fatalf("ScanAfterHooks: %v", err)
	}
}

// buildSite runs one complete single-language ("zh") build of files.
func buildSite(t *testing.T, env sessionEnv, files map[string]string) *Session {
	t.Helper()
	s := env.open(t, Blockers{})
	l := s.Lang("zh", env.pub)
	for rel, content := range files {
		emitCore(t, l, env.pub, rel, content)
	}
	if _, err := l.RemoveStale(); err != nil {
		t.Fatal(err)
	}
	scanOK(t, l)
	finishOK(t, s)
	return s
}

func loadSnap(t *testing.T, dir string) *Snapshot {
	t.Helper()
	snap, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return snap
}

func wantReason(t *testing.T, s *Session, want Reason) {
	t.Helper()
	if got := s.Reason(); got != want {
		t.Fatalf("Reason() = %q, want %q", got, want)
	}
}

func assertStrings(t *testing.T, name string, got, want []string) {
	t.Helper()
	if len(got) == 0 && len(want) == 0 {
		return
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("%s = %q, want %q", name, got, want)
	}
}

func sortedKeys(snap *Snapshot) []string {
	keys := make([]string, 0, len(snap.Entries))
	for k := range snap.Entries {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func TestSessionFullModeRecordsAndSaves(t *testing.T) {
	env := newSessionEnv(t)
	s := env.open(t, Blockers{})
	wantReason(t, s, ReasonNoSnapshot)
	if s.Incremental() || s.Disabled() {
		t.Fatalf("Incremental=%v Disabled=%v, want both false", s.Incremental(), s.Disabled())
	}
	if !InProgress(env.dir) {
		t.Fatal("a full build must write the in-progress marker")
	}
	l := s.Lang("zh", env.pub)
	if l.Atomic() {
		t.Fatal("Atomic() must be false in full mode")
	}
	for i := 0; i < 2; i++ {
		if !emitCore(t, l, env.pub, "index.html", "home") {
			t.Fatal("full mode must always write")
		}
	}
	if !emitCore(t, l, env.pub, "posts/a/index.html", "post") {
		t.Fatal("full mode must always write")
	}
	if l.StalePath("index.html") {
		t.Fatal("StalePath must be false in full mode")
	}
	removed, err := l.RemoveStale()
	if err != nil || len(removed) != 0 {
		t.Fatalf("RemoveStale = %v, %v; want nothing in full mode", removed, err)
	}
	changed, removedDelta := l.Delta()
	assertStrings(t, "changed", changed, nil)
	assertStrings(t, "removed", removedDelta, nil)
	scanOK(t, l)
	finishOK(t, s)

	if InProgress(env.dir) {
		t.Fatal("marker must be cleared after a successful Finish")
	}
	snap := loadSnap(t, env.dir)
	assertStrings(t, "entries", sortedKeys(snap), []string{"index.html", "posts/a/index.html"})
	e := snap.Entries["index.html"]
	if e.Source != SourceCore || e.Lang != "zh" || e.CoreHash != Hash(hashOf("home")) || e.FinalHash != Hash(hashOf("home")) || e.Size != 4 {
		t.Fatalf("entry = %+v", e)
	}
	if got := s.Result(); got == nil || len(got.Entries) != 2 {
		t.Fatalf("Result() = %+v", got)
	}
	if st := s.Stats(); st != (Stats{Written: 2}) {
		t.Fatalf("Stats() = %+v", st)
	}
}

func TestSessionIncrementalSkipsUnchanged(t *testing.T) {
	env := newSessionEnv(t)
	buildSite(t, env, map[string]string{"a.html": "A", "b.html": "B", "c.html": "C"})

	s := env.open(t, Blockers{})
	wantReason(t, s, "")
	if !s.Incremental() || s.Disabled() {
		t.Fatalf("Incremental=%v Disabled=%v", s.Incremental(), s.Disabled())
	}
	if !InProgress(env.dir) {
		t.Fatal("an incremental build must write the in-progress marker")
	}
	l := s.Lang("zh", env.pub)
	if !l.Atomic() {
		t.Fatal("Atomic() must be true in incremental mode")
	}
	if emitCore(t, l, env.pub, "a.html", "A") {
		t.Fatal("unchanged a.html must be skipped")
	}
	if !emitCore(t, l, env.pub, "b.html", "B2") {
		t.Fatal("changed b.html must be written")
	}
	if emitCore(t, l, env.pub, "c.html", "C") {
		t.Fatal("unchanged c.html must be skipped")
	}
	if st := s.Stats(); st != (Stats{Written: 1, Skipped: 2}) {
		t.Fatalf("Stats() = %+v", st)
	}
	changed, removed := l.Delta()
	assertStrings(t, "changed", changed, []string{"b.html"})
	assertStrings(t, "removed", removed, nil)
	scanOK(t, l)
	finishOK(t, s)

	snap := loadSnap(t, env.dir)
	if snap.Entries["b.html"].FinalHash != Hash(hashOf("B2")) || snap.Entries["a.html"].FinalHash != Hash(hashOf("A")) {
		t.Fatal("saved hashes do not match the disk")
	}
}

func TestSessionUntrustedEntryIsRewritten(t *testing.T) {
	env := newSessionEnv(t)
	files := map[string]string{"a.html": "A", "b.html": "B", "c.html": "C", "d.html": "D", "e.html": "E"}
	buildSite(t, env, files)
	writeOut(t, env.pub, "a.html", "tampered by hand")

	s := env.open(t, Blockers{})
	wantReason(t, s, "")
	if got := s.Stats().Untrusted; got != 1 {
		t.Fatalf("Untrusted = %d, want 1", got)
	}
	l := s.Lang("zh", env.pub)
	for rel, content := range files {
		write := emitCore(t, l, env.pub, rel, content)
		if write != (rel == "a.html") {
			t.Fatalf("CheckCore(%s) = %v", rel, write)
		}
	}
	changed, _ := l.Delta()
	assertStrings(t, "changed", changed, []string{"a.html"})
	if got := readOut(t, env.pub, "a.html"); got != "A" {
		t.Fatalf("a.html = %q, want rewritten content", got)
	}
	scanOK(t, l)
	finishOK(t, s)
}

// Order (a): the first write differs from the snapshot, the second equals it.
// The second must still be written or the first writer's bytes stay on disk.
func TestSessionRewritesPathWrittenEarlierInRun(t *testing.T) {
	t.Run("core", func(t *testing.T) {
		env := newSessionEnv(t)
		buildSite(t, env, map[string]string{"page.html": "X"})
		s := env.open(t, Blockers{})
		wantReason(t, s, "")
		l := s.Lang("zh", env.pub)
		if !emitCore(t, l, env.pub, "page.html", "Y") {
			t.Fatal("first write differs and must be written")
		}
		if !emitCore(t, l, env.pub, "page.html", "X") {
			t.Fatal("second write equals the snapshot but the path was already written this run")
		}
		if got := readOut(t, env.pub, "page.html"); got != "X" {
			t.Fatalf("disk = %q, want X", got)
		}
		if st := s.Stats(); st.Written != 1 || st.Skipped != 0 {
			t.Fatalf("Stats() = %+v", st)
		}
		scanOK(t, l)
		finishOK(t, s)
		if e := loadSnap(t, env.dir).Entries["page.html"]; e.CoreHash != Hash(hashOf("X")) || e.FinalHash != Hash(hashOf("X")) {
			t.Fatalf("entry = %+v, want last writer's hash", e)
		}
	})
	t.Run("static", func(t *testing.T) {
		env := newSessionEnv(t)
		srcDir := t.TempDir()
		theme := writeSource(t, srcDir, "theme.css", "theme-version")
		project := writeSource(t, srcDir, "project.css", "P")
		s := env.open(t, Blockers{})
		l := s.Lang("zh", env.pub)
		emitStatic(t, l, env.pub, "style.css", theme)
		emitStatic(t, l, env.pub, "style.css", project)
		scanOK(t, l)
		finishOK(t, s)

		s2 := env.open(t, Blockers{})
		wantReason(t, s2, "")
		l2 := s2.Lang("zh", env.pub)
		if !emitStatic(t, l2, env.pub, "style.css", theme) {
			t.Fatal("theme copy differs from the snapshot and must be written")
		}
		if !emitStatic(t, l2, env.pub, "style.css", project) {
			t.Fatal("project copy must be written after the theme copy overwrote it")
		}
		if got := readOut(t, env.pub, "style.css"); got != "P" {
			t.Fatalf("disk = %q, want P", got)
		}
		scanOK(t, l2)
		finishOK(t, s2)
		if e := loadSnap(t, env.dir).Entries["style.css"]; e.CoreHash != Hash(hashOf("P")) || e.SrcSize != 1 {
			t.Fatalf("entry = %+v, want project file's data", e)
		}
	})
}

// Order (b): skipped, then a different write, then the snapshot content
// again. Both later calls must write.
func TestSessionRewritesAfterSkipInRun(t *testing.T) {
	t.Run("core", func(t *testing.T) {
		env := newSessionEnv(t)
		buildSite(t, env, map[string]string{"page.html": "X"})
		s := env.open(t, Blockers{})
		wantReason(t, s, "")
		l := s.Lang("zh", env.pub)
		if emitCore(t, l, env.pub, "page.html", "X") {
			t.Fatal("first call equals the snapshot and must be skipped")
		}
		if !emitCore(t, l, env.pub, "page.html", "Y") {
			t.Fatal("second call differs and must be written")
		}
		if !emitCore(t, l, env.pub, "page.html", "X") {
			t.Fatal("third call must be written: the disk now holds Y")
		}
		if got := readOut(t, env.pub, "page.html"); got != "X" {
			t.Fatalf("disk = %q, want X", got)
		}
		if st := s.Stats(); st.Written != 1 || st.Skipped != 0 {
			t.Fatalf("Stats() = %+v", st)
		}
		finishOK(t, s)
	})
	t.Run("static", func(t *testing.T) {
		env := newSessionEnv(t)
		srcDir := t.TempDir()
		project := writeSource(t, srcDir, "project.css", "P")
		theme := writeSource(t, srcDir, "theme.css", "theme-version")
		s := env.open(t, Blockers{})
		emitStatic(t, s.Lang("zh", env.pub), env.pub, "style.css", project)
		finishOK(t, s)

		s2 := env.open(t, Blockers{})
		wantReason(t, s2, "")
		l2 := s2.Lang("zh", env.pub)
		if emitStatic(t, l2, env.pub, "style.css", project) {
			t.Fatal("first copy equals the snapshot and must be skipped")
		}
		if !emitStatic(t, l2, env.pub, "style.css", theme) {
			t.Fatal("second copy differs and must be written")
		}
		if !emitStatic(t, l2, env.pub, "style.css", project) {
			t.Fatal("third copy must be written even though size and mtime match")
		}
		if got := readOut(t, env.pub, "style.css"); got != "P" {
			t.Fatalf("disk = %q, want P", got)
		}
		finishOK(t, s2)
	})
}

func TestCheckCoreWritesWhenPreviousSourceDiffers(t *testing.T) {
	env := newSessionEnv(t)
	src := writeSource(t, t.TempDir(), "a.css", "body{}")
	s := env.open(t, Blockers{})
	emitStatic(t, s.Lang("zh", env.pub), env.pub, "a.css", src)
	finishOK(t, s)

	s2 := env.open(t, Blockers{})
	wantReason(t, s2, "")
	if !s2.Lang("zh", env.pub).CheckCore("a.css", hashOf("body{}")) {
		t.Fatal("a core write over a previous static entry must be written")
	}
	finishOK(t, s2)
}

func TestFullModeCheckStaticAlwaysHashes(t *testing.T) {
	env := newSessionEnv(t)
	s := env.open(t, Blockers{})
	wantReason(t, s, ReasonNoSnapshot)
	l := s.Lang("zh", env.pub)
	calls := 0
	for i := 0; i < 2; i++ {
		write, err := l.CheckStatic("a.css", 6, 6, func() ([32]byte, error) {
			calls++
			return hashOf("body{}"), nil
		})
		if err != nil || !write {
			t.Fatalf("CheckStatic = %v, %v; full mode must write", write, err)
		}
	}
	if calls != 2 {
		t.Fatalf("hash calls = %d, want 2: full mode must hash every copy", calls)
	}
	wantErr := errors.New("read failed")
	if _, err := l.CheckStatic("b.css", 1, 1, func() ([32]byte, error) {
		return [32]byte{}, wantErr
	}); !errors.Is(err, wantErr) {
		t.Fatalf("CheckStatic error = %v, want %v", err, wantErr)
	}
	if err := s.Finish(errors.New("stop")); err != nil {
		t.Fatal(err)
	}
}

// A full build must not trust the previous snapshot's ownership: here the
// default language moved from zh to en, so the root now belongs to en.
func TestFullModeIgnoresPreviousOwnership(t *testing.T) {
	env := newSessionEnv(t)
	old := &Snapshot{Header: baseHeader(), Entries: map[string]*Entry{
		"img-480w.jpg": {Path: "img-480w.jpg", Lang: "zh", Source: SourceDerived, FinalHash: Hash(hashOf("jpeg"))},
	}}
	if err := old.Save(env.dir); err != nil {
		t.Fatal(err)
	}
	header := baseHeader()
	header.ConfigHash = Hash{2}
	s := Open(SessionOptions{Dir: env.dir, PublishDir: env.pub, Header: header, Workers: 2, Logf: t.Logf})
	wantReason(t, s, ReasonConfig)
	zhDir := filepath.Join(env.pub, "zh")
	en := s.Lang("en", env.pub)
	zh := s.Lang("zh", zhDir)
	emitCore(t, en, env.pub, "index.html", "en home")
	emitCore(t, zh, zhDir, "index.html", "zh home")
	writeOut(t, env.pub, "img-480w.jpg", "jpeg") // hook phase
	scanOK(t, en)
	scanOK(t, zh)
	finishOK(t, s)

	snap := loadSnap(t, env.dir)
	assertStrings(t, "entries", sortedKeys(snap), []string{"img-480w.jpg", "index.html", "zh/index.html"})
	if e := snap.Entries["img-480w.jpg"]; e.Source != SourceDerived || e.Lang != "en" || e.FinalHash != Hash(hashOf("jpeg")) {
		t.Fatalf("img-480w.jpg entry = %+v, want derived owned by en", e)
	}
	if e := snap.Entries["zh/index.html"]; e.Lang != "zh" {
		t.Fatalf("zh/index.html entry = %+v", e)
	}
}

func TestCheckStaticHashesOnlyWhenStatDiffers(t *testing.T) {
	env := newSessionEnv(t)
	src := writeSource(t, t.TempDir(), "a.css", "body{}")
	// A source mtime close to the build start is saved as unknown; only an
	// older one allows the stat fast path.
	setOld(t, src, oldTime.Add(time.Hour))
	s := env.open(t, Blockers{})
	emitStatic(t, s.Lang("zh", env.pub), env.pub, "a.css", src)
	finishOK(t, s)

	s2 := env.open(t, Blockers{})
	wantReason(t, s2, "")
	l := s2.Lang("zh", env.pub)
	info, err := os.Stat(src)
	if err != nil {
		t.Fatal(err)
	}
	write, err := l.CheckStatic("a.css", info.Size(), info.ModTime().UnixNano(), func() ([32]byte, error) {
		t.Error("hash must not be called when size and mtime match")
		return [32]byte{}, nil
	})
	if err != nil || write {
		t.Fatalf("CheckStatic = %v, %v; want skip", write, err)
	}
	finishOK(t, s2)

	if err := os.Chtimes(src, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	s3 := env.open(t, Blockers{})
	wantReason(t, s3, "")
	l3 := s3.Lang("zh", env.pub)
	calls := 0
	write, err = l3.CheckStatic("a.css", info.Size(), oldTime.UnixNano(), func() ([32]byte, error) {
		calls++
		return hashOf("body{}"), nil
	})
	if err != nil || write || calls != 1 {
		t.Fatalf("CheckStatic = %v, %v, hash calls %d; want skip after one hash", write, err, calls)
	}
	finishOK(t, s3)
	if e := loadSnap(t, env.dir).Entries["a.css"]; e.SrcModNS != oldTime.UnixNano() {
		t.Fatalf("SrcModNS = %d, want refreshed %d", e.SrcModNS, oldTime.UnixNano())
	}

	s4 := env.open(t, Blockers{})
	wantReason(t, s4, "")
	wantErr := errors.New("read failed")
	if _, err := s4.Lang("zh", env.pub).CheckStatic("a.css", 99, 99, func() ([32]byte, error) {
		return [32]byte{}, wantErr
	}); !errors.Is(err, wantErr) {
		t.Fatalf("CheckStatic error = %v, want %v", err, wantErr)
	}
	if err := s4.Finish(errors.New("stop")); err != nil {
		t.Fatal(err)
	}
}

func TestRemoveStaleDeletesAndPrunes(t *testing.T) {
	env := newSessionEnv(t)
	buildSite(t, env, map[string]string{"index.html": "I", "old/index.html": "O"})

	s := env.open(t, Blockers{})
	wantReason(t, s, "")
	l := s.Lang("zh", env.pub)
	emitCore(t, l, env.pub, "index.html", "I")
	removed, err := l.RemoveStale()
	if err != nil {
		t.Fatal(err)
	}
	assertStrings(t, "removed", removed, []string{"old/index.html"})
	assertGone(t, diskPath(env.pub, "old/index.html"))
	assertGone(t, diskPath(env.pub, "old"))
	assertExists(t, env.pub)
	if got := s.Stats().Removed; got != 1 {
		t.Fatalf("Removed = %d, want 1", got)
	}
	_, deltaRemoved := l.Delta()
	assertStrings(t, "Delta removed", deltaRemoved, []string{"old/index.html"})
	assertStrings(t, "RemovedPaths", s.RemovedPaths(), []string{"old/index.html"})
	scanOK(t, l)
	finishOK(t, s)
	assertStrings(t, "entries", sortedKeys(loadSnap(t, env.dir)), []string{"index.html"})
}

// A static file renamed only by case ("Robots.txt" -> "robots.txt") on a
// case-insensitive file system: the new name opens the old file, so the
// stale entry must not be removed, or the only copy of the new output goes.
func TestRemoveStaleSkipsCaseAlias(t *testing.T) {
	env := newSessionEnv(t)
	upper := writeSource(t, t.TempDir(), "Robots.txt", "User-agent: *\n")
	s := env.open(t, Blockers{})
	l := s.Lang("zh", env.pub)
	emitStatic(t, l, env.pub, "Robots.txt", upper)
	scanOK(t, l)
	finishOK(t, s)

	upperInfo, err := os.Stat(diskPath(env.pub, "Robots.txt"))
	if err != nil {
		t.Fatal(err)
	}
	lowerInfo, err := os.Stat(diskPath(env.pub, "robots.txt"))
	if err != nil || !os.SameFile(upperInfo, lowerInfo) {
		t.Skip("this file system distinguishes Robots.txt from robots.txt")
	}

	const want = "User-agent: *\nDisallow:\n"
	lower := writeSource(t, t.TempDir(), "robots.txt", want)
	s2 := env.open(t, Blockers{})
	wantReason(t, s2, "")
	l2 := s2.Lang("zh", env.pub)
	if !emitStatic(t, l2, env.pub, "robots.txt", lower) {
		t.Fatal("robots.txt has no previous entry and must be written")
	}
	removed, err := l2.RemoveStale()
	if err != nil {
		t.Fatal(err)
	}
	assertStrings(t, "removed", removed, nil)
	assertStrings(t, "RemovedPaths", s2.RemovedPaths(), nil)
	if got := readOut(t, env.pub, "robots.txt"); got != want {
		t.Fatalf("robots.txt = %q, want %q", got, want)
	}
	scanOK(t, l2)
	finishOK(t, s2)
	if s2.Result() != nil {
		t.Fatal("a run that kept a case alias must not save a snapshot")
	}
	if !InProgress(env.dir) {
		t.Fatal("the marker must stay so the next build is full")
	}
	if _, ok := loadSnap(t, env.dir).Entries["robots.txt"]; ok {
		t.Fatal("the previous snapshot was replaced")
	}
}

func TestRemoveStaleLeavesOtherLanguageAndDerived(t *testing.T) {
	env := newSessionEnv(t)
	enDir := filepath.Join(env.pub, "en")

	s := env.open(t, Blockers{})
	zh := s.Lang("zh", env.pub)
	emitCore(t, zh, env.pub, "index.html", "zh home")
	emitCore(t, zh, env.pub, "old.html", "old")
	writeOut(t, env.pub, "thumb.jpg", "img") // a plugin's output
	scanOK(t, zh)
	en := s.Lang("en", enDir)
	emitCore(t, en, enDir, "index.html", "en home")
	scanOK(t, en)
	finishOK(t, s)

	snap := loadSnap(t, env.dir)
	if e := snap.Entries["thumb.jpg"]; e == nil || e.Source != SourceDerived || e.Lang != "zh" {
		t.Fatalf("thumb.jpg entry = %+v", e)
	}
	if e := snap.Entries["en/index.html"]; e == nil || e.Lang != "en" || e.Source != SourceCore {
		t.Fatalf("en/index.html entry = %+v", e)
	}

	s2 := env.open(t, Blockers{})
	wantReason(t, s2, "")
	zh2 := s2.Lang("zh", env.pub)
	emitCore(t, zh2, env.pub, "index.html", "zh home")
	removed, err := zh2.RemoveStale()
	if err != nil {
		t.Fatal(err)
	}
	assertStrings(t, "removed", removed, []string{"old.html"})
	assertExists(t, diskPath(env.pub, "en/index.html"))
	assertExists(t, diskPath(env.pub, "thumb.jpg"))
	scanOK(t, zh2)
	en2 := s2.Lang("en", enDir)
	if emitCore(t, en2, enDir, "index.html", "en home") {
		t.Fatal("unchanged en/index.html must be skipped")
	}
	if removed, err := en2.RemoveStale(); err != nil || len(removed) != 0 {
		t.Fatalf("en RemoveStale = %v, %v", removed, err)
	}
	scanOK(t, en2)
	finishOK(t, s2)

	snap = loadSnap(t, env.dir)
	assertStrings(t, "entries", sortedKeys(snap), []string{"en/index.html", "index.html", "thumb.jpg"})
	if e := snap.Entries["thumb.jpg"]; e.Source != SourceDerived || e.Lang != "zh" || e.FinalHash != Hash(hashOf("img")) {
		t.Fatalf("thumb.jpg entry = %+v", e)
	}
	if e := snap.Entries["en/index.html"]; e.Lang != "en" {
		t.Fatalf("en/index.html entry = %+v", e)
	}
}

func TestScanAfterHooksCapturesPluginRewrite(t *testing.T) {
	env := newSessionEnv(t)
	s := env.open(t, Blockers{})
	l := s.Lang("zh", env.pub)
	emitCore(t, l, env.pub, "index.html", "<p>a</p>")
	writeOut(t, env.pub, "index.html", "<p>a</p><!--processed-->") // hook rewrite
	scanOK(t, l)
	finishOK(t, s)

	e := loadSnap(t, env.dir).Entries["index.html"]
	if e.CoreHash != Hash(hashOf("<p>a</p>")) || e.FinalHash != Hash(hashOf("<p>a</p><!--processed-->")) {
		t.Fatalf("entry = %+v, want core and final hashes to differ", e)
	}

	s2 := env.open(t, Blockers{})
	wantReason(t, s2, "")
	l2 := s2.Lang("zh", env.pub)
	if emitCore(t, l2, env.pub, "index.html", "<p>a</p>") {
		t.Fatal("same core bytes must be skipped")
	}
	if got := readOut(t, env.pub, "index.html"); got != "<p>a</p><!--processed-->" {
		t.Fatalf("disk = %q, want the hook's output", got)
	}
	scanOK(t, l2)
	finishOK(t, s2)
	if e := loadSnap(t, env.dir).Entries["index.html"]; e.FinalHash != Hash(hashOf("<p>a</p><!--processed-->")) {
		t.Fatalf("FinalHash not kept: %+v", e)
	}
}

func TestScanAfterHooksRecordsDerived(t *testing.T) {
	env := newSessionEnv(t)
	s := env.open(t, Blockers{})
	l := s.Lang("zh", env.pub)
	emitCore(t, l, env.pub, "index.html", "home")
	writeOut(t, env.pub, "img-480w.jpg", "jpeg")
	writeOut(t, env.pub, "assets/.huan-tmp-123", "partial")
	scanOK(t, l)
	assertGone(t, diskPath(env.pub, "assets/.huan-tmp-123"))
	finishOK(t, s)

	snap := loadSnap(t, env.dir)
	assertStrings(t, "entries", sortedKeys(snap), []string{"img-480w.jpg", "index.html"})
	if e := snap.Entries["img-480w.jpg"]; e.Source != SourceDerived || e.Lang != "zh" || e.FinalHash != Hash(hashOf("jpeg")) {
		t.Fatalf("derived entry = %+v", e)
	}

	s2 := env.open(t, Blockers{})
	wantReason(t, s2, "")
	l2 := s2.Lang("zh", env.pub)
	emitCore(t, l2, env.pub, "index.html", "home")
	scanOK(t, l2)
	if !l2.Present("img-480w.jpg") || !l2.Present("index.html") {
		t.Fatal("derived and produced files must be present")
	}
	if l2.Present("missing.jpg") {
		t.Fatal("missing.jpg must not be present")
	}
	finishOK(t, s2)
	if e := loadSnap(t, env.dir).Entries["img-480w.jpg"]; e == nil || e.Source != SourceDerived {
		t.Fatalf("derived entry not carried over: %+v", e)
	}
}

// A produced file that is gone after the hooks never ends in a saved
// snapshot; an incremental build also fails, because its publish dir now
// lacks output a clean build has.
func TestScanAfterHooksMissingProducedInvalidates(t *testing.T) {
	t.Run("incremental", func(t *testing.T) {
		env := newSessionEnv(t)
		buildSite(t, env, map[string]string{"a.html": "A", "b.html": "B"})
		s := env.open(t, Blockers{})
		wantReason(t, s, "")
		l := s.Lang("zh", env.pub)
		emitCore(t, l, env.pub, "a.html", "A")
		emitCore(t, l, env.pub, "b.html", "B2")
		if err := os.Remove(diskPath(env.pub, "b.html")); err != nil { // a plugin removed it
			t.Fatal(err)
		}
		err := l.ScanAfterHooks()
		if err == nil || !strings.Contains(err.Error(), "output b.html vanished") {
			t.Fatalf("ScanAfterHooks = %v, want the vanished-output error", err)
		}
		finishOK(t, s)
		if s.Result() != nil {
			t.Fatal("Result() must be nil")
		}
		if !InProgress(env.dir) {
			t.Fatal("the marker must stay so the next build is full")
		}
		if e := loadSnap(t, env.dir).Entries["b.html"]; e == nil || e.FinalHash != Hash(hashOf("B")) {
			t.Fatalf("the previous snapshot was replaced: b.html entry = %+v", e)
		}
	})
	t.Run("full", func(t *testing.T) {
		env := newSessionEnv(t)
		s := env.open(t, Blockers{})
		wantReason(t, s, ReasonNoSnapshot)
		l := s.Lang("zh", env.pub)
		emitCore(t, l, env.pub, "a.html", "A")
		emitCore(t, l, env.pub, "b.html", "B")
		if err := os.Remove(diskPath(env.pub, "b.html")); err != nil {
			t.Fatal(err)
		}
		scanOK(t, l)
		finishOK(t, s)
		if s.Result() != nil {
			t.Fatal("Result() must be nil")
		}
		if _, err := Load(env.dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("Load = %v, want no snapshot", err)
		}
	})
}

// A produced path whose write failed is missing or stale on disk, but it did
// not vanish: the scan must not fail the build for it, and nothing is saved.
func TestScanAfterHooksFailedWriteIsNotVanished(t *testing.T) {
	env := newSessionEnv(t)
	buildSite(t, env, map[string]string{"a.html": "A", "b.html": "B"})
	s := env.open(t, Blockers{})
	wantReason(t, s, "")
	l := s.Lang("zh", env.pub)
	emitCore(t, l, env.pub, "a.html", "A")
	if !l.CheckCore("b.html", hashOf("B2")) {
		t.Fatal("changed b.html must be written")
	}
	// The Writer's write failed and left nothing at the path.
	if err := os.Remove(diskPath(env.pub, "b.html")); err != nil {
		t.Fatal(err)
	}
	l.WriteFailed("b.html")
	scanOK(t, l)
	finishOK(t, s)
	if s.Result() != nil {
		t.Fatal("Result() must be nil after a failed write")
	}
	if !InProgress(env.dir) {
		t.Fatal("the marker must stay so the next build is full")
	}
	if e := loadSnap(t, env.dir).Entries["b.html"]; e == nil || e.FinalHash != Hash(hashOf("B")) {
		t.Fatalf("the previous snapshot was replaced: b.html entry = %+v", e)
	}
}

// Only a directory name aliases ("About/x.html" before, "about/y.html" now)
// on a case-insensitive file system: y.html lands in the old About/ dir. The
// walk must not record About/y.html as derived next to about/y.html, and the
// run must not save a snapshot.
func TestScanAfterHooksDirCaseAliasInvalidates(t *testing.T) {
	env := newSessionEnv(t)
	buildSite(t, env, map[string]string{"About/x.html": "X"})
	upper, err := os.Stat(diskPath(env.pub, "About/x.html"))
	if err != nil {
		t.Fatal(err)
	}
	lower, err := os.Stat(diskPath(env.pub, "about/x.html"))
	if err != nil || !os.SameFile(upper, lower) {
		t.Skip("this file system distinguishes About/ from about/")
	}

	s := env.open(t, Blockers{})
	wantReason(t, s, "")
	l := s.Lang("zh", env.pub)
	if !emitCore(t, l, env.pub, "about/y.html", "Y") {
		t.Fatal("about/y.html has no previous entry and must be written")
	}
	if _, err := l.RemoveStale(); err != nil {
		t.Fatal(err)
	}
	scanOK(t, l)
	finishOK(t, s)
	if s.Result() != nil {
		t.Fatal("a run whose output landed in a case-aliased directory must not save a snapshot")
	}
	if !InProgress(env.dir) {
		t.Fatal("the marker must stay so the next build is full")
	}
	snap := loadSnap(t, env.dir)
	if _, ok := snap.Entries["About/y.html"]; ok {
		t.Fatal("the alias was recorded as derived output")
	}
	if _, ok := snap.Entries["About/x.html"]; !ok {
		t.Fatal("the previous snapshot was replaced")
	}
}

// An mtime inside the racy window of the build start is saved as unknown, so
// the next build hashes the file: here a same-size, same-mtime edit is
// caught. Once the file is old, a later build saves its real mtime again.
func TestRacyMtimeIsSavedUnknownAndRehashed(t *testing.T) {
	env := newSessionEnv(t)
	files := []string{"fresh.html", "tamper.html", "old.html", "p0.html", "p1.html", "p2.html", "p3.html", "p4.html"}
	s := env.open(t, Blockers{})
	l := s.Lang("zh", env.pub)
	for _, rel := range files {
		emitCore(t, l, env.pub, rel, "AAAA")
	}
	setOld(t, diskPath(env.pub, "old.html"), oldTime)
	scanOK(t, l)
	finishOK(t, s)
	snap := loadSnap(t, env.dir)
	for _, rel := range []string{"fresh.html", "tamper.html"} {
		if got := snap.Entries[rel].ModNS; got != unknownModNS {
			t.Fatalf("%s ModNS = %d, want %d for an mtime inside the racy window", rel, got, unknownModNS)
		}
	}
	if got := snap.Entries["old.html"].ModNS; got != oldTime.UnixNano() {
		t.Fatalf("old.html ModNS = %d, want the real %d", got, oldTime.UnixNano())
	}

	// Same size and mtime, other bytes: only a hash tells them apart.
	tamper := diskPath(env.pub, "tamper.html")
	info, err := os.Stat(tamper)
	if err != nil {
		t.Fatal(err)
	}
	writeOut(t, env.pub, "tamper.html", "XXXX")
	setOld(t, tamper, info.ModTime())

	withClockOffset(t, time.Minute) // every file is old for the next build
	s2 := env.open(t, Blockers{})
	wantReason(t, s2, "")
	if got := s2.Stats().Untrusted; got != 1 {
		t.Fatalf("Untrusted = %d, want 1: the tampered file was not rehashed", got)
	}
	l2 := s2.Lang("zh", env.pub)
	for _, rel := range files {
		if write := emitCore(t, l2, env.pub, rel, "AAAA"); write != (rel == "tamper.html") {
			t.Fatalf("CheckCore(%s) = %v", rel, write)
		}
	}
	scanOK(t, l2)
	finishOK(t, s2)
	snap = loadSnap(t, env.dir)
	for _, rel := range files {
		info, err := os.Stat(diskPath(env.pub, rel))
		if err != nil {
			t.Fatal(err)
		}
		if got := snap.Entries[rel].ModNS; got != info.ModTime().UnixNano() {
			t.Fatalf("%s ModNS = %d, want the real %d", rel, got, info.ModTime().UnixNano())
		}
	}
}

// With several static writers the saved source stat describes only the last
// one, so it must never allow the stat fast path.
func TestStaticPathWithTwoWritersForgetsSrcModNS(t *testing.T) {
	env := newSessionEnv(t)
	srcDir := t.TempDir()
	theme := writeSource(t, srcDir, "theme.css", "T")
	project := writeSource(t, srcDir, "project.css", "P")
	single := writeSource(t, srcDir, "single.css", "S")
	for _, src := range []string{theme, project, single} {
		setOld(t, src, oldTime)
	}
	s := env.open(t, Blockers{})
	l := s.Lang("zh", env.pub)
	emitStatic(t, l, env.pub, "style.css", theme)
	emitStatic(t, l, env.pub, "style.css", project)
	emitStatic(t, l, env.pub, "single.css", single)
	scanOK(t, l)
	finishOK(t, s)
	snap := loadSnap(t, env.dir)
	if e := snap.Entries["style.css"]; e.SrcModNS != unknownModNS || e.CoreHash != Hash(hashOf("P")) {
		t.Fatalf("style.css entry = %+v, want SrcModNS %d and the project hash", e, unknownModNS)
	}
	if e := snap.Entries["single.css"]; e.SrcModNS != oldTime.UnixNano() {
		t.Fatalf("single.css SrcModNS = %d, want the real %d", e.SrcModNS, oldTime.UnixNano())
	}
}

// A file one language writes into another language's output dir survives a
// full build only if the owner writes it again (the owner's clean drops it
// otherwise), so only a file the owner did not rewrite blocks the snapshot.
func TestCrossLanguageWriteInvalidates(t *testing.T) {
	t.Run("owner does not rewrite", func(t *testing.T) {
		env := newSessionEnv(t)
		enDir := filepath.Join(env.pub, "en")
		s := env.open(t, Blockers{})
		zh := s.Lang("zh", env.pub)
		en := s.Lang("en", enDir)
		emitCore(t, zh, env.pub, "index.html", "zh")
		emitCore(t, zh, env.pub, "en/llms.txt", "written by zh")
		scanOK(t, zh)
		emitCore(t, en, enDir, "index.html", "en")
		scanOK(t, en)
		finishOK(t, s)
		if s.Result() != nil {
			t.Fatal("a file stranded in another language's dir must prevent the snapshot")
		}
		if _, err := Load(env.dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("Load = %v, want no snapshot", err)
		}
	})
	t.Run("owner rewrites", func(t *testing.T) {
		env := newSessionEnv(t)
		enDir := filepath.Join(env.pub, "en")
		s := env.open(t, Blockers{})
		zh := s.Lang("zh", env.pub)
		en := s.Lang("en", enDir)
		emitCore(t, zh, env.pub, "index.html", "zh")
		emitCore(t, zh, env.pub, "en/llms.txt", "written by zh")
		scanOK(t, zh)
		emitCore(t, en, enDir, "llms.txt", "written by en")
		scanOK(t, en)
		finishOK(t, s)
		if e := loadSnap(t, env.dir).Entries["en/llms.txt"]; e == nil || e.Lang != "en" || e.FinalHash != Hash(hashOf("written by en")) {
			t.Fatalf("en/llms.txt entry = %+v, want en's file", e)
		}
	})
}

func TestMarkUnsettledForcesRewriteNextTime(t *testing.T) {
	env := newSessionEnv(t)
	s := env.open(t, Blockers{})
	l := s.Lang("zh", env.pub)
	emitCore(t, l, env.pub, "a.html", "A")
	emitCore(t, l, env.pub, "b.html", "B")
	l.MarkUnsettled([]string{"a.html", "unknown.html"})
	scanOK(t, l)
	finishOK(t, s)

	snap := loadSnap(t, env.dir)
	if !snap.Entries["a.html"].Unsettled || snap.Entries["b.html"].Unsettled {
		t.Fatal("only a.html must be saved unsettled")
	}
	if _, ok := snap.Entries["unknown.html"]; ok {
		t.Fatal("unknown paths must be ignored")
	}

	s2 := env.open(t, Blockers{})
	wantReason(t, s2, "")
	l2 := s2.Lang("zh", env.pub)
	if !emitCore(t, l2, env.pub, "a.html", "A") {
		t.Fatal("unsettled a.html must be rewritten")
	}
	if emitCore(t, l2, env.pub, "b.html", "B") {
		t.Fatal("settled b.html must be skipped")
	}
	scanOK(t, l2)
	finishOK(t, s2)
	if loadSnap(t, env.dir).Entries["a.html"].Unsettled {
		t.Fatal("a.html was not marked again and must be settled now")
	}
}

func TestFinishKeepsMarkerOnError(t *testing.T) {
	cases := []struct {
		name string
		fail func(*Session) error
	}{
		{"build error", func(s *Session) error { return s.Finish(errors.New("x")) }},
		{"hook failed", func(s *Session) error { s.HookFailed(); return s.Finish(nil) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newSessionEnv(t)
			buildSite(t, env, map[string]string{"a.html": "A"})
			s := env.open(t, Blockers{})
			wantReason(t, s, "")
			emitCore(t, s.Lang("zh", env.pub), env.pub, "new.html", "N")
			if err := tc.fail(s); err != nil {
				t.Fatalf("Finish: %v", err)
			}
			if !InProgress(env.dir) {
				t.Fatal("marker must stay after a failed build")
			}
			if s.Result() != nil {
				t.Fatal("Result() must be nil after a failed build")
			}
			if _, ok := loadSnap(t, env.dir).Entries["new.html"]; ok {
				t.Fatal("a failed build must not save a snapshot")
			}
			next := env.open(t, Blockers{})
			wantReason(t, next, ReasonInProgress)
			if err := next.Finish(errors.New("stop")); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestInvalidateBlocksSave(t *testing.T) {
	env := newSessionEnv(t)
	buildSite(t, env, map[string]string{"a.html": "A"})
	s := env.open(t, Blockers{})
	wantReason(t, s, "")
	l := s.Lang("zh", env.pub)
	emitCore(t, l, env.pub, "new.html", "N")
	scanOK(t, l)
	s.Invalidate()
	finishOK(t, s)
	if s.Result() != nil {
		t.Fatal("Result() must be nil after Invalidate")
	}
	if !InProgress(env.dir) {
		t.Fatal("marker must stay after Invalidate")
	}
	if _, ok := loadSnap(t, env.dir).Entries["new.html"]; ok {
		t.Fatal("an invalidated run must not save a snapshot")
	}
	next := env.open(t, Blockers{})
	wantReason(t, next, ReasonInProgress)
	if err := next.Finish(errors.New("stop")); err != nil {
		t.Fatal(err)
	}
}

func TestTrackedFalseOutsidePublishDir(t *testing.T) {
	env := newSessionEnv(t)
	s := env.open(t, Blockers{})
	defer func() { _ = s.Finish(errors.New("stop")) }()
	if !s.Lang("zh", env.pub).Tracked() {
		t.Error("the publish root must be tracked")
	}
	if !s.Lang("en", filepath.Join(env.pub, "en")).Tracked() {
		t.Error("a dir below the publish root must be tracked")
	}
	if s.Lang("fr", t.TempDir()).Tracked() {
		t.Error("a dir outside the publish root must not be tracked")
	}
	if s.Lang("de", filepath.Join(env.pub, "..", "elsewhere")).Tracked() {
		t.Error("a sibling of the publish root must not be tracked")
	}
}

func TestOpenWhenLockedIsDisabled(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("locking only supported on linux and darwin")
	}
	env := newSessionEnv(t)
	buildSite(t, env, map[string]string{"a.html": "A"})
	before, err := os.ReadFile(filepath.Join(env.dir, snapshotFileName))
	if err != nil {
		t.Fatal(err)
	}
	if err := MarkInProgress(env.dir); err != nil {
		t.Fatal(err)
	}
	unlock, ok, err := Lock(env.dir)
	if err != nil || !ok {
		t.Fatalf("Lock: ok=%v err=%v", ok, err)
	}
	defer unlock()

	s := env.open(t, Blockers{})
	wantReason(t, s, ReasonLocked)
	if !s.Disabled() || s.Incremental() {
		t.Fatalf("Disabled=%v Incremental=%v", s.Disabled(), s.Incremental())
	}
	l := s.Lang("zh", env.pub)
	if !l.CheckCore("a.html", hashOf("A")) {
		t.Fatal("a disabled session must always write")
	}
	write, err := l.CheckStatic("s.css", 1, 1, func() ([32]byte, error) {
		t.Error("a disabled session must not hash")
		return [32]byte{}, nil
	})
	if err != nil || !write {
		t.Fatalf("CheckStatic = %v, %v", write, err)
	}
	if err := s.Finish(nil); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(filepath.Join(env.dir, snapshotFileName))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("a locked session must not write a snapshot")
	}
	if !InProgress(env.dir) {
		t.Fatal("a locked session must not touch the marker")
	}
}

func TestDisabledReasonsSaveNothing(t *testing.T) {
	cases := []struct {
		name string
		b    Blockers
		want Reason
	}{
		{"clean disabled", Blockers{CleanDisabled: true}, ReasonNoClean},
		{"output is source", Blockers{OutputIsSource: true}, ReasonNoClean},
		{"image processor", Blockers{ImageProcessor: true}, ReasonImageProcessor},
		{"theme hooks", Blockers{ThemeHooks: true}, ReasonThemeHooks},
		{"no cache", Blockers{NoCache: true}, ReasonForced},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newSessionEnv(t)
			s := env.open(t, tc.b)
			wantReason(t, s, tc.want)
			if !s.Disabled() || s.Incremental() {
				t.Fatalf("Disabled=%v Incremental=%v", s.Disabled(), s.Incremental())
			}
			l := s.Lang("zh", env.pub)
			if !emitCore(t, l, env.pub, "a.html", "A") {
				t.Fatal("a disabled session must always write")
			}
			l.MarkUnsettled([]string{"a.html"})
			if removed, err := l.RemoveStale(); err != nil || len(removed) != 0 {
				t.Fatalf("RemoveStale = %v, %v", removed, err)
			}
			scanOK(t, l)
			if !l.Present("a.html") {
				t.Fatal("Present must fall back to the file system")
			}
			finishOK(t, s)
			if s.Result() != nil {
				t.Fatal("Result() must be nil")
			}
			if st := s.Stats(); st != (Stats{}) {
				t.Fatalf("Stats() = %+v, want zero", st)
			}
			if _, err := os.Lstat(env.dir); !os.IsNotExist(err) {
				t.Fatalf("snapshot dir must not be created, Lstat err = %v", err)
			}
		})
	}
}

func TestPresentIgnoresNotYetBuiltLanguage(t *testing.T) {
	env := newSessionEnv(t)
	enDir := filepath.Join(env.pub, "en")
	src := writeSource(t, t.TempDir(), "a.css", "body{}")
	setOld(t, src, oldTime) // outside the racy window: the stat fast path applies

	s := env.open(t, Blockers{})
	zh := s.Lang("zh", env.pub)
	emitCore(t, zh, env.pub, "index.html", "zh")
	scanOK(t, zh)
	en := s.Lang("en", enDir)
	emitStatic(t, en, enDir, "css/a.css", src)
	scanOK(t, en)
	finishOK(t, s)
	if e := loadSnap(t, env.dir).Entries["en/css/a.css"]; e == nil || e.Lang != "en" || e.Source != SourceStatic {
		t.Fatalf("en/css/a.css entry = %+v", e)
	}

	s2 := env.open(t, Blockers{})
	wantReason(t, s2, "")
	zh2 := s2.Lang("zh", env.pub)
	if emitCore(t, zh2, env.pub, "index.html", "zh") {
		t.Fatal("unchanged index.html must be skipped")
	}
	assertExists(t, diskPath(env.pub, "en/css/a.css"))
	if zh2.Present("en/css/a.css") {
		t.Fatal("en/css/a.css is not built yet in this run")
	}
	if !zh2.Present("index.html") {
		t.Fatal("index.html was produced this run")
	}
	scanOK(t, zh2)
	if zh2.Present("en/css/a.css") {
		t.Fatal("zh's scan must not claim en's file as derived")
	}
	en2 := s2.Lang("en", enDir)
	if s2.Lang("en", enDir) != en2 {
		t.Fatal("Lang must return the same LangSession for the same code")
	}
	info, err := os.Stat(src)
	if err != nil {
		t.Fatal(err)
	}
	write, err := en2.CheckStatic("css/a.css", info.Size(), info.ModTime().UnixNano(), func() ([32]byte, error) {
		t.Error("hash must not be called when size and mtime match")
		return [32]byte{}, nil
	})
	if err != nil || write {
		t.Fatalf("CheckStatic = %v, %v; want skip", write, err)
	}
	if !zh2.Present("en/css/a.css") || !en2.Present("css/a.css") {
		t.Fatal("en/css/a.css is produced now")
	}
	scanOK(t, en2)
	finishOK(t, s2)
	snap := loadSnap(t, env.dir)
	assertStrings(t, "entries", sortedKeys(snap), []string{"en/css/a.css", "index.html"})
	if snap.Entries["en/css/a.css"].Lang != "en" {
		t.Fatal("en/css/a.css must stay owned by en")
	}
}

func TestStalePath(t *testing.T) {
	env := newSessionEnv(t)
	enDir := filepath.Join(env.pub, "en")
	s := env.open(t, Blockers{})
	zh := s.Lang("zh", env.pub)
	for _, rel := range []string{"b.html", "d/x.html", "d/y.html"} {
		emitCore(t, zh, env.pub, rel, rel)
	}
	if zh.StalePath("b.html") {
		t.Fatal("StalePath must be false in full mode")
	}
	scanOK(t, zh)
	en := s.Lang("en", enDir)
	emitCore(t, en, enDir, "z.html", "z")
	scanOK(t, en)
	finishOK(t, s)

	s2 := env.open(t, Blockers{})
	wantReason(t, s2, "")
	zh2 := s2.Lang("zh", env.pub)
	s2.Lang("en", enDir)
	if !zh2.StalePath("b.html") {
		t.Fatal("b.html is a stale file of zh")
	}
	if !zh2.StalePath("d") {
		t.Fatal("d holds only stale files of zh")
	}
	if zh2.StalePath("en") {
		t.Fatal("en is another language's output dir")
	}
	if zh2.StalePath("nope") {
		t.Fatal("a missing path is not stale")
	}
	emitCore(t, zh2, env.pub, "d/x.html", "d/x.html")
	if zh2.StalePath("d") || zh2.StalePath("d/x.html") {
		t.Fatal("d/x.html was produced this run")
	}
	if err := s2.Finish(errors.New("stop")); err != nil {
		t.Fatal(err)
	}
}

func TestMemoryOnlySession(t *testing.T) {
	root := t.TempDir()
	pub := filepath.Join(root, "public")
	if err := os.MkdirAll(pub, 0o755); err != nil {
		t.Fatal(err)
	}
	opts := SessionOptions{PublishDir: pub, Header: baseHeader(), Logf: t.Logf}
	s := Open(opts)
	wantReason(t, s, ReasonNoSnapshot)
	l := s.Lang("zh", pub)
	emitCore(t, l, pub, "a.html", "A")
	scanOK(t, l)
	finishOK(t, s)
	prev := s.Result()
	if prev == nil || prev.Entries["a.html"] == nil {
		t.Fatalf("Result() = %+v", prev)
	}

	opts.Prev = prev
	s2 := Open(opts)
	wantReason(t, s2, "")
	l2 := s2.Lang("zh", pub)
	if emitCore(t, l2, pub, "a.html", "A") {
		t.Fatal("unchanged a.html must be skipped")
	}
	scanOK(t, l2)
	finishOK(t, s2)
	if r := s2.Result(); r == nil || r.Entries["a.html"] == nil {
		t.Fatalf("Result() = %+v", r)
	}

	for dir, want := range map[string][]string{root: {"public"}, pub: {"a.html"}} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		assertStrings(t, dir, names, want)
	}
}

// TestSessionConcurrentChecks exercises the Recorder methods from many
// goroutines; run it with -race.
func TestSessionConcurrentChecks(t *testing.T) {
	env := newSessionEnv(t)
	const n = 64
	files := map[string]string{}
	for i := 0; i < n; i++ {
		files[fmt.Sprintf("p%02d.html", i)] = fmt.Sprintf("v1-%d", i)
	}
	buildSite(t, env, files)

	s := env.open(t, Blockers{})
	wantReason(t, s, "")
	l := s.Lang("zh", env.pub)
	const workers = 8
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := w; i < n; i += workers {
				rel := fmt.Sprintf("p%02d.html", i)
				content := fmt.Sprintf("v1-%d", i)
				if i%2 == 0 {
					content = fmt.Sprintf("v2-%d", i)
				}
				if l.CheckCore(rel, hashOf(content)) {
					if err := os.WriteFile(diskPath(env.pub, rel), []byte(content), 0o644); err != nil {
						t.Error(err)
					}
				}
				_ = l.Present(rel)
				_ = l.StalePath(rel)
				_ = s.Stats()
			}
		}(w)
	}
	wg.Wait()
	if st := s.Stats(); st.Written != n/2 || st.Skipped != n/2 {
		t.Fatalf("Stats() = %+v", st)
	}
	changed, _ := l.Delta()
	if len(changed) != n/2 {
		t.Fatalf("changed = %d paths, want %d", len(changed), n/2)
	}
	scanOK(t, l)
	finishOK(t, s)
}
