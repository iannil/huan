package template

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/iannil/huan/internal/config"
	"github.com/iannil/huan/internal/content"
	"github.com/iannil/huan/internal/testprop"
)

func TestProp_R2_Funcs_SafeModFirstLastToIntIndexAndSitePath(t *testing.T) {
	fm := FuncMap("https://example.com/")
	modFn := fm["mod"].(func(int, int) int)
	testprop.Check(t, 80, func(t *testing.T, g *testprop.Gen) {
		a := g.IntRange(-1000, 1000)
		if got := modFn(a, 0); got != 0 {
			t.Fatalf("mod(%d, 0) = %d, want 0", a, got)
		}
		neg := -g.IntRange(1, 50)
		sl := []interface{}{1, 2, 3}
		if f, err := firstFunc(neg, sl); err != nil || len(f.([]interface{})) != 0 {
			t.Fatalf("first(%d) = %v, %v", neg, f, err)
		}
		if l, err := lastFunc(neg, sl); err != nil || len(l) != 0 {
			t.Fatalf("last(%d) = %v, %v", neg, l, err)
		}
		big := int64(1<<53) + int64(g.IntRange(1, 100))
		if got, ok := toIntOK(big); !ok || int64(got) != big {
			t.Fatalf("toIntOK(%d) lost precision: got %d ok=%v", big, got, ok)
		}
		if _, ok := toIntOK(fmt.Sprintf("%dabc", g.IntRange(1, 99))); ok {
			t.Fatalf("toIntOK accepted trailing garbage")
		}
		// Typed maps & slices (Taxonomies / Menus) must work with index/isset.
		tax := map[string]TaxonomyContext{"tags": {"go": {&Context{Title: "Hi"}}}}
		if !issetFunc(tax, "tags") {
			t.Fatalf("isset failed on typed TaxonomyContext map")
		}
		if v, err := indexFunc(tax, "tags", "go", 0); err != nil || v == nil || v.(*Context).Title != "Hi" {
			t.Fatalf("index failed on typed TaxonomyContext: %v, %v", v, err)
		}
		// Traversal paths must always fail resolveSitePath.
		for _, bad := range []string{"./..", "a/../../b", `a\..\b`, "/etc/passwd"} {
			if _, err := resolveSitePath(bad); err == nil {
				t.Fatalf("resolveSitePath accepted %q", bad)
			}
		}
		// replaceDottedFuncs must leave prose outside {{ ... }} intact while rewriting inside {{ ... }}.
		tpl := `<p>os.Getenv and strings.Split</p>{{ strings.Split .Title "," }}`
		rewritten := replaceDottedFuncs(tpl)
		if !strings.Contains(rewritten, "<p>os.Getenv and strings.Split</p>") || !strings.Contains(rewritten, "{{ strings_Split") {
			t.Fatalf("replaceDottedFuncs corrupted prose or missed action: %q", rewritten)
		}
	})
}

func TestProp_R2_Loader_UserOverridesRSSAndSitemap(t *testing.T) {
	testprop.Check(t, 15, func(t *testing.T, g *testprop.Gen) {
		dir := t.TempDir()
		defDir := filepath.Join(dir, "layouts", "_default")
		if err := os.MkdirAll(defDir, 0o755); err != nil {
			t.Fatal(err)
		}
		marker := "CUSTOM-" + g.ASCIIIdent(4, 10)
		_ = os.WriteFile(filepath.Join(defDir, "rss.xml"), []byte(`<rss>{{ with .OutputFormats.Get "RSS" }}{{ printf "type=%q" .MediaType | safeHTML }}{{ end }}`+marker+`</rss>`), 0o644)
		_ = os.WriteFile(filepath.Join(defDir, "sitemap.xml"), []byte("<urlset>"+marker+"</urlset>"), 0o644)

		tmpls, err := LoadAllTemplates(dir, "https://example.com/")
		if err != nil {
			t.Fatalf("LoadAllTemplates: %v", err)
		}
		r := NewRenderer(tmpls, FuncMap("https://example.com/"))
		ctx := &Context{Site: &SiteContext{BaseURL: "https://example.com/"}, OutputFormats: DefaultPageOutputFormats("https://example.com/", "/")}
		for _, name := range []string{"_default/rss.xml", "_default/sitemap.xml"} {
			out, err := r.Render(name, ctx)
			if err != nil || !strings.Contains(out, marker) {
				t.Fatalf("user override for %s was clobbered: out=%q err=%v", name, out, err)
			}
			if name == "_default/rss.xml" && !strings.Contains(out, `type="application/rss+xml"`) {
				t.Fatalf("MediaType did not format cleanly in rss.xml: %q", out)
			}
		}
	})
}

func TestProp_R2_Context_ConcurrentPaginatorAndReadingTime(t *testing.T) {
	testprop.Check(t, 20, func(t *testing.T, g *testprop.Gen) {
		cfg := config.Defaults()
		wc := g.IntRange(1, 2000)
		pg := &content.Page{Title: "T", URL: "/p/", Kind: "section", WordCount: wc}
		siteCtx := NewSiteContext(&content.Site{Title: "S", BaseURL: cfg.BaseURL}, cfg)
		ctx := NewContext(pg, siteCtx, cfg)
		wantRT := max((wc+199)/200, 1)
		if ctx.ReadingTime != wantRT {
			t.Fatalf("ReadingTime = %d, want %d for WordCount=%d", ctx.ReadingTime, wantRT, wc)
		}
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if p := ctx.Paginator(); p == nil || p.PageNumber != 1 {
					t.Errorf("unexpected paginator: %+v", p)
				}
			}()
		}
		wg.Wait()
	})
}
