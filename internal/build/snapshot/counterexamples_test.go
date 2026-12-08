package snapshot

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// Regression for CE-1: Dir -> File morphing must succeed cleanly in RemoveStale
// (ENOTDIR on ancestor-now-file treated as already removed).
func TestRegression_CE1_DirToFileMorphingSucceedsInRemoveStale(t *testing.T) {
	env := newSessionEnv(t)

	s1 := env.open(t, Blockers{})
	l1 := s1.Lang("", env.pub)
	emitCore(t, l1, env.pub, "foo/index.html", "dir-page")
	for i := 0; i < 9; i++ {
		emitCore(t, l1, env.pub, filepath.ToSlash(filepath.Join("p", string(rune('a'+i))+".html")), "ok")
	}
	if _, err := l1.RemoveStale(); err != nil {
		t.Fatalf("build 1 RemoveStale: %v", err)
	}
	if err := l1.ScanAfterHooks(); err != nil {
		t.Fatalf("build 1 ScanAfterHooks: %v", err)
	}
	if err := s1.Finish(nil); err != nil {
		t.Fatalf("build 1 Finish: %v", err)
	}

	// Build 2 (incremental): foo/index.html becomes regular file "foo".
	s2 := env.open(t, Blockers{})
	if !s2.Incremental() {
		t.Fatalf("expected incremental mode, got reason=%q", s2.Reason())
	}
	l2 := s2.Lang("", env.pub)
	if !l2.StalePath("foo") {
		t.Fatalf("expected StalePath(foo) == true")
	}
	if err := os.RemoveAll(filepath.Join(env.pub, "foo")); err != nil {
		t.Fatal(err)
	}
	emitCore(t, l2, env.pub, "foo", "regular-file")
	for i := 0; i < 9; i++ {
		emitCore(t, l2, env.pub, filepath.ToSlash(filepath.Join("p", string(rune('a'+i))+".html")), "ok")
	}

	removed, err := l2.RemoveStale()
	if err != nil {
		t.Fatalf("RemoveStale failed on dir->file morphing: %v", err)
	}
	found := false
	for _, r := range removed {
		if r == "foo/index.html" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected foo/index.html in removed, got %v", removed)
	}
	if err := l2.ScanAfterHooks(); err != nil {
		t.Fatalf("build 2 ScanAfterHooks: %v", err)
	}
	if err := s2.Finish(nil); err != nil {
		t.Fatalf("build 2 Finish: %v", err)
	}
}

// Regression for CE-2: On case-insensitive FS (APFS), produced-vs-produced case collisions
// invalidate the snapshot so Build 2 runs full and never serves deleted content.
func TestRegression_CE2_APFSCaseCollidingProducedKeysInvalidateSnapshot(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("APFS case-insensitive test runs on macOS")
	}
	env := newSessionEnv(t)

	s1 := env.open(t, Blockers{})
	l1 := s1.Lang("", env.pub)
	emitCore(t, l1, env.pub, "a/Foo.txt", "AAA")
	emitCore(t, l1, env.pub, "a/foo.txt", "BBB")
	for i := 0; i < 9; i++ {
		emitCore(t, l1, env.pub, filepath.ToSlash(filepath.Join("p", string(rune('a'+i))+".html")), "ok")
	}
	if _, err := l1.RemoveStale(); err != nil {
		t.Fatal(err)
	}
	if err := l1.ScanAfterHooks(); err != nil {
		t.Fatal(err)
	}
	if err := s1.Finish(nil); err != nil {
		t.Fatal(err)
	}

	// Build 2 must fall back to full (no poisoned snapshot saved) and write "AAA".
	s2 := env.open(t, Blockers{})
	if s2.Incremental() {
		t.Fatalf("expected Build 2 to run full after Build 1 produced case-colliding keys")
	}
	l2 := s2.Lang("", env.pub)
	wrote := emitCore(t, l2, env.pub, "a/Foo.txt", "AAA")
	for i := 0; i < 9; i++ {
		emitCore(t, l2, env.pub, filepath.ToSlash(filepath.Join("p", string(rune('a'+i))+".html")), "ok")
	}
	_, _ = l2.RemoveStale()
	_ = l2.ScanAfterHooks()
	if err := s2.Finish(nil); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(env.pub, "a", "Foo.txt"))
	if err != nil || !wrote || string(got) != "AAA" {
		t.Fatalf("expected fresh AAA content, got wrote=%v content=%q err=%v", wrote, string(got), err)
	}
}

