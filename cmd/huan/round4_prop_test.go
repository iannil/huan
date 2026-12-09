package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/iannil/huan/internal/release"
	"github.com/iannil/huan/internal/testprop"
)

// TestProp_R4_CachedFileSHA256_UIDIsolatedAtomicAndRacyGuard locks R4-B10:
// cachedFileSHA256 must always match release.SHA256File, including same-second
// equal-length rewrites within the 2-second racy window.
func TestProp_R4_CachedFileSHA256_UIDIsolatedAtomicAndRacyGuard(t *testing.T) {
	testprop.Check(t, 12, func(t *testing.T, g *testprop.Gen) {
		dir := t.TempDir()
		p := filepath.Join(dir, g.Ident(6)+".bin")
		d1 := []byte("aaaa-" + g.Ident(8))
		d2 := []byte("bbbb-" + g.Ident(8))
		for len(d2) < len(d1) {
			d2 = append(d2, 'x')
		}
		d2 = d2[:len(d1)]

		if err := os.WriteFile(p, d1, 0o644); err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		_ = os.Chtimes(p, now, now)
		h1, err := cachedFileSHA256(p)
		if err != nil {
			t.Fatal(err)
		}
		want1, _ := release.SHA256File(p)
		if h1 != want1 {
			t.Fatalf("h1=%s want=%s", h1, want1)
		}

		// Equal-length rewrite with identical fresh mtime must NOT return stale cached hash.
		if err := os.WriteFile(p, d2, 0o644); err != nil {
			t.Fatal(err)
		}
		_ = os.Chtimes(p, now, now)
		h2, err := cachedFileSHA256(p)
		if err != nil {
			t.Fatal(err)
		}
		want2, _ := release.SHA256File(p)
		if h2 != want2 {
			t.Fatalf("racy rewrite returned stale hash: got=%s want=%s", h2, want2)
		}
	})
}
