package build

import (
	"context"
	"fmt"
	htmltmpl "html/template"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"

	"github.com/iannil/huan/internal/content"
	"github.com/iannil/huan/internal/plugin"
	"github.com/iannil/huan/internal/testprop"
	"github.com/iannil/huan/internal/theme"
	pkgplugin "github.com/iannil/huan/pkg/plugin"
)

// Property for fix commits: 7ac5df7, f884e50, 3eea9fb, e3bc03d, 2e90213, 61160de, 59f5953.
func TestProp_WordCountAndSummaryHugoSemantics(t *testing.T) {
	testprop.Check(t, 100, func(t *testing.T, g *testprop.Gen) {
		nParas := g.IntRange(1, 5)
		var paras []string
		for i := 0; i < nParas; i++ {
			paras = append(paras, "<p>"+g.MixedSentence(3, 12)+"</p>")
		}
		htmlDoc := strings.Join(paras, "\n")

		// 1. CountWordsInPlain is non-negative and monotonic under appending text (7ac5df7, f884e50).
		plain := StripHTMLTagsForSummary(htmlDoc)
		wc1 := CountWordsInPlain(plain)
		wc2 := CountWordsInPlain(plain + " " + g.CJK(2, 5))
		if wc1 < 0 || wc2 <= wc1 {
			t.Fatalf("word count monotonicity violated: wc1=%d wc2=%d", wc1, wc2)
		}

		// 2. TruncateHTMLToBlockBoundary never returns longer than input and preserves complete </p> (e3bc03d, 61160de, 59f5953).
		limit := g.IntRange(1, 30)
		sum := TruncateHTMLToBlockBoundary(htmlDoc, limit)
		if len(sum) > len(htmlDoc) {
			t.Fatalf("block summary longer than input: %d > %d", len(sum), len(htmlDoc))
		}
		if sum != "" && !strings.HasSuffix(strings.TrimSpace(sum), "</p>") {
			t.Fatalf("block summary did not end at </p> boundary: %q", sum)
		}

		// 3. TruncateHTMLByWords balances simple <p> tags and is monotonic in word budget (3eea9fb, 2e90213).
		sSmall := TruncateHTMLByWords(htmlDoc, 2)
		sLarge := TruncateHTMLByWords(htmlDoc, 500)
		if strings.Count(sSmall, "<p>") != strings.Count(sSmall, "</p>") {
			t.Fatalf("unbalanced <p> in TruncateHTMLByWords: %q", sSmall)
		}
		if len(sSmall) > len(sLarge) {
			t.Fatalf("TruncateHTMLByWords not monotonic: len(2)=%d > len(500)=%d", len(sSmall), len(sLarge))
		}
	})
}

