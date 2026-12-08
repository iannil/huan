package build

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iannil/huan/internal/build/cache"
	"github.com/iannil/huan/internal/config"
	"github.com/iannil/huan/internal/content"
	"github.com/iannil/huan/internal/markdown"
	"github.com/iannil/huan/internal/shortcode"
)

// Regression for M2: MarkdownCache.ClearAll() invalidates BOTH memory and disk tiers.
func TestRegression_M2_MarkdownCacheClearInvalidatesDiskTier(t *testing.T) {
	diskDir := t.TempDir()
	mc, err := NewPersistentMarkdownCache(1<<20, diskDir, "test-ns", 1<<20)
	if err != nil {
		t.Fatalf("NewPersistentMarkdownCache: %v", err)
	}
	defer mc.Close()

	k := markdownContentKey("raw", "expanded", [32]byte{1})
	mc.put(k, markdownValue{HTML: "<p>stale</p>", Plain: "stale", WordCount: 1})
	mc.ClearAll()

	if got, ok := mc.get(k); ok {
		t.Fatalf("expected cache miss after ClearAll(), got stale hit %+v", got)
	}
}

// Regression for V6: RenderPage does NOT wipe OutputDir.
func TestRegression_V6_RenderPagePreservesOutputDir(t *testing.T) {
	src := t.TempDir()
	out := t.TempDir()

	_ = os.WriteFile(filepath.Join(src, "huan.yaml"), []byte("title: T\nbaseURL: http://example.com/\n"), 0o644)
	_ = os.MkdirAll(filepath.Join(src, "content", "posts"), 0o755)
	_ = os.WriteFile(filepath.Join(src, "content", "posts", "hello.md"), []byte("---\ntitle: Hello\n---\nhi\n"), 0o644)
	_ = os.MkdirAll(filepath.Join(src, "layouts", "_default"), 0o755)
	_ = os.WriteFile(filepath.Join(src, "layouts", "_default", "single.html"), []byte("<h1>{{ .Title }}</h1>"), 0o644)

	sentinel := filepath.Join(out, "index.html")
	_ = os.WriteFile(sentinel, []byte("precious site"), 0o644)

	pg := &content.Page{
		Title: "Hello", Kind: "page", Section: "posts",
		URL: "/posts/hello/", RelPath: "posts/hello.md",
	}
	html, err := RenderPage(Options{SourceDir: src, OutputDir: out}, pg)
	if err != nil {
		t.Fatalf("RenderPage: %v", err)
	}
	if !strings.Contains(html, "<h1>Hello</h1>") {
		t.Fatalf("unexpected html: %q", html)
	}
	data, err := os.ReadFile(sentinel)
	if err != nil || string(data) != "precious site" {
		t.Fatalf("RenderPage wiped OutputDir sentinel: err=%v data=%q", err, string(data))
	}
}

// Regression for V5: IncrementalRender respects shouldRender and never writes drafts when IncludeDrafts=false.
func TestRegression_V5_IncrementalRenderExcludesDrafts(t *testing.T) {
	src := t.TempDir()
	out := t.TempDir()

	_ = os.WriteFile(filepath.Join(src, "huan.yaml"), []byte("title: T\nbaseURL: http://example.com/\n"), 0o644)
	_ = os.MkdirAll(filepath.Join(src, "content", "posts"), 0o755)
	_ = os.MkdirAll(filepath.Join(src, "layouts", "_default"), 0o755)
	_ = os.WriteFile(filepath.Join(src, "layouts", "_default", "single.html"), []byte("SINGLE:{{ .Title }}"), 0o644)
	_ = os.WriteFile(filepath.Join(src, "layouts", "_default", "list.html"), []byte("LIST"), 0o644)
	_ = os.WriteFile(filepath.Join(src, "layouts", "index.html"), []byte("HOME"), 0o644)
	_ = os.WriteFile(filepath.Join(src, "content", "posts", "secret.md"), []byte("---\ntitle: Secret\ndraft: true\n---\nTop secret\n"), 0o644)

	pc := NewPipelineCache()
	if _, err := BuildSite(Options{SourceDir: src, OutputDir: out, IncludeDrafts: false, PipelineCache: pc}); err != nil {
		t.Fatalf("BuildSite: %v", err)
	}
	if err := IncrementalRender(Options{SourceDir: src, OutputDir: out, IncludeDrafts: false}, pc, []string{"/posts/secret/"}); err != nil {
		t.Fatalf("IncrementalRender: %v", err)
	}
	secretOut := filepath.Join(out, "posts", "secret", "index.html")
	if _, err := os.Stat(secretOut); !os.IsNotExist(err) {
		t.Fatalf("IncrementalRender leaked draft to %s (stat err=%v)", secretOut, err)
	}
}

// Regression for V8: Tags & slugs containing "../" are confined strictly inside OutputDir.
func TestRegression_V8_TagAndSlugCannotEscapePublishDir(t *testing.T) {
	parent := t.TempDir()
	src := filepath.Join(parent, "site")
	out := filepath.Join(parent, "pub")
	_ = os.MkdirAll(filepath.Join(src, "content", "posts"), 0o755)
	_ = os.MkdirAll(filepath.Join(src, "layouts", "_default"), 0o755)
	_ = os.WriteFile(filepath.Join(src, "huan.yaml"), []byte("title: T\nbaseURL: http://example.com/\n"), 0o644)
	_ = os.WriteFile(filepath.Join(src, "layouts", "_default", "single.html"), []byte("SAFE-SLUG"), 0o644)
	_ = os.WriteFile(filepath.Join(src, "layouts", "_default", "list.html"), []byte("SAFE-TAG"), 0o644)
	_ = os.WriteFile(filepath.Join(src, "layouts", "index.html"), []byte("HOME"), 0o644)
	md := "---\ntitle: Evil\nslug: \"../../escaped-slug\"\ntags:\n  - \"../../escaped-tag\"\n---\nhi\n"
	_ = os.WriteFile(filepath.Join(src, "content", "posts", "evil.md"), []byte(md), 0o644)

	if _, err := BuildSite(Options{SourceDir: src, OutputDir: out}); err != nil {
		t.Fatalf("BuildSite: %v", err)
	}
	if _, err := os.Stat(filepath.Join(parent, "escaped-slug", "index.html")); !os.IsNotExist(err) {
		t.Fatalf("slug traversal escaped publishDir!")
	}
	if _, err := os.Stat(filepath.Join(parent, "escaped-tag", "index.html")); !os.IsNotExist(err) {
		t.Fatalf("tag traversal escaped publishDir!")
	}
}

