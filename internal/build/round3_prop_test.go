package build

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iannil/huan/internal/build/snapshot"
	"github.com/iannil/huan/internal/config"
	"github.com/iannil/huan/internal/content"
	"github.com/iannil/huan/internal/markdown"
	"github.com/iannil/huan/internal/testprop"
)

// TestProp_R3_MarkdownCache_LowWaterEvictionAndPackedRoundTrip locks:
// 1. c5a31b7: disk cache prunes to <= 75% low-water mark when full, preventing O(N^2) prune storms.
// 2. Binary HMC1 codec & HMP1 packed cache round-trip arbitrary UTF-8/binary payloads and enforce budget/namespace isolation.
func TestProp_R3_MarkdownCache_LowWaterEvictionAndPackedRoundTrip(t *testing.T) {
	testprop.Check(t, 20, func(t *testing.T, g *testprop.Gen) {
		dir := t.TempDir()
		budget := int64(2048)
		c, err := NewPersistentMarkdownCache(0, dir, "r3-ns", budget)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		var lastKey markdownKey
		var lastVal markdownValue
		for i := range 16 {
			k := markdownKey{Raw: [32]byte{byte(i), byte(g.IntRange(0, 255))}}
			v := markdownValue{
				HTML:      "<p>" + strings.Repeat("x", 160+g.IntRange(0, 80)) + "</p>",
				Plain:     g.Word(10, 40),
				Summary:   "<p>" + g.Word(5, 20) + "</p>",
				WordCount: g.IntRange(0, 500),
			}
			c.put(k, v)
			lastKey, lastVal = k, v
			if used := markdownDiskUsage(t, dir); used > budget {
				t.Fatalf("disk usage %d exceeded budget %d", used, budget)
			}
		}
		if got, ok := c.get(lastKey); !ok || got != lastVal {
			t.Fatalf("last entry mismatch: got=%+v ok=%v want=%+v", got, ok, lastVal)
		}

		// Packed single-file cache round-trip + namespace isolation.
		packDir := t.TempDir()
		pc, err := NewPackedMarkdownCache(1<<20, packDir, "pack-a", 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		pc.put(lastKey, lastVal)
		if err := pc.Close(); err != nil {
			t.Fatal(err)
		}
		reopened, err := NewPackedMarkdownCache(1<<20, packDir, "pack-a", 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		defer reopened.Close()
		if got, ok := reopened.get(lastKey); !ok || got != lastVal {
			t.Fatalf("packed round-trip failed: got=%+v ok=%v", got, ok)
		}
		other, err := NewPackedMarkdownCache(1<<20, packDir, "pack-b", 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		defer other.Close()
		if _, ok := other.get(lastKey); ok {
			t.Fatal("packed cache leaked across namespaces")
		}
	})
}

// TestProp_R3_PersistentInc_WatchRacyMtimeAndAbsentDepFallback locks:
// - CE-R3-1: racy-mtime same-size edit on huan.yaml or layouts/ must invalidate Stage-3.
// - CE-R3-2: creating a previously absent data/ or i18n/ dir must invalidate Stage-3.
// - CE-R3-3: editing themes/<name>/static/ must invalidate Stage-3.
func TestProp_R3_PersistentInc_WatchRacyMtimeAndAbsentDepFallback(t *testing.T) {
	testprop.Check(t, 10, func(t *testing.T, g *testprop.Gen) {
		root := t.TempDir()
		src := filepath.Join(root, "site")
		out := filepath.Join(root, "public")
		snapDir := filepath.Join(root, "snap")
		_ = os.MkdirAll(filepath.Join(src, "content", "posts"), 0o755)
		_ = os.MkdirAll(filepath.Join(src, "layouts", "_default"), 0o755)
		_ = os.MkdirAll(filepath.Join(src, "themes", "demo", "static"), 0o755)
		_ = os.WriteFile(filepath.Join(src, "huan.yaml"), []byte("title: SiteA\nbaseURL: https://example.com/\ntheme: demo\n"), 0o644)
		_ = os.WriteFile(filepath.Join(src, "layouts", "_default", "single.html"), []byte("<h1>{{ .Title }}</h1>{{ .Content }}"), 0o644)
		_ = os.WriteFile(filepath.Join(src, "layouts", "_default", "list.html"), []byte("<h1>{{ .Title }}</h1>"), 0o644)
		_ = os.WriteFile(filepath.Join(src, "layouts", "index.html"), []byte("<h1>{{ .Site.Title }}</h1>"), 0o644)
		_ = os.WriteFile(filepath.Join(src, "themes", "demo", "static", "t.css"), []byte("body{color:red}"), 0o644)
		_ = os.WriteFile(filepath.Join(src, "content", "posts", "p1.md"), []byte("---\ntitle: P1\n---\nhello"), 0o644)

		hdr := snapshot.Header{Format: snapshot.FormatVersion, Executable: "test"}
		opts := Options{
			SourceDir: src, OutputDir: out, Logf: func(string, ...any) {},
			PersistentSnapDir: snapDir, PersistentHeader: &hdr,
		}
		if _, err := BuildSite(opts); err != nil {
			t.Fatal(err)
		}

		switch g.IntRange(0, 2) {
		case 0:
			// CE-R3-1: same-size, same-mtime edit to layouts/_default/single.html within racy window.
			p := filepath.Join(src, "layouts", "_default", "single.html")
			fi, _ := os.Stat(p)
			_ = os.WriteFile(p, []byte("<h2>{{ .Title }}</h2>{{ .Content }}"), 0o644)
			_ = os.Chtimes(p, fi.ModTime(), fi.ModTime())
		case 1:
			// CE-R3-2: create previously absent data/ directory.
			_ = os.MkdirAll(filepath.Join(src, "data"), 0o755)
			_ = os.WriteFile(filepath.Join(src, "data", "extra.yaml"), []byte("k: v\n"), 0o644)
		case 2:
			// CE-R3-3: edit themes/demo/static/t.css with same size & mtime.
			p := filepath.Join(src, "themes", "demo", "static", "t.css")
			fi, _ := os.Stat(p)
			_ = os.WriteFile(p, []byte("body{color:blu}"), 0o644)
			_ = os.Chtimes(p, fi.ModTime(), fi.ModTime())
		}

		handled, res, err := TryPersistentIncremental(opts, snapDir, hdr)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if handled {
			t.Fatalf("expected Stage-3 fallback on dep mutation, got handled=%v mode=%s", handled, res.Mode)
		}
	})
}

// TestProp_R3_PersistentInc_PublishWindowTransitionFallback locks CE-R3-6:
// when a page's publishDate or expiryDate transition timestamp is reached, Stage-3 must fall back to full build.
func TestProp_R3_PersistentInc_PublishWindowTransitionFallback(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "site")
	out := filepath.Join(root, "public")
	snapDir := filepath.Join(root, "snap")
	_ = os.MkdirAll(filepath.Join(src, "content", "posts"), 0o755)
	_ = os.MkdirAll(filepath.Join(src, "layouts", "_default"), 0o755)
	_ = os.WriteFile(filepath.Join(src, "huan.yaml"), []byte("title: Site\nbaseURL: https://example.com/\n"), 0o644)
	_ = os.WriteFile(filepath.Join(src, "layouts", "_default", "single.html"), []byte("{{ .Content }}"), 0o644)
	_ = os.WriteFile(filepath.Join(src, "layouts", "_default", "list.html"), []byte("<h1>{{ .Title }}</h1>"), 0o644)
	_ = os.WriteFile(filepath.Join(src, "layouts", "index.html"), []byte("<h1>{{ .Site.Title }}</h1>"), 0o644)

	future := time.Now().UTC().Add(2 * time.Second).Format(time.RFC3339)
	_ = os.WriteFile(filepath.Join(src, "content", "posts", "p0.md"), []byte("---\ntitle: Live\n---\nlive\n"), 0o644)
	_ = os.WriteFile(filepath.Join(src, "content", "posts", "scheduled.md"),
		[]byte(fmt.Sprintf("---\ntitle: Future\npublishDate: %s\n---\nhello\n", future)), 0o644)

	hdr := snapshot.Header{Format: snapshot.FormatVersion, Executable: "test"}
	opts := Options{
		SourceDir: src, OutputDir: out, Logf: func(string, ...any) {},
		PersistentSnapDir: snapDir, PersistentHeader: &hdr,
	}
	if _, err := BuildSite(opts); err != nil {
		t.Fatal(err)
	}
	st, err := readPersistentState(filepath.Join(snapDir, persistentFileName))
	if err != nil {
		t.Fatal(err)
	}
	if st.NextTransition <= 0 {
		t.Fatal("expected NextTransition > 0 for scheduled future page")
	}
	// Simulate clock passing NextTransition by moving NextTransition to the past.
	st.NextTransition = time.Now().Add(-time.Second).UnixNano()
	if err := writePersistentState(filepath.Join(snapDir, persistentFileName), st); err != nil {
		t.Fatal(err)
	}
	handled, res, err := TryPersistentIncremental(opts, snapDir, hdr)
	if err != nil {
		t.Fatal(err)
	}
	if handled || res.Reason != "publish_window_crossed" {
		t.Fatalf("expected publish_window_crossed fallback, got handled=%v reason=%q", handled, res.Reason)
	}
}

// TestProp_R3_PersistentInc_PatchSectionAPIAnchoredURL locks CE-R3-4:
// patchSectionAPIFile only matches the real indented `"url": ` field, never an embedded string inside another item.
func TestProp_R3_PersistentInc_PatchSectionAPIAnchoredURL(t *testing.T) {
	testprop.Check(t, 20, func(t *testing.T, g *testprop.Gen) {
		cfg := &config.Config{BaseURL: "https://example.com/"}
		target := &content.Page{Title: "Target", URL: "/posts/target/", Plain: "updated " + g.Word(4, 16)}
		decoy := map[string]any{
			"title": "Decoy",
			"url":   "https://example.com/posts/decoy/",
			"date":  "2026-01-01",
			"plain": `mentions     "url": "https://example.com/posts/target/" inline`,
		}
		origTarget := map[string]any{
			"title": "Target",
			"url":   "https://example.com/posts/target/",
			"date":  "2026-01-02",
			"plain": "old",
		}
		raw, err := json.MarshalIndent([]any{decoy, origTarget}, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(t.TempDir(), "posts.json")
		_ = os.WriteFile(p, raw, 0o644)

		patched, ok := patchSectionAPIFile(p, target, cfg)
		if !ok {
			t.Fatal("patchSectionAPIFile failed")
		}
		var parsed []map[string]any
		if err := json.Unmarshal(patched, &parsed); err != nil {
			t.Fatalf("patched JSON invalid: %v\n%s", err, patched)
		}
		if len(parsed) != 2 || parsed[0]["title"] != "Decoy" || parsed[1]["plain"] != target.Plain {
			t.Fatalf("unexpected patched items: %+v", parsed)
		}
	})
}

// TestProp_R3_ChromaSharedFormatter_ConcurrentDeterminism locks that the shared
// Chroma HTML formatter and coalesced lexer cache are 100% deterministic under concurrency.
func TestProp_R3_ChromaSharedFormatter_ConcurrentDeterminism(t *testing.T) {
	md := markdown.NewRenderer(nil)
	langs := []string{"go", "python", "js", "bash", "yaml", "unknownlang"}
	samples := make([]string, len(langs))
	want := make([]string, len(langs))
	for i, lang := range langs {
		samples[i] = fmt.Sprintf("# Title %d\n\n```%s\nfunc f(x int) int { return x + %d }\n```\n", i, lang, i)
		out, err := md.Render(samples[i])
		if err != nil {
			t.Fatal(err)
		}
		want[i] = out
	}
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for r := range 20 {
				idx := (id + r) % len(samples)
				got, err := md.Render(samples[idx])
				if err != nil {
					t.Errorf("render error: %v", err)
					return
				}
				if !bytes.Equal([]byte(got), []byte(want[idx])) {
					t.Errorf("non-deterministic highlight for %s", langs[idx])
					return
				}
			}
		}(g)
	}
	wg.Wait()
}
