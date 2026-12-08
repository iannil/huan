package snapshot

import (
	"crypto/sha256"
	"os"
	"path/filepath"
	"testing"

	"github.com/iannil/huan/internal/testprop"
)

// Property for snapshot decision & marker invariants (ForceFull, config/params mismatch, Lock, InProgress).
func TestProp_SnapshotDecideLockAndInProgress(t *testing.T) {
	testprop.Check(t, 40, func(t *testing.T, g *testprop.Gen) {
		hdr := Header{
			Format:     FormatVersion,
			Executable: g.ASCIIIdent(8, 16),
			ConfigHash: sha256.Sum256(g.Bytes(4, 16)),
		}
		prev := &Snapshot{Header: hdr}
		if r := Decide(prev, nil, hdr, Blockers{ForceFull: true}, false, true); r != ReasonForced {
			t.Fatalf("ForceFull must yield %q, got %q", ReasonForced, r)
		}
		if r := Decide(prev, nil, hdr, Blockers{}, true, true); r != ReasonInProgress {
			t.Fatalf("inProgress must yield %q, got %q", ReasonInProgress, r)
		}
		if r := Decide(prev, nil, hdr, Blockers{}, false, false); r != ReasonNoOutputDir {
			t.Fatalf("missing output must yield %q, got %q", ReasonNoOutputDir, r)
		}
		if r := Decide(prev, nil, hdr, Blockers{}, false, true); r != "" {
			t.Fatalf("matching inputs should allow incremental, got %q", r)
		}

		dir := filepath.Join(t.TempDir(), g.ASCIIIdent(3, 8))
		unlock, ok, err := Lock(dir)
		if err != nil || !ok {
			t.Fatalf("Lock failed: ok=%v err=%v", ok, err)
		}
		if _, ok2, err2 := Lock(dir); err2 != nil || ok2 {
			t.Fatalf("second Lock should contend: ok=%v err=%v", ok2, err2)
		}
		unlock()
		if err := MarkInProgress(dir); err != nil || !InProgress(dir) {
			t.Fatalf("MarkInProgress failed: err=%v inProgress=%v", err, InProgress(dir))
		}
		if err := ClearInProgress(dir); err != nil || InProgress(dir) {
			t.Fatalf("ClearInProgress failed: err=%v inProgress=%v", err, InProgress(dir))
		}
	})
}

func TestProp_CompareTreesReflexiveAndDetectsMutation(t *testing.T) {
	testprop.Check(t, 25, func(t *testing.T, g *testprop.Gen) {
		a, b := t.TempDir(), t.TempDir()
		n := g.IntRange(1, 8)
		var first string
		for i := 0; i < n; i++ {
			rel := filepath.Join(g.ASCIIIdent(2, 5), g.ASCIIIdent(3, 6)+".html")
			if i == 0 {
				first = rel
			}
			body := g.Bytes(4, 64)
			for _, root := range []string{a, b} {
				full := filepath.Join(root, rel)
				_ = os.MkdirAll(filepath.Dir(full), 0o755)
				_ = os.WriteFile(full, body, 0o644)
			}
		}
		diff, err := CompareTrees(a, b, nil)
		if err != nil || !diff.Empty() {
			t.Fatalf("identical trees differed: err=%v diff=%+v", err, diff)
		}
		_ = os.WriteFile(filepath.Join(b, first), []byte("mutated-payload"), 0o644)
		diff2, err := CompareTrees(a, b, nil)
		if err != nil || diff2.Empty() {
			t.Fatalf("mutated file not detected: err=%v diff=%+v", err, diff2)
		}
	})
}
