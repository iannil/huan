package output

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/iannil/huan/internal/testprop"
)

func TestProp_R2_Writer_PathConfinementAndSymlinkRejection(t *testing.T) {
	testprop.Check(t, 50, func(t *testing.T, g *testprop.Gen) {
		pub := t.TempDir()
		outside := t.TempDir()
		w := NewWriter(pub)

		// Traversal & "." paths must always be rejected.
		badPaths := []string{
			"", ".", "/", "a/..",
			"../" + g.ASCIIIdent(3, 8) + ".html",
			"a/../../" + g.ASCIIIdent(3, 8) + ".html",
		}
		for _, bp := range badPaths {
			if err := w.Write(bp, "pwn"); err == nil {
				t.Fatalf("expected error for escaping/root path %q", bp)
			}
		}

		// Symlink directory inside publishDir escaping outside must be rejected.
		linkName := "ln-" + g.ASCIIIdent(3, 6)
		if err := os.Symlink(outside, filepath.Join(pub, linkName)); err != nil {
			t.Fatal(err)
		}
		if err := w.Write(linkName+"/escape.html", "pwn"); err == nil {
			t.Fatalf("expected error writing through escaping symlink %q", linkName)
		}
		if _, err := os.Stat(filepath.Join(outside, "escape.html")); err == nil {
			t.Fatalf("file escaped publishDir via symlink")
		}
	})
}

func TestProp_R2_Writer_ReadOnlyOverwriteAndConcurrentSafety(t *testing.T) {
	testprop.Check(t, 20, func(t *testing.T, g *testprop.Gen) {
		pub := t.TempDir()
		w := NewWriter(pub)

		// Pre-create a 0444 regular file; writeDirect must overwrite cleanly (matching atomic mode).
		name := g.ASCIIIdent(3, 8) + ".txt"
		dst := filepath.Join(pub, name)
		if err := os.WriteFile(dst, []byte("old"), 0o444); err != nil {
			t.Fatal(err)
		}
		newVal := g.Word(5, 20)
		if err := w.WriteBytesPath(name, []byte(newVal)); err != nil {
			t.Fatalf("overwrite 0444 file %s failed: %v", name, err)
		}
		got, err := os.ReadFile(dst)
		if err != nil || string(got) != newVal {
			t.Fatalf("got %q err=%v, want %q", got, err, newVal)
		}

		// Concurrent writes to distinct nested files never race on dirs cache.
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				sub := filepath.Join("d", strings.Repeat("x", idx%3+1), "f.html")
				_ = w.Write(sub, "ok")
			}(i)
		}
		wg.Wait()
	})
}
