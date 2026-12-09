package build

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/iannil/huan/internal/build/snapshot"
	"github.com/iannil/huan/internal/config"
	"github.com/iannil/huan/internal/testprop"
)

// TestProp_R4_MarkdownCache_FlushPackErrorAndLRUPreservation locks R4-B3 & R4-B4:
// flushPack must surface Rename errors (never silently return nil), and loadPack
// must preserve MRU->LRU order so MRU entries are retained when memoryBytes < diskBytes.
func TestProp_R4_MarkdownCache_FlushPackErrorAndLRUPreservation(t *testing.T) {
	testprop.Check(t, 12, func(t *testing.T, g *testprop.Gen) {
		dir := t.TempDir()
		ns := "r4-pack-" + g.Ident(6)
		// R4-B3: if packPath is occupied by a directory, Close() must return a non-nil error.
		cErr, err := NewPackedMarkdownCache(1<<20, dir, ns+"-err", 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(cErr.disk.packPath(), 0o755); err != nil {
			t.Fatal(err)
		}
		cErr.put(markdownKey{Raw: sha256.Sum256([]byte("a"))}, markdownValue{HTML: "<p>a</p>", Plain: "a", Summary: "<p>a</p>", WordCount: 1})
		if err := cErr.Close(); err == nil {
			t.Fatalf("expected Close() error when packPath is a directory, got nil")
		}

		// R4-B4: insert 3 entries (k1 oldest, k3 newest), flush to pack, reload with budget for only 2 entries.
		// MRU entries (k3, k2) must be retained, NOT evicted in favor of LRU (k1).
		c, err := NewPackedMarkdownCache(1<<20, dir, ns, 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		val := markdownValue{HTML: strings.Repeat("x", 100), Plain: strings.Repeat("y", 100), Summary: strings.Repeat("z", 100), WordCount: 10}
		k1 := markdownKey{Raw: sha256.Sum256([]byte("k1-" + g.Ident(4)))}
		k2 := markdownKey{Raw: sha256.Sum256([]byte("k2-" + g.Ident(4)))}
		k3 := markdownKey{Raw: sha256.Sum256([]byte("k3-" + g.Ident(4)))}
		c.put(k1, val)
		c.put(k2, val)
		c.put(k3, val)
		if err := c.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		reloaded, err := NewPackedMarkdownCache(val.size()*2+16, dir, ns, 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		defer reloaded.Close()
		if _, ok := reloaded.get(k3); !ok {
			t.Fatalf("MRU entry k3 was evicted on pack reload")
		}
		if _, ok := reloaded.get(k2); !ok {
			t.Fatalf("second-MRU entry k2 was evicted on pack reload")
		}
		if _, ok := reloaded.get(k1); ok {
			t.Fatalf("LRU entry k1 should have been skipped when memory budget holds only 2 entries")
		}
	})
}

// TestProp_R4_OverlappedRender_DeterministicTaxonomyCollision locks R4-B5:
// Even when content/tags/_index.md exists, overlapped renderPages + renderFeedsAndSpecials
// must produce byte-identical tags/index.html across repeated builds.
func TestProp_R4_OverlappedRender_DeterministicTaxonomyCollision(t *testing.T) {
	testprop.Check(t, 6, func(t *testing.T, g *testprop.Gen) {
		src := t.TempDir()
		write := func(rel, body string) {
			full := filepath.Join(src, filepath.FromSlash(rel))
			_ = os.MkdirAll(filepath.Dir(full), 0o755)
			if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		write("huan.yaml", "title: T\nbaseURL: https://example.com/\n")
		write("layouts/_default/single.html", "SINGLE:{{ .Title }}")
		write("layouts/_default/list.html", "LIST:{{ .Title }}")
		write("layouts/_default/terms.html", "TERMS:{{ range .Data.Terms }}{{ .Name }},{{ end }}")
		write("content/tags/_index.md", "---\ntitle: Custom Tags\n---\n")
		tag := "tag" + g.Ident(4)
		write("content/posts/a.md", fmt.Sprintf("---\ntitle: A\ndate: 2026-01-01\ntags: [%s]\n---\nhello\n", tag))

		out1, out2 := t.TempDir(), t.TempDir()
		if _, err := BuildSite(Options{SourceDir: src, OutputDir: out1}); err != nil {
			t.Fatal(err)
		}
		if _, err := BuildSite(Options{SourceDir: src, OutputDir: out2}); err != nil {
			t.Fatal(err)
		}
		b1, _ := os.ReadFile(filepath.Join(out1, "tags", "index.html"))
		b2, _ := os.ReadFile(filepath.Join(out2, "tags", "index.html"))
		if string(b1) != string(b2) || !strings.HasPrefix(string(b1), "TERMS:") {
			t.Fatalf("nondeterministic or wrong tags/index.html: b1=%q b2=%q", string(b1), string(b2))
		}
	})
}

// TestProp_R4_Stage3_ThemesWatchSymlinksRacyDirAndBaseURL locks R4-B8, R4-B9, R4-B12:
// Stage-3 must invalidate when themes/ is added, fail-closed on symlinked content,
// detect same-tick file additions in content/, and support --baseURL overrides.
func TestProp_R4_Stage3_ThemesWatchSymlinksRacyDirAndBaseURL(t *testing.T) {
	testprop.Check(t, 6, func(t *testing.T, g *testprop.Gen) {
		src := t.TempDir()
		out := t.TempDir()
		snap := t.TempDir()
		write := func(rel, body string) {
			full := filepath.Join(src, filepath.FromSlash(rel))
			_ = os.MkdirAll(filepath.Dir(full), 0o755)
			if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		write("huan.yaml", "title: T\nbaseURL: https://orig.example.com/\n")
		write("layouts/_default/single.html", "<p>{{ .Site.BaseURL }}|{{ .Title }}|{{ .Content }}</p>")
		write("layouts/_default/list.html", "L")
		write("content/posts/p1.md", "---\ntitle: P1\ndate: 2026-01-01\n---\nbody one\n")

		override := "https://override-" + g.Ident(4) + ".example.com/"
		hdr := snapshot.Header{Format: snapshot.FormatVersion, Executable: "test"}
		cfg, err := config.Load(src)
		if err != nil {
			t.Fatal(err)
		}
		opts := Options{SourceDir: src, OutputDir: out, CfgOverride: cfg, BaseURLOverride: override, PersistentSnapDir: snap, PersistentHeader: &hdr}
		if _, err := BuildSite(opts); err != nil {
			t.Fatal(err)
		}
		// R4-B12: BaseURLOverride with CfgOverride must hit stage3-noop, not fallback.
		ok, res, err := TryPersistentIncremental(opts, snap, hdr)
		if err != nil || !ok || res.Mode != "stage3-noop" {
			t.Fatalf("expected stage3-noop with BaseURLOverride, got ok=%v mode=%q reason=%q err=%v", ok, res.Mode, res.Reason, err)
		}

		// R4-B8: Adding themes/<name>/layouts must invalidate Stage-3.
		write("themes/t1/layouts/_default/single.html", "THEME:{{ .Title }}")
		ok, res, err = TryPersistentIncremental(opts, snap, hdr)
		if err != nil || ok {
			t.Fatalf("expected fallback after creating themes/, got ok=%v mode=%q err=%v", ok, res.Mode, err)
		}
		_ = os.RemoveAll(filepath.Join(src, "themes"))

		// Rebuild cleanly, then test R4-B9: adding a new content file within the same mtime tick.
		if _, err := BuildSite(opts); err != nil {
			t.Fatal(err)
		}
		postsDir := filepath.Join(src, "content", "posts")
		fiBefore, _ := os.Stat(postsDir)
		write("content/posts/p2.md", "---\ntitle: P2\ndate: 2026-01-02\n---\nnew\n")
		// Force identical directory mtime to simulate 1s-granularity filesystem.
		_ = os.Chtimes(postsDir, fiBefore.ModTime(), fiBefore.ModTime())
		ok, res, err = TryPersistentIncremental(opts, snap, hdr)
		if err != nil || ok {
			t.Fatalf("expected fallback on same-tick content dir addition, got ok=%v mode=%q err=%v", ok, res.Mode, err)
		}

		// R4-B9: Symlinked content file must fail-closed (no persistent state saved).
		outside := filepath.Join(t.TempDir(), "ext.md")
		_ = os.WriteFile(outside, []byte("---\ntitle: Ext\ndate: 2026-01-03\n---\next\n"), 0o644)
		if err := os.Symlink(outside, filepath.Join(postsDir, "sym.md")); err == nil {
			if _, err := BuildSite(opts); err != nil {
				t.Fatal(err)
			}
			ok, _, _ = TryPersistentIncremental(opts, snap, hdr)
			if ok {
				t.Fatalf("expected Stage-3 fail-closed when content contains a symlink")
			}
		}
		_ = time.Now()
	})
}

// TestProp_R4_Stage2_DirtyTagPreservesDataPlural locks R4-B11:
// IncrementalEngine must preserve .Data.Plural ("tags") when re-rendering dirty tag pages.
func TestProp_R4_Stage2_DirtyTagPreservesDataPlural(t *testing.T) {
	testprop.Check(t, 6, func(t *testing.T, g *testprop.Gen) {
		src, out := t.TempDir(), t.TempDir()
		write := func(rel, body string) {
			full := filepath.Join(src, filepath.FromSlash(rel))
			_ = os.MkdirAll(filepath.Dir(full), 0o755)
			_ = os.WriteFile(full, []byte(body), 0o644)
		}
		tag := "t" + g.Ident(4)
		write("huan.yaml", "title: T\nbaseURL: https://example.com/\n")
		write("layouts/_default/single.html", "S:{{ .Title }}")
		write("layouts/_default/list.html", "PLURAL={{ .Data.Plural }}|{{ range .Pages }}{{ .Title }},{{ end }}")
		write("layouts/_default/terms.html", "TERMS")
		write("content/posts/a.md", fmt.Sprintf("---\ntitle: A1\ndate: 2026-01-01\ntags: [%s]\n---\nhello\n", tag))

		opts := Options{SourceDir: src, OutputDir: out}
		eng := NewIncrementalEngine(opts)
		opts.Engine = eng
		if _, err := BuildSite(opts); err != nil {
			t.Fatal(err)
		}
		write("content/posts/a.md", fmt.Sprintf("---\ntitle: A2\ndate: 2026-01-01\ntags: [%s]\n---\nupdated\n", tag))
		handled, _, err := eng.TryIncremental([]string{filepath.Join(src, "content", "posts", "a.md")})
		if err != nil || !handled {
			t.Fatalf("TryIncremental: handled=%v err=%v", handled, err)
		}
		got, err := os.ReadFile(filepath.Join(out, "tags", tag, "index.html"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(string(got), "PLURAL=tags|") {
			t.Fatalf("expected PLURAL=tags|, got %q", string(got))
		}
	})
}