// Property for fix commits: bc13505, 5153237, 9324d08, fe4d61c, 17a3bf7, d05fae9,
// 8c4a917, e48482f, a95d3e1, 1e33b68, c9f7c60, 6e92f09, d6437b7, d2a6e52, 9a78ad7, bd2b6bb.
func TestProp_BuildDraftExclusionTaxonomiesHooksAndAssets(t *testing.T) {
	testprop.Check(t, 15, func(t *testing.T, g *testprop.Gen) {
		src := t.TempDir()
		out := t.TempDir()
		_ = os.MkdirAll(filepath.Join(src, "content", "posts"), 0o755)
		_ = os.MkdirAll(filepath.Join(src, "layouts", "_default"), 0o755)
		_ = os.MkdirAll(filepath.Join(src, "static", "css"), 0o755)

		_ = os.WriteFile(filepath.Join(src, "huan.yaml"), []byte("title: PropSite\nbaseURL: https://prod.example.com/\n"), 0o644)
		_ = os.WriteFile(filepath.Join(src, "static", "css", "app.css"), []byte("body{}"), 0o644)
		_ = os.WriteFile(filepath.Join(src, "layouts", "_default", "single.html"),
			[]byte(`<!doctype html><html><head><link rel="stylesheet" href="/css/app.css"></head><body>{{ .Title }}|{{ if .Parent }}{{ range .Parent.RegularPages }}[{{ .Title }}]{{ end }}{{ end }}</body></html>`), 0o644)
		_ = os.WriteFile(filepath.Join(src, "layouts", "_default", "list.html"),
			[]byte(`<html><body>{{ range .Pages }}[{{ .Title }}]{{ end }}</body></html>`), 0o644)
		_ = os.WriteFile(filepath.Join(src, "layouts", "index.html"),
			[]byte(`<html><body>{{ range .Site.RegularPages }}[{{ .Title }}]{{ end }}</body></html>`), 0o644)

		cjkTag := g.CJK(2, 4)
		draftTitle := "SECRET_DRAFT_" + g.ASCIIIdent(5, 8)
		pubCount := g.IntRange(1, 3)
		for i := 0; i < pubCount; i++ {
			body := fmt.Sprintf("---\ntitle: Pub-%d\ndate: 2026-01-%02d\ntags:\n  - %q\n---\nHello %s\n", i, i+1, cjkTag, g.MixedSentence(3, 6))
			_ = os.WriteFile(filepath.Join(src, "content", "posts", fmt.Sprintf("p%d.md", i)), []byte(body), 0o644)
		}
		draftBody := fmt.Sprintf("---\ntitle: %s\ndraft: true\ndate: 2026-02-01\ntags:\n  - %q\n---\nSecret\n", draftTitle, cjkTag)
		_ = os.WriteFile(filepath.Join(src, "content", "posts", "secret.md"), []byte(draftBody), 0o644)

		// Register a PostBuildHook (c9f7c60) and verify invocation count == 1.
		reg := plugin.NewRegistry()
		hook := &propPostBuildHook{}
		_ = reg.Register(hook)

		// Register a ThemePlugin with embedded asset (6e92f09, d6437b7).
		assetName := "theme-" + g.ASCIIIdent(4, 6) + ".css"
		tp := &propThemePlugin{
			name:   "proptheme",
			assets: fstest.MapFS{assetName: &fstest.MapFile{Data: []byte("/*t*/")}},
		}
		_ = reg.Register(tp)
		tm := theme.NewManager(reg)
		if err := tm.Activate("proptheme"); err != nil {
			t.Fatalf("Activate proptheme: %v", err)
		}

		baseOverride := fmt.Sprintf("http://127.0.0.1:%d/", g.IntRange(10000, 50000))
		lrURL := fmt.Sprintf("http://127.0.0.1:%d/livereload.js", g.IntRange(10000, 50000))

		res, err := BuildSite(Options{
			SourceDir:        src,
			OutputDir:        out,
			IncludeDrafts:    false,
			BaseURLOverride:  baseOverride,
			InjectLiveReload: true,
			LiveReloadURL:    lrURL,
			PluginRegistry:   reg,
			ThemeManager:     tm,
		})
		if err != nil {
			t.Fatalf("BuildSite: %v", err)
		}
		if res.Errors != 0 {
			t.Fatalf("unexpected build errors: %d", res.Errors)
		}

		// Property 1 (bc13505, 5153237): draftTitle NEVER appears in home, section list, RSS, sitemap, prev/next, or api JSON.
		for _, rel := range []string{"index.html", "index.xml", "sitemap.xml", "posts/index.html", "posts/index.xml", "posts/p0/index.html", "api/posts.json"} {
			data, err := os.ReadFile(filepath.Join(out, rel))
			if err != nil {
				continue
			}
			if strings.Contains(string(data), draftTitle) {
				t.Fatalf("draft %q leaked into %s", draftTitle, rel)
			}
		}

		// Property 2 (a95d3e1, e48482f): BaseURLOverride & absolute LiveReloadURL present in rendered page.
		p0HTML, err := os.ReadFile(filepath.Join(out, "posts", "p0", "index.html"))
		if err != nil {
			t.Fatalf("read p0: %v", err)
		}
		if !strings.Contains(string(p0HTML), baseOverride+"css/app.css") {
			t.Fatalf("BaseURLOverride not applied in p0: %s", string(p0HTML))
		}
		if !strings.Contains(string(p0HTML), lrURL) {
			t.Fatalf("absolute LiveReloadURL %q missing in p0", lrURL)
		}

		// Property 3 (9324d08, fe4d61c): tags/index.xml exists and encodes CJK tag URL (no raw CJK inside <link>).
		tagsRSS, err := os.ReadFile(filepath.Join(out, "tags", "index.xml"))
		if err != nil {
			t.Fatalf("tags/index.xml missing: %v", err)
		}
		if !strings.Contains(string(tagsRSS), "%") {
			t.Fatalf("CJK tag URL in tags/index.xml should be percent-encoded: %s", string(tagsRSS))
		}

		// Property 4 (c9f7c60, 6e92f09): PostBuildHook invoked once & theme asset written to output.
		if hook.calls.Load() != 1 {
			t.Fatalf("PostBuildHook calls=%d want 1", hook.calls.Load())
		}
		if _, err := os.Stat(filepath.Join(out, "theme", "proptheme", assetName)); err != nil {
			t.Fatalf("theme embedded asset theme/proptheme/%s not written: %v", assetName, err)
		}
	})
}