// Regression for CE-3: Owned path replaced by symlink MUST be flagged foreign and force full build.
func TestRegression_CE3_OwnedPathReplacedBySymlinkForcesFull(t *testing.T) {
	env := newSessionEnv(t)

	s1 := env.open(t, Blockers{})
	l1 := s1.Lang("", env.pub)
	emitCore(t, l1, env.pub, "posts/a", "orig")
	for i := 0; i < 9; i++ {
		emitCore(t, l1, env.pub, filepath.ToSlash(filepath.Join("p", string(rune('a'+i))+".html")), "ok")
	}
	_, _ = l1.RemoveStale()
	_ = l1.ScanAfterHooks()
	if err := s1.Finish(nil); err != nil {
		t.Fatal(err)
	}

	outside := t.TempDir()
	target := filepath.Join(env.pub, "posts", "a")
	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, target); err != nil {
		t.Fatal(err)
	}

	s2 := env.open(t, Blockers{})
	defer func() { _ = s2.Finish(errors.New("cleanup")) }()
	if s2.Incremental() {
		t.Fatalf("owned path replaced by symlink must force full build, got incremental")
	}
}

// Regression for CE-4: File -> Dir morphing reports replaced file in Delta().Removed.
func TestRegression_CE4_FileToDirMorphingReportsDeltaRemoved(t *testing.T) {
	env := newSessionEnv(t)

	s1 := env.open(t, Blockers{})
	l1 := s1.Lang("", env.pub)
	emitCore(t, l1, env.pub, "foo", "old-file")
	for i := 0; i < 9; i++ {
		emitCore(t, l1, env.pub, filepath.ToSlash(filepath.Join("p", string(rune('a'+i))+".html")), "ok")
	}
	_, _ = l1.RemoveStale()
	_ = l1.ScanAfterHooks()
	if err := s1.Finish(nil); err != nil {
		t.Fatal(err)
	}

	s2 := env.open(t, Blockers{})
	defer func() { _ = s2.Finish(errors.New("cleanup")) }()
	if !s2.Incremental() {
		t.Fatalf("expected incremental, got %q", s2.Reason())
	}
	l2 := s2.Lang("", env.pub)
	if err := os.Remove(filepath.Join(env.pub, "foo")); err != nil {
		t.Fatal(err)
	}
	emitCore(t, l2, env.pub, "foo/index.html", "new-dir-page")
	for i := 0; i < 9; i++ {
		emitCore(t, l2, env.pub, filepath.ToSlash(filepath.Join("p", string(rune('a'+i))+".html")), "ok")
	}
	removed, err := l2.RemoveStale()
	if err != nil {
		t.Fatal(err)
	}
	_, deltaRemoved := l2.Delta()
	found := false
	for _, r := range deltaRemoved {
		if r == "foo" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected 'foo' in Delta().Removed; removed=%v deltaRemoved=%v", removed, deltaRemoved)
	}
}

// Regression for CE-7: Legitimate produced file named ".huan-tmp-*" is NOT deleted by walkOutput.
func TestRegression_CE7_TempPrefixUserFilePreserved(t *testing.T) {
	env := newSessionEnv(t)

	s1 := env.open(t, Blockers{})
	l1 := s1.Lang("", env.pub)
	emitCore(t, l1, env.pub, ".huan-tmp-notes.txt", "user-content")
	if _, err := l1.RemoveStale(); err != nil {
		t.Fatal(err)
	}
	if err := l1.ScanAfterHooks(); err != nil {
		t.Fatal(err)
	}
	if err := s1.Finish(nil); err != nil {
		t.Fatal(err)
	}

	got, err := os.ReadFile(filepath.Join(env.pub, ".huan-tmp-notes.txt"))
	if err != nil || string(got) != "user-content" {
		t.Fatalf("produced .huan-tmp-notes.txt was deleted or corrupted: err=%v got=%q", err, string(got))
	}
}

// Regression for CE-8: CompareTrees rejects file-kind mismatch (regular file vs symlink)
// even when the path is listed in presenceOnly.
func TestRegression_CE8_CompareTreesPresenceOnlyRejectsKindMismatch(t *testing.T) {
	a := t.TempDir()
	b := t.TempDir()
	if err := os.WriteFile(filepath.Join(a, "sitemap.xml"), []byte("<urlset/>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/nonexistent/target", filepath.Join(b, "sitemap.xml")); err != nil {
		t.Fatal(err)
	}

	diff, err := CompareTrees(a, b, map[string]bool{"sitemap.xml": true})
	if err != nil {
		t.Fatalf("CompareTrees error: %v", err)
	}
	if diff.Empty() || len(diff.Different) != 1 || diff.Different[0] != "sitemap.xml" {
		t.Fatalf("expected symlink vs regular file in Different, got diff=%+v", diff)
	}
}
