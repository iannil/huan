package output

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/iannil/huan/internal/testprop"
)

// TestProp_R4_Writer_ConfinedPathActiveBeforePublishDirExists locks R4-B1:
// Writer must enforce symlink escape confinement even when publishDir did not
// exist at the moment of the first write.
func TestProp_R4_Writer_ConfinedPathActiveBeforePublishDirExists(t *testing.T) {
	testprop.Check(t, 12, func(t *testing.T, g *testprop.Gen) {
		root := t.TempDir()
		pub := filepath.Join(root, "pub-"+g.Ident(6)) // does not exist yet
		outside := filepath.Join(root, "outside-"+g.Ident(6))
		if err := os.MkdirAll(outside, 0o755); err != nil {
			t.Fatal(err)
		}

		w := NewWriter(pub)
		if err := w.Write("first.html", "<p>ok</p>"); err != nil {
			t.Fatalf("first write: %v", err)
		}
		subName := "sub-" + g.Ident(5)
		if err := os.Symlink(outside, filepath.Join(pub, subName)); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}
		fileName := g.Ident(5) + ".html"
		if err := w.Write(subName+"/"+fileName, "<p>escape</p>"); err == nil {
			t.Fatalf("expected symlink escape error for %s/%s", subName, fileName)
		}
		if _, err := os.Stat(filepath.Join(outside, fileName)); !os.IsNotExist(err) {
			t.Fatalf("file leaked outside publishDir: %v", err)
		}
	})
}

// TestProp_R4_Writer_CopyStaticCloneDirSymlinkAndStatsEquivalence locks R4-B2:
// CopyStatic must never copy symlinks verbatim into publishDir (dereferencing
// regular-file symlinks and skipping dir/broken symlinks) and must accurately
// account written file and byte stats even when APFS clonefile is used.
func TestProp_R4_Writer_CopyStaticCloneDirSymlinkAndStatsEquivalence(t *testing.T) {
	testprop.Check(t, 10, func(t *testing.T, g *testprop.Gen) {
		root := t.TempDir()
		outside := filepath.Join(root, "outside")
		if err := os.MkdirAll(outside, 0o755); err != nil {
			t.Fatal(err)
		}
		extFile := filepath.Join(outside, "target.txt")
		extData := []byte("ext-" + g.Ident(12))
		if err := os.WriteFile(extFile, extData, 0o644); err != nil {
			t.Fatal(err)
		}

		// Case 1: clean directory (eligible for APFS clonefile) -> stats must match.
		srcClean := filepath.Join(root, "static-clean")
		subClean := filepath.Join(srcClean, "assets")
		if err := os.MkdirAll(subClean, 0o755); err != nil {
			t.Fatal(err)
		}
		regData := []byte("reg-" + g.Ident(10))
		if err := os.WriteFile(filepath.Join(subClean, "a.css"), regData, 0o644); err != nil {
			t.Fatal(err)
		}
		pubClean := filepath.Join(root, "pub-clean")
		wClean := NewWriter(pubClean)
		if err := wClean.CopyStatic(srcClean, nil); err != nil {
			t.Fatalf("CopyStatic clean: %v", err)
		}
		n, b := wClean.Stats()
		if n != 1 || b != int64(len(regData)) {
			t.Fatalf("clean CopyStatic stats = (%d, %d), want (1, %d)", n, b, len(regData))
		}

		// Case 2: directory containing symlinks -> must NOT clone symlinks verbatim.
		srcSym := filepath.Join(root, "static-sym")
		subSym := filepath.Join(srcSym, "assets")
		if err := os.MkdirAll(subSym, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(extFile, filepath.Join(subSym, "linked.txt")); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}
		_ = os.Symlink(outside, filepath.Join(subSym, "linked-dir"))
		_ = os.Symlink(filepath.Join(outside, "missing"), filepath.Join(subSym, "broken"))

		pubSym := filepath.Join(root, "pub-sym")
		wSym := NewWriter(pubSym)
		if err := wSym.CopyStatic(srcSym, nil); err != nil {
			t.Fatalf("CopyStatic sym: %v", err)
		}
		fi, err := os.Lstat(filepath.Join(pubSym, "assets", "linked.txt"))
		if err != nil || !fi.Mode().IsRegular() {
			t.Fatalf("linked.txt should be materialized as regular file, got fi=%v err=%v", fi, err)
		}
		if _, err := os.Lstat(filepath.Join(pubSym, "assets", "linked-dir")); !os.IsNotExist(err) {
			t.Fatalf("linked-dir symlink should have been skipped")
		}
		if _, err := os.Lstat(filepath.Join(pubSym, "assets", "broken")); !os.IsNotExist(err) {
			t.Fatalf("broken symlink should have been skipped")
		}
	})
}