// Regression for V12: SwapBuildDir recovers cleanly when liveDir is missing after a crash.
func TestRegression_V12_SwapBuildDirRecoversMissingLiveDir(t *testing.T) {
	root := t.TempDir()
	live := filepath.Join(root, "live")
	old := live + ".old"
	next := filepath.Join(root, "next")
	_ = os.MkdirAll(old, 0o755)
	_ = os.MkdirAll(next, 0o755)
	_ = os.WriteFile(filepath.Join(next, "index.html"), []byte("recovered"), 0o644)

	if err := SwapBuildDir(live+"/", next); err != nil {
		t.Fatalf("SwapBuildDir failed to recover missing liveDir: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(live, "index.html"))
	if err != nil || string(data) != "recovered" {
		t.Fatalf("liveDir missing recovered content: err=%v data=%q", err, string(data))
	}
}

// Regression for V4: Frontmatter "---" inside YAML comment does NOT split frontmatter or drop draft: true.
func TestRegression_V4_FrontmatterCommentDashPreservesDraft(t *testing.T) {
	raw := []byte("---\ntitle: Internal\n# --- divider\ndraft: true\n---\nSecret body\n")
	pg, err := content.LoadPageFromFrontmatterData(raw, "posts/secret.md")
	if err != nil {
		t.Fatalf("unexpected parse error: %v", err)
	}
	if !pg.Draft {
		t.Fatalf("expected pg.Draft == true when YAML comment contains ---")
	}
}

// Regression for V2: Shortcodes accept '/' in args and inline/unknown shortcodes don't abort later shortcodes.
func TestRegression_V2_ShortcodePathsAndContinuation(t *testing.T) {
	reg := shortcode.NewRegistry()
	out1, err := reg.Expand(`{{< img src="/images/a.png" alt="x" >}}`, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out1, `/images/a.png`) || strings.Contains(out1, "{{<") {
		t.Fatalf("img shortcode with path failed to expand: %q", out1)
	}

	reg.Register("box", func(ctx *shortcode.Context) (string, error) {
		return "<div>" + ctx.Inner + "</div>", nil
	})
	out2, err := reg.Expand(`{{< img src="a.png" >}} {{< box >}}hi{{< /box >}}`, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out2, "<div>hi</div>") || strings.Contains(out2, "{{<") {
		t.Fatalf("block shortcode after inline shortcode failed to expand: %q", out2)
	}
}

// Regression for V3: Emoji shortcodes expand even on pages with no <pre>/<code> blocks.
func TestRegression_V3_EmojiExpandsWithoutCodeBlock(t *testing.T) {
	r := markdown.NewRenderer(&config.MarkupConfig{})
	htmlNoCode, err := r.Render("Hello :white_check_mark:")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(htmlNoCode, "&#9989;") {
		t.Fatalf("emoji not expanded on page without code block: %q", htmlNoCode)
	}
}

// Regression for V16: Block summary closes enclosing <blockquote>; TruncateHTMLByWords ignores HTML comments.
func TestRegression_V16_SummaryBlockClosingAndComments(t *testing.T) {
	in := "<blockquote><p>one two three four five</p><p>six seven</p></blockquote>"
	trunc := TruncateHTMLToBlockBoundary(in, 3)
	if !strings.Contains(trunc, "</blockquote>") {
		t.Fatalf("expected closed </blockquote> in %q", trunc)
	}
	byWords := TruncateHTMLByWords("<!-- note --><p>one two three</p>", 1)
	if strings.Contains(byWords, "</!-->") {
		t.Fatalf("bogus </!--> closing tag emitted: %q", byWords)
	}
}

// Regression for V16: Top-level $$ does not falsely match quoted `> $$` and swallow the rest of the document.
func TestRegression_V16_MathBlockDoesNotSwallowAfterQuotedClose(t *testing.T) {
	r := markdown.NewRenderer(&config.MarkupConfig{})
	md := "$$\nx = 1\n\n> $$\n\nRest of document\n"
	html, err := r.Render(md)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(html, "<p>Rest of document</p>") {
		t.Fatalf("Rest of document was swallowed by math block: %q", html)
	}
}

// Regression for V1: ContentCache.GetOrLoad is concurrency-safe under -race.
func TestRegression_V1_ContentCacheConcurrentGetOrLoadRaceFree(t *testing.T) {
	c := cache.NewContentCache(10)
	c.Store("a.md", &content.Page{Title: "A"}, time.Now())
	c.Store("b.md", &content.Page{Title: "B"}, time.Now())
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			key := "a.md"
			if id%2 == 1 {
				key = "b.md"
			}
			for j := 0; j < 200; j++ {
				_, _ = c.GetOrLoad(key, func(string) (*content.Page, time.Time, error) {
					return &content.Page{}, time.Now(), nil
				})
			}
		}(i)
	}
	wg.Wait()
}