// Property for fix commit: 1e33b68 (missing referenced assets fail the build).
func TestProp_AssetGateFailsOnMissingReferencedAsset(t *testing.T) {
	testprop.Check(t, 15, func(t *testing.T, g *testprop.Gen) {
		src := t.TempDir()
		out := t.TempDir()
		_ = os.MkdirAll(filepath.Join(src, "content", "posts"), 0o755)
		_ = os.MkdirAll(filepath.Join(src, "layouts", "_default"), 0o755)
		_ = os.WriteFile(filepath.Join(src, "huan.yaml"), []byte("title: AssetGate\nbaseURL: https://example.com/\n"), 0o644)
		missing := "/css/missing-" + g.ASCIIIdent(4, 8) + ".css"
		_ = os.WriteFile(filepath.Join(src, "layouts", "_default", "single.html"),
			[]byte(fmt.Sprintf(`<html><head><link rel="stylesheet" href="%s"></head><body>{{ .Title }}</body></html>`, missing)), 0o644)
		_ = os.WriteFile(filepath.Join(src, "layouts", "_default", "list.html"), []byte("L"), 0o644)
		_ = os.WriteFile(filepath.Join(src, "layouts", "index.html"), []byte("H"), 0o644)
		_ = os.WriteFile(filepath.Join(src, "content", "posts", "a.md"), []byte("---\ntitle: A\n---\nhi\n"), 0o644)

		_, err := BuildSite(Options{SourceDir: src, OutputDir: out})
		if err == nil {
			t.Fatalf("expected build to fail on missing referenced asset %s", missing)
		}
	})
}

