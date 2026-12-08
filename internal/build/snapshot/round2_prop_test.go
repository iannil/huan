package snapshot

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/iannil/huan/internal/testprop"
)

func TestProp_R2_Snapshot_DirSymlinkCanonicalization(t *testing.T) {
	testprop.Check(t, 20, func(t *testing.T, g *testprop.Gen) {
		root := t.TempDir()
		outReal := filepath.Join(t.TempDir(), "pub-"+g.ASCIIIdent(3, 6))
		if err := os.MkdirAll(outReal, 0o755); err != nil {
			t.Fatal(err)
		}
		outLink := filepath.Join(t.TempDir(), "link-"+g.ASCIIIdent(3, 6))
		if err := os.Symlink(outReal, outLink); err != nil {
			t.Fatal(err)
		}
		d1 := Dir(root, outReal)
		d2 := Dir(root, outLink)
		if d1 != d2 {
			t.Fatalf("symlinked external publishDir mapped to different snapshot dirs: %q vs %q", d1, d2)
		}
	})
}