// Property for fix commits: 6015558 (default language always builds first), 8c4a917 (preserve empty slices).
func TestProp_MultisiteDefaultLanguageFirstAndEmptySlicePreservation(t *testing.T) {
	testprop.Check(t, 15, func(t *testing.T, g *testprop.Gen) {
		// 1. Regardless of weights (even en.weight < zh.weight), default language always builds first
		// and does not wipe secondary language outputs (6015558).
		src := t.TempDir()
		out := t.TempDir()
		_ = os.MkdirAll(filepath.Join(src, "content", "posts"), 0o755)
		_ = os.MkdirAll(filepath.Join(src, "layouts", "_default"), 0o755)
		zhWeight := g.IntRange(5, 100)
		enWeight := g.IntRange(1, zhWeight-1)
		yamlCfg := fmt.Sprintf(`title: Multi
baseURL: https://example.com/
defaultContentLanguage: zh-cn
languages:
  zh-cn:
    languageCode: zh-cn
    weight: %d
    baseURL: ""
  en:
    languageCode: en
    weight: %d
    baseURL: "/en"
`, zhWeight, enWeight)
		_ = os.WriteFile(filepath.Join(src, "huan.yaml"), []byte(yamlCfg), 0o644)
		_ = os.WriteFile(filepath.Join(src, "layouts", "_default", "single.html"), []byte("{{ .Title }}"), 0o644)
		_ = os.WriteFile(filepath.Join(src, "layouts", "_default", "list.html"), []byte("L"), 0o644)
		_ = os.WriteFile(filepath.Join(src, "layouts", "index.html"), []byte("H"), 0o644)
		_ = os.WriteFile(filepath.Join(src, "content", "posts", "a.md"), []byte("---\ntitle: ZH\n---\nzh\n"), 0o644)
		_ = os.WriteFile(filepath.Join(src, "content", "posts", "a.en.md"), []byte("---\ntitle: EN\n---\nen\n"), 0o644)

		res, err := BuildMultiSite(Options{SourceDir: src, OutputDir: out})
		if err != nil {
			t.Fatalf("BuildMultiSite: %v", err)
		}
		if len(res.PerLanguage) != 2 || res.PerLanguage[0].Code != "zh-cn" {
			t.Fatalf("default language must build first even when enWeight=%d < zhWeight=%d; got %+v", enWeight, zhWeight, res.PerLanguage)
		}
		if _, err := os.Stat(filepath.Join(out, "en", "posts", "a", "index.html")); err != nil {
			t.Fatalf("en output was wiped or missing: %v", err)
		}

		// 2. cloneInputPage preserves empty non-nil vs nil slices (8c4a917).
		pg := &content.Page{
			Title:    g.Word(3, 8),
			Tags:     []string{},
			Keywords: nil,
		}
		if g.Bool() {
			pg.Tags, pg.Keywords = nil, []string{}
		}
		cloned := cloneInputPage(pg)
		if (pg.Tags == nil) != (cloned.Tags == nil) {
			t.Fatalf("Tags nilness not preserved: orig=%#v cloned=%#v", pg.Tags, cloned.Tags)
		}
		if (pg.Keywords == nil) != (cloned.Keywords == nil) {
			t.Fatalf("Keywords nilness not preserved: orig=%#v cloned=%#v", pg.Keywords, cloned.Keywords)
		}
	})
}

type propPostBuildHook struct {
	calls atomic.Int32
}

func (h *propPostBuildHook) Name() string                      { return "prop_post_hook" }
func (h *propPostBuildHook) Version() string                   { return "1.0.0" }
func (h *propPostBuildHook) Init(map[string]interface{}) error { return nil }
func (h *propPostBuildHook) Close() error                      { return nil }
func (h *propPostBuildHook) OnOutputWritten(context.Context, string) error {
	h.calls.Add(1)
	return nil
}

var _ pkgplugin.PostBuildHook = (*propPostBuildHook)(nil)

type propThemePlugin struct {
	name   string
	assets fs.FS
}

func (p *propThemePlugin) Name() string                      { return p.name }
func (p *propThemePlugin) Version() string                   { return "1.0.0" }
func (p *propThemePlugin) Init(map[string]interface{}) error { return nil }
func (p *propThemePlugin) Close() error                      { return nil }
func (p *propThemePlugin) Info() map[string]any {
	return map[string]any{"name": p.name, "version": "1.0.0"}
}
func (p *propThemePlugin) Templates() []map[string]string { return nil }
func (p *propThemePlugin) FuncMap() htmltmpl.FuncMap      { return nil }
func (p *propThemePlugin) Assets() fs.FS                  { return p.assets }

var _ pkgplugin.ThemePlugin = (*propThemePlugin)(nil)
