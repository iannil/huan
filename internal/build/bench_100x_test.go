package build

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/iannil/huan/internal/build/snapshot"
	"github.com/iannil/huan/internal/content"
	"github.com/iannil/huan/internal/plugin"
)

// buildLargeBenchSite creates a realistic 2,500-page site (matching zhurongshuo
// scale: CJK + English Markdown, tags, sections, RSS, sitemap, search, static CSS)
// and returns (sourceDir, outputDir, targetPostPath).
func buildLargeBenchSite(b *testing.B, numPages int) (string, string, string) {
	b.Helper()
	root := b.TempDir()
	src := filepath.Join(root, "site")
	out := filepath.Join(root, "public")
	_ = os.MkdirAll(filepath.Join(src, "content", "posts"), 0o755)
	_ = os.MkdirAll(filepath.Join(src, "content", "books"), 0o755)
	_ = os.MkdirAll(filepath.Join(src, "layouts", "_default"), 0o755)
	_ = os.MkdirAll(filepath.Join(src, "static", "css"), 0o755)

	_ = os.WriteFile(filepath.Join(src, "huan.yaml"), []byte(`title: Benchmark Site
baseURL: https://bench.example.com/
paginate: 20
minify: false
`), 0o644)
	_ = os.WriteFile(filepath.Join(src, "static", "css", "main.css"), []byte("body{margin:0;font-family:sans-serif;}\n"), 0o644)
	_ = os.WriteFile(filepath.Join(src, "layouts", "_default", "single.html"), []byte(`<!doctype html><html><head><title>{{ .Title }}</title><link rel="stylesheet" href="/css/main.css"></head><body><article><h1>{{ .Title }}</h1><div class="meta">{{ .WordCount }} words</div>{{ .Content }}</article></body></html>`), 0o644)
	_ = os.WriteFile(filepath.Join(src, "layouts", "_default", "list.html"), []byte(`<!doctype html><html><head><title>{{ .Title }}</title></head><body><h1>{{ .Title }}</h1><ul>{{ range .Pages }}<li><a href="{{ .RelPermalink }}">{{ .Title }}</a></li>{{ end }}</ul></body></html>`), 0o644)
	_ = os.WriteFile(filepath.Join(src, "layouts", "index.html"), []byte(`<!doctype html><html><head><title>{{ .Site.Title }}</title></head><body><h1>{{ .Site.Title }}</h1><ul>{{ range .Paginator.Pages }}<li><a href="{{ .RelPermalink }}">{{ .Title }}</a><p>{{ .Summary }}</p></li>{{ end }}</ul></body></html>`), 0o644)

	tagsPool := []string{"architecture", "golang", "systems", "哲学", "技术", "性能", "编译", "设计"}
	var targetPath string
	for i := 0; i < numPages; i++ {
		sec := "posts"
		if i%5 == 0 {
			sec = "books"
		}
		tag1 := tagsPool[i%len(tagsPool)]
		tag2 := tagsPool[(i*3+1)%len(tagsPool)]
		day := (i % 28) + 1
		month := ((i / 28) % 12) + 1
		year := 2020 + (i / 336)
		body := fmt.Sprintf(`---
title: "Article %04d 现实建构与系统架构"
date: %04d-%02d-%02dT10:00:00Z
tags:
  - %q
  - %q
---
这是第 %d 篇文章的正文开头，用于测试静态站点生成器的增量重建吞吐量与摘要边界。

<!--more-->

## 第二节：深入分析

这里包含多段中英文混合正文与代码片段：

`+"```go\nfunc fib(n int) int { return n }\n```"+`

总结第 %d 篇核心观点，保持稳定结构以模拟真实内容仓库。
`, i, year, month, day, tag1, tag2, i, i)
		p := filepath.Join(src, "content", sec, fmt.Sprintf("article-%04d.md", i))
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			b.Fatal(err)
		}
		if i == numPages/2 {
			targetPath = p
		}
	}
	return src, out, targetPath
}

// BenchmarkBaseline_CachedFullRebuild2500 measures warm-cached full rebuild latency
// after editing 1 page in a 2,500-page site.
func BenchmarkBaseline_CachedFullRebuild2500(b *testing.B) {
	src, out, targetPath := buildLargeBenchSite(b, 2500)
	mdCache := NewMarkdownCache(128 << 20)
	parseCache := content.NewParseCache(64 << 20)

	if _, err := BuildSite(Options{
		SourceDir:     src,
		OutputDir:     out,
		MarkdownCache: mdCache,
		ParseCache:    parseCache,
		Logf:          func(string, ...any) {},
	}); err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		updated := fmt.Sprintf(`---
title: "Article 1250 现实建构与系统架构"
date: 2023-09-19T10:00:00Z
tags:
  - "systems"
  - "设计"
---
这是第 1250 篇文章的正文开头，用于测试静态站点生成器的增量重建吞吐量与摘要边界。

<!--more-->

## 第二节：深入分析（修订 %d）

修订内容 iteration=%d。
`, i, i)
		if err := os.WriteFile(targetPath, []byte(updated), 0o644); err != nil {
			b.Fatal(err)
		}
		if _, err := BuildSite(Options{
			SourceDir:     src,
			OutputDir:     out,
			MarkdownCache: mdCache,
			ParseCache:    parseCache,
			Logf:          func(string, ...any) {},
		}); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkBaseline_ColdFullBuild2500 measures cold full build of 2,500 pages.
func BenchmarkBaseline_ColdFullBuild2500(b *testing.B) {
	src, out, _ := buildLargeBenchSite(b, 2500)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := BuildSite(Options{
			SourceDir: src,
			OutputDir: out,
			Logf:      func(string, ...any) {},
		}); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkStage2_IncrementalEngineBodyEdit measures Stage-2 IncrementalEngine
// latency on the exact same 2,500-page 1-page body edit workload.
func BenchmarkStage2_IncrementalEngineBodyEdit(b *testing.B) {
	src, out, targetPath := buildLargeBenchSite(b, 2500)
	eng := NewIncrementalEngine(Options{
		SourceDir: src,
		OutputDir: out,
		Logf:      func(string, ...any) {},
	})
	if _, err := eng.FullBuild(); err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		updated := fmt.Sprintf(`---
title: "Article 1250 现实建构与系统架构"
date: 2023-09-19T10:00:00Z
tags:
  - "systems"
  - "设计"
---
这是第 1250 篇文章的正文开头，用于测试静态站点生成器的增量重建吞吐量与摘要边界。

<!--more-->

## 第二节：深入分析（修订 %d）

修订内容 iteration=%d。
`, i, i)
		if err := os.WriteFile(targetPath, []byte(updated), 0o644); err != nil {
			b.Fatal(err)
		}
		res, err := eng.Rebuild([]string{targetPath})
		if err != nil {
			b.Fatal(err)
		}
		if res.Mode != "incremental" {
			b.Fatalf("expected incremental mode, got %+v", res)
		}
	}
}

// BenchmarkStage2_IncrementalEngineWithContentAPI measures Stage-2
// IncrementalEngine latency on a 2,500-page site with ai.contentAPI enabled.
func BenchmarkStage2_IncrementalEngineWithContentAPI(b *testing.B) {
	src, out, targetPath := buildLargeBenchSite(b, 2500)
	_ = os.WriteFile(filepath.Join(src, "huan.yaml"), []byte("title: Benchmark Site\nbaseURL: https://bench.example.com/\npaginate: 20\nminify: false\nai:\n  contentAPI: true\n"), 0o644)
	eng := NewIncrementalEngine(Options{
		SourceDir: src,
		OutputDir: out,
		Logf:      func(string, ...any) {},
	})
	if _, err := eng.FullBuild(); err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		updated := fmt.Sprintf(`---
title: "Article 1250 现实建构与系统架构"
date: 2023-09-19T10:00:00Z
tags:
  - "systems"
  - "设计"
---
这是第 1250 篇文章的正文开头，用于测试静态站点生成器的增量重建吞吐量与摘要边界。

<!--more-->

## 第二节：深入分析（修订 %d）

修订内容 iteration=%d。
`, i, i)
		if err := os.WriteFile(targetPath, []byte(updated), 0o644); err != nil {
			b.Fatal(err)
		}
		res, err := eng.Rebuild([]string{targetPath})
		if err != nil {
			b.Fatal(err)
		}
		if res.Mode != "incremental" {
			b.Fatalf("expected incremental mode, got %+v", res)
		}
	}
}

// BenchmarkStage2_IncrementalEngineTitleAndSummaryEdit measures Stage-2
// IncrementalEngine latency when a 1-page edit changes Title + Summary + Body.
func BenchmarkStage2_IncrementalEngineTitleAndSummaryEdit(b *testing.B) {
	src, out, targetPath := buildLargeBenchSite(b, 2500)
	eng := NewIncrementalEngine(Options{
		SourceDir: src,
		OutputDir: out,
		Logf:      func(string, ...any) {},
	})
	if _, err := eng.FullBuild(); err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		updated := fmt.Sprintf(`---
title: "Article 1250 Updated Title %d"
date: 2023-09-19T10:00:00Z
tags:
  - "systems"
  - "设计"
---
新的摘要内容 iteration=%d。

<!--more-->

正文更新 %d。
`, i, i, i)
		if err := os.WriteFile(targetPath, []byte(updated), 0o644); err != nil {
			b.Fatal(err)
		}
		res, err := eng.Rebuild([]string{targetPath})
		if err != nil {
			b.Fatal(err)
		}
		if res.Mode != "incremental" {
			b.Fatalf("expected incremental mode, got %+v", res)
		}
	}
}

// BenchmarkStage2_IncrementalEngineStaticEdit measures Stage-2 IncrementalEngine
// latency on editing 1 static CSS file in a 2,500-page site.
func BenchmarkStage2_IncrementalEngineStaticEdit(b *testing.B) {
	src, out, _ := buildLargeBenchSite(b, 2500)
	cssPath := filepath.Join(src, "static", "css", "main.css")
	eng := NewIncrementalEngine(Options{
		SourceDir: src,
		OutputDir: out,
		Logf:      func(string, ...any) {},
	})
	if _, err := eng.FullBuild(); err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := os.WriteFile(cssPath, []byte(fmt.Sprintf("body{margin:%dpx;}\n", i%10)), 0o644); err != nil {
			b.Fatal(err)
		}
		res, err := eng.Rebuild([]string{cssPath})
		if err != nil {
			b.Fatal(err)
		}
		if res.Mode != "incremental" {
			b.Fatalf("expected incremental mode, got %+v", res)
		}
	}
}

// TestIncrementalEngine_ByteForByteEqualsCleanFull proves that Stage-2 incremental
// rebuilds match a clean full build byte-for-byte across body, summary, title,
// static, and structural fallback edits.
func TestIncrementalEngine_ByteForByteEqualsCleanFull(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "site")
	incOut := filepath.Join(root, "inc")
	cleanOut := filepath.Join(root, "clean")
	_ = os.MkdirAll(filepath.Join(src, "content", "posts"), 0o755)
	_ = os.MkdirAll(filepath.Join(src, "layouts", "_default"), 0o755)
	_ = os.MkdirAll(filepath.Join(src, "static", "css"), 0o755)

	_ = os.WriteFile(filepath.Join(src, "huan.yaml"), []byte("title: EquivSite\nbaseURL: https://equiv.example.com/\npaginate: 2\nai:\n  contentAPI: true\n  llmsTxt: true\n  markdownMirror: true\n"), 0o644)
	_ = os.WriteFile(filepath.Join(src, "static", "css", "app.css"), []byte("body{color:#111;}"), 0o644)
	_ = os.WriteFile(filepath.Join(src, "layouts", "_default", "single.html"), []byte(`<html><head><title>{{ .Title }}</title><link rel="stylesheet" href="/css/app.css"></head><body><h1>{{ .Title }}</h1><div>{{ .WordCount }}</div>{{ .Content }}</body></html>`), 0o644)
	_ = os.WriteFile(filepath.Join(src, "layouts", "_default", "list.html"), []byte(`<html><body><h1>{{ .Title }}</h1>{{ range .Pages }}<a href="{{ .RelPermalink }}">{{ .Title }}</a><p>{{ .Summary }}</p>{{ end }}</body></html>`), 0o644)
	_ = os.WriteFile(filepath.Join(src, "layouts", "index.html"), []byte(`<html><body>{{ range .Paginator.Pages }}<h2>{{ .Title }}</h2><p>{{ .Summary }}</p>{{ end }}</body></html>`), 0o644)

	for i := 1; i <= 5; i++ {
		p := filepath.Join(src, "content", "posts", fmt.Sprintf("p%d.md", i))
		body := fmt.Sprintf("---\ntitle: Post %d\ndate: 2026-01-%02dT10:00:00Z\ntags:\n  - \"go\"\n  - \"测试\"\n---\nIntro %d\n\n<!--more-->\n\nBody %d\n", i, i, i, i)
		_ = os.WriteFile(p, []byte(body), 0o644)
	}

	eng := NewIncrementalEngine(Options{SourceDir: src, OutputDir: incOut, Logf: func(string, ...any) {}})
	if _, err := eng.FullBuild(); err != nil {
		t.Fatalf("initial FullBuild: %v", err)
	}

	verify := func(step string) {
		t.Helper()
		_ = os.RemoveAll(cleanOut)
		if _, err := BuildSite(Options{SourceDir: src, OutputDir: cleanOut, Logf: func(string, ...any) {}}); err != nil {
			t.Fatalf("%s clean BuildSite: %v", step, err)
		}
		diff, err := snapshot.CompareTrees(incOut, cleanOut, nil)
		if err != nil {
			t.Fatalf("%s CompareTrees: %v", step, err)
		}
		if !diff.Empty() {
			t.Fatalf("%s NOT byte-identical to clean full build:\n  OnlyInA=%v\n  OnlyInB=%v\n  Different=%v", step, diff.OnlyInA, diff.OnlyInB, diff.Different)
		}
	}

	target := filepath.Join(src, "content", "posts", "p3.md")
	// Step 1: Body-only edit (after <!--more-->).
	_ = os.WriteFile(target, []byte("---\ntitle: Post 3\ndate: 2026-01-03T10:00:00Z\ntags:\n  - \"go\"\n  - \"测试\"\n---\nIntro 3\n\n<!--more-->\n\nUpdated body 3 with extra text\n"), 0o644)
	res1, err := eng.Rebuild([]string{target})
	if err != nil || res1.Mode != "incremental" {
		t.Fatalf("step 1 body edit: mode=%s err=%v", res1.Mode, err)
	}
	verify("body-only-edit")

	// Step 2: Title + Summary edit.
	_ = os.WriteFile(target, []byte("---\ntitle: Post 3 Renamed\ndate: 2026-01-03T10:00:00Z\ntags:\n  - \"go\"\n  - \"测试\"\n---\nBrand new summary 3!\n\n<!--more-->\n\nUpdated body 3\n"), 0o644)
	res2, err := eng.Rebuild([]string{target})
	if err != nil || res2.Mode != "incremental" {
		t.Fatalf("step 2 title+summary edit: mode=%s err=%v", res2.Mode, err)
	}
	verify("title-and-summary-edit")

	// Step 3: Static CSS edit.
	css := filepath.Join(src, "static", "css", "app.css")
	_ = os.WriteFile(css, []byte("body{color:#222;background:#fff;}"), 0o644)
	res3, err := eng.Rebuild([]string{css})
	if err != nil || res3.Mode != "incremental" {
		t.Fatalf("step 3 static edit: mode=%s err=%v", res3.Mode, err)
	}
	verify("static-edit")

	// Step 4: Structural edit (tags changed) -> automatic fail-closed fallback to full build.
	_ = os.WriteFile(target, []byte("---\ntitle: Post 3 Renamed\ndate: 2026-01-03T10:00:00Z\ntags:\n  - \"rust\"\n---\nBrand new summary 3!\n\n<!--more-->\n\nUpdated body 3\n"), 0o644)
	res4, err := eng.Rebuild([]string{target})
	if err != nil || res4.Mode != "full" {
		t.Fatalf("step 4 tag edit should fallback to full: mode=%s err=%v", res4.Mode, err)
	}
	verify("structural-tag-fallback")
}

// TestIncrementalEngine_SiblingNavReRenderedOnTitleChange verifies P0-1:
// when a leaf template renders sibling navigation via .Parent.RegularPages
// (e.g. book chapter sidebar or prev/next links), editing a page's Title
// re-renders sibling pages so the entire output tree remains byte-identical.
func TestIncrementalEngine_SiblingNavReRenderedOnTitleChange(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "site")
	incOut := filepath.Join(root, "inc")
	cleanOut := filepath.Join(root, "clean")
	_ = os.MkdirAll(filepath.Join(src, "content", "books", "guide"), 0o755)
	_ = os.MkdirAll(filepath.Join(src, "layouts", "_default"), 0o755)
	_ = os.MkdirAll(filepath.Join(src, "layouts", "partials"), 0o755)

	_ = os.WriteFile(filepath.Join(src, "huan.yaml"), []byte("title: BookSite\nbaseURL: https://books.example.com/\n"), 0o644)
	_ = os.WriteFile(filepath.Join(src, "layouts", "partials", "toc.html"), []byte(`<nav>{{ with .Parent }}{{ range .RegularPages }}<a href="{{ .RelPermalink }}">{{ .Title }}</a>{{ end }}{{ end }}</nav>`), 0o644)
	_ = os.WriteFile(filepath.Join(src, "layouts", "_default", "single.html"), []byte(`<html><head><title>{{ .Title }} - {{ .Site.Title }}</title></head><body>{{ partial "toc.html" . }}<main><h1>{{ .Title }}</h1>{{ .Content }}</main></body></html>`), 0o644)
	_ = os.WriteFile(filepath.Join(src, "layouts", "_default", "list.html"), []byte(`<html><body><h1>{{ .Title }}</h1>{{ range .RegularPages }}<a href="{{ .RelPermalink }}">{{ .Title }}</a>{{ end }}</body></html>`), 0o644)
	_ = os.WriteFile(filepath.Join(src, "layouts", "index.html"), []byte(`<html><body>{{ range .Site.RegularPages }}<a href="{{ .RelPermalink }}">{{ .Title }}</a>{{ end }}</body></html>`), 0o644)
	_ = os.WriteFile(filepath.Join(src, "content", "books", "guide", "_index.md"), []byte("---\ntitle: Guide\n---\n"), 0o644)

	for i := 1; i <= 4; i++ {
		p := filepath.Join(src, "content", "books", "guide", fmt.Sprintf("ch%d.md", i))
		_ = os.WriteFile(p, []byte(fmt.Sprintf("---\ntitle: Chapter %d\nweight: %d\ndate: 2026-01-0%dT10:00:00Z\n---\nBody %d\n", i, i, i, i)), 0o644)
	}

	eng := NewIncrementalEngine(Options{SourceDir: src, OutputDir: incOut, Logf: func(string, ...any) {}})
	if _, err := eng.FullBuild(); err != nil {
		t.Fatalf("FullBuild: %v", err)
	}
	ch2 := filepath.Join(src, "content", "books", "guide", "ch2.md")
	_ = os.WriteFile(ch2, []byte("---\ntitle: Chapter 2 Revised\nweight: 2\ndate: 2026-01-02T10:00:00Z\n---\nUpdated Body 2\n"), 0o644)
	res, err := eng.Rebuild([]string{ch2})
	if err != nil || res.Mode != "incremental" {
		t.Fatalf("expected incremental rebuild, got mode=%s reason=%s err=%v", res.Mode, res.Reason, err)
	}
	if _, err := BuildSite(Options{SourceDir: src, OutputDir: cleanOut, Logf: func(string, ...any) {}}); err != nil {
		t.Fatalf("clean BuildSite: %v", err)
	}
	diff, err := snapshot.CompareTrees(incOut, cleanOut, nil)
	if err != nil {
		t.Fatalf("CompareTrees: %v", err)
	}
	if !diff.Empty() {
		t.Fatalf("sibling nav incremental output differs from clean build:\n  OnlyInA=%v\n  OnlyInB=%v\n  Different=%v", diff.OnlyInA, diff.OnlyInB, diff.Different)
	}
}

// TestIncrementalEngine_SitePagesDepReRendered verifies that leaf templates
// reading site.RegularPages (e.g. a recent-posts sidebar) stay byte-identical
// when a page's title changes (either via incremental re-render or full fallback).
func TestIncrementalEngine_SitePagesDepReRendered(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "site")
	incOut := filepath.Join(root, "inc")
	cleanOut := filepath.Join(root, "clean")
	_ = os.MkdirAll(filepath.Join(src, "content", "posts"), 0o755)
	_ = os.MkdirAll(filepath.Join(src, "layouts", "_default"), 0o755)

	_ = os.WriteFile(filepath.Join(src, "huan.yaml"), []byte("title: SidebarSite\nbaseURL: https://side.example.com/\n"), 0o644)
	_ = os.WriteFile(filepath.Join(src, "layouts", "_default", "single.html"), []byte(`<html><body><h1>{{ .Title }}</h1><aside>{{ with .Site }}{{ range .RegularPages }}<span>{{ .Title }}</span>{{ end }}{{ end }}</aside>{{ .Content }}</body></html>`), 0o644)
	_ = os.WriteFile(filepath.Join(src, "layouts", "_default", "list.html"), []byte(`<html><body>{{ .Title }}</body></html>`), 0o644)
	_ = os.WriteFile(filepath.Join(src, "layouts", "index.html"), []byte(`<html><body>{{ .Site.Title }}</body></html>`), 0o644)
	for i := 1; i <= 3; i++ {
		_ = os.WriteFile(filepath.Join(src, "content", "posts", fmt.Sprintf("p%d.md", i)),
			[]byte(fmt.Sprintf("---\ntitle: Post %d\ndate: 2026-01-0%dT10:00:00Z\n---\nBody %d\n", i, i, i)), 0o644)
	}

	eng := NewIncrementalEngine(Options{SourceDir: src, OutputDir: incOut, Logf: func(string, ...any) {}})
	if _, err := eng.FullBuild(); err != nil {
		t.Fatalf("FullBuild: %v", err)
	}
	p2 := filepath.Join(src, "content", "posts", "p2.md")
	_ = os.WriteFile(p2, []byte("---\ntitle: Post 2 Renamed\ndate: 2026-01-02T10:00:00Z\n---\nBody 2\n"), 0o644)
	if _, err := eng.Rebuild([]string{p2}); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	if _, err := BuildSite(Options{SourceDir: src, OutputDir: cleanOut, Logf: func(string, ...any) {}}); err != nil {
		t.Fatalf("clean BuildSite: %v", err)
	}
	diff, err := snapshot.CompareTrees(incOut, cleanOut, nil)
	if err != nil {
		t.Fatalf("CompareTrees: %v", err)
	}
	if !diff.Empty() {
		t.Fatalf("site-pages sidebar output differs:\n  OnlyInA=%v\n  OnlyInB=%v\n  Different=%v", diff.OnlyInA, diff.OnlyInB, diff.Different)
	}
}

type stubImageProcessorPlugin struct{}

func (stubImageProcessorPlugin) Name() string                              { return "stub-image-processor" }
func (stubImageProcessorPlugin) Process(outputDir, sourceDir string) error { return nil }

// TestIncrementalEngine_ImageProcessorDisabled verifies P0-2: when an
// image.ImageProcessor plugin is registered, IncrementalEngine fails closed
// with reason "image_processor" so callers run the full image pipeline.
func TestIncrementalEngine_ImageProcessorDisabled(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "site")
	out := filepath.Join(root, "out")
	_ = os.MkdirAll(filepath.Join(src, "content", "posts"), 0o755)
	_ = os.MkdirAll(filepath.Join(src, "layouts", "_default"), 0o755)
	_ = os.WriteFile(filepath.Join(src, "huan.yaml"), []byte("title: ImgSite\nbaseURL: https://img.example.com/\n"), 0o644)
	_ = os.WriteFile(filepath.Join(src, "layouts", "_default", "single.html"), []byte(`<html><body>{{ .Title }}</body></html>`), 0o644)
	_ = os.WriteFile(filepath.Join(src, "layouts", "index.html"), []byte(`<html><body>{{ .Site.Title }}</body></html>`), 0o644)
	p1 := filepath.Join(src, "content", "posts", "p1.md")
	_ = os.WriteFile(p1, []byte("---\ntitle: P1\ndate: 2026-01-01T10:00:00Z\n---\nHi\n"), 0o644)

	reg := plugin.NewRegistry()
	if err := reg.Register(stubImageProcessorPlugin{}); err != nil {
		t.Fatalf("register: %v", err)
	}
	eng := NewIncrementalEngine(Options{SourceDir: src, OutputDir: out, PluginRegistry: reg, Logf: func(string, ...any) {}})
	if _, err := eng.FullBuild(); err != nil {
		t.Fatalf("FullBuild: %v", err)
	}
	handled, res, err := eng.TryIncremental([]string{p1})
	if err != nil {
		t.Fatalf("TryIncremental err: %v", err)
	}
	if handled || res.Reason != "image_processor" {
		t.Fatalf("expected fail-closed image_processor, got handled=%v reason=%q", handled, res.Reason)
	}
}

// TestIncrementalEngine_MultiLanguageByteForByte verifies P1-4: Stage-2
// multi-language IncrementalEngine stays byte-for-byte identical to a clean
// BuildMultiSite across default-lang edits, sidecar .en.md edits, neutral-section
// edits, staticRoot overrides, shared static edits, and structural fallbacks.
func TestIncrementalEngine_MultiLanguageByteForByte(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "site")
	incOut := filepath.Join(root, "inc")
	cleanOut := filepath.Join(root, "clean")

	for _, dir := range []string{
		"content/posts",
		"content/neutral",
		"layouts/_default",
		"static/css",
		"static/en/css",
		"static/en/img",
	} {
		_ = os.MkdirAll(filepath.Join(src, filepath.FromSlash(dir)), 0o755)
	}

	_ = os.WriteFile(filepath.Join(src, "huan.yaml"), []byte(`title: 中文站
baseURL: https://multi.example.com/
defaultContentLanguage: zh-cn
paginate: 2
ai:
  contentAPI: true
  markdownMirror: true
languages:
  zh-cn:
    languageName: 中文
    weight: 1
    staticExclude:
      - en/
  en:
    languageName: English
    baseURL: /en
    title: English Site
    weight: 2
    staticRoot: en
    neutralSections:
      - neutral
`), 0o644)

	_ = os.WriteFile(filepath.Join(src, "layouts", "_default", "single.html"), []byte(`<html><head><title>{{ .Title }} | {{ .Site.Title }}</title></head><body><h1>{{ .Title }}</h1><div>{{ .Content }}</div></body></html>`), 0o644)
	_ = os.WriteFile(filepath.Join(src, "layouts", "_default", "list.html"), []byte(`<html><body><h1>{{ .Title }}</h1>{{ range .RegularPages }}<a href="{{ .RelPermalink }}">{{ .Title }}</a>{{ end }}</body></html>`), 0o644)
	_ = os.WriteFile(filepath.Join(src, "layouts", "index.html"), []byte(`<html><body><h1>{{ .Site.Title }}</h1>{{ range .Paginator.Pages }}<h2>{{ .Title }}</h2><p>{{ .Summary }}</p>{{ end }}</body></html>`), 0o644)

	_ = os.WriteFile(filepath.Join(src, "static", "css", "shared.css"), []byte("body{margin:0;}"), 0o644)
	_ = os.WriteFile(filepath.Join(src, "static", "css", "theme.css"), []byte("body{color:#111;}"), 0o644)
	_ = os.WriteFile(filepath.Join(src, "static", "en", "css", "theme.css"), []byte("body{color:#00e;}"), 0o644)
	_ = os.WriteFile(filepath.Join(src, "static", "en", "img", "en.txt"), []byte("en-only-v1"), 0o644)

	zhPost := filepath.Join(src, "content", "posts", "hello.md")
	enPost := filepath.Join(src, "content", "posts", "hello.en.md")
	neutralPost := filepath.Join(src, "content", "neutral", "note.md")
	_ = os.WriteFile(filepath.Join(src, "content", "neutral", "_index.en.md"), []byte("---\ntitle: Neutral EN\n---\n"), 0o644)
	_ = os.WriteFile(zhPost, []byte("---\ntitle: 你好世界\ndate: 2026-02-01T10:00:00Z\ntags:\n  - \"go\"\n---\n中文摘要\n\n<!--more-->\n\n中文正文 v1\n"), 0o644)
	_ = os.WriteFile(enPost, []byte("---\ntitle: Hello World\ndate: 2026-02-01T10:00:00Z\ntags:\n  - \"go\"\n---\nEN intro\n\n<!--more-->\n\nEN body v1\n"), 0o644)
	_ = os.WriteFile(neutralPost, []byte("---\ntitle: Shared Note\ndate: 2026-02-02T10:00:00Z\n---\nNeutral body v1\n"), 0o644)

	eng := NewIncrementalEngine(Options{SourceDir: src, OutputDir: incOut, ParallelLanguages: true, Logf: func(string, ...any) {}})
	if _, err := eng.FullBuild(); err != nil {
		t.Fatalf("FullBuild: %v", err)
	}

	verify := func(step string) {
		t.Helper()
		_ = os.RemoveAll(cleanOut)
		if _, err := BuildMultiSite(Options{SourceDir: src, OutputDir: cleanOut, Logf: func(string, ...any) {}}); err != nil {
			t.Fatalf("%s clean BuildMultiSite: %v", step, err)
		}
		diff, err := snapshot.CompareTrees(incOut, cleanOut, nil)
		if err != nil {
			t.Fatalf("%s CompareTrees: %v", step, err)
		}
		if !diff.Empty() {
			t.Fatalf("%s NOT byte-identical to clean BuildMultiSite:\n  OnlyInA=%v\n  OnlyInB=%v\n  Different=%v", step, diff.OnlyInA, diff.OnlyInB, diff.Different)
		}
	}
	verify("initial-parallel-full")

	// 1. Default-language title + body edit (touches only zh-cn).
	_ = os.WriteFile(zhPost, []byte("---\ntitle: 你好世界 v2\ndate: 2026-02-01T10:00:00Z\ntags:\n  - \"go\"\n---\n中文摘要 v2\n\n<!--more-->\n\n中文正文 v2\n"), 0o644)
	res, err := eng.Rebuild([]string{zhPost})
	if err != nil || res.Mode != "incremental" {
		t.Fatalf("zh edit: mode=%s reason=%s err=%v", res.Mode, res.Reason, err)
	}
	verify("zh-edit")

	// 2. Sidecar .en.md edit (touches only en).
	_ = os.WriteFile(enPost, []byte("---\ntitle: Hello World v2\ndate: 2026-02-01T10:00:00Z\ntags:\n  - \"go\"\n---\nEN intro v2\n\n<!--more-->\n\nEN body v2\n"), 0o644)
	res, err = eng.Rebuild([]string{enPost})
	if err != nil || res.Mode != "incremental" {
		t.Fatalf("en edit: mode=%s reason=%s err=%v", res.Mode, res.Reason, err)
	}
	verify("en-edit")

	// 3. Neutral-section edit (updates BOTH zh-cn and en).
	_ = os.WriteFile(neutralPost, []byte("---\ntitle: Shared Note v2\ndate: 2026-02-02T10:00:00Z\n---\nNeutral body v2\n"), 0o644)
	res, err = eng.Rebuild([]string{neutralPost})
	if err != nil || res.Mode != "incremental" {
		t.Fatalf("neutral edit: mode=%s reason=%s err=%v", res.Mode, res.Reason, err)
	}
	verify("neutral-edit")

	// 4. Shared static edit (updates both zh-cn and en).
	sharedCSS := filepath.Join(src, "static", "css", "shared.css")
	_ = os.WriteFile(sharedCSS, []byte("body{margin:4px;}"), 0o644)
	res, err = eng.Rebuild([]string{sharedCSS})
	if err != nil || res.Mode != "incremental" {
		t.Fatalf("shared static edit: mode=%s reason=%s err=%v", res.Mode, res.Reason, err)
	}
	verify("shared-static-edit")

	// 5. Shadowed static edit: static/css/theme.css updates zh-cn ONLY, must NOT clobber en/css/theme.css!
	themeCSS := filepath.Join(src, "static", "css", "theme.css")
	_ = os.WriteFile(themeCSS, []byte("body{color:#222;}"), 0o644)
	res, err = eng.Rebuild([]string{themeCSS})
	if err != nil || res.Mode != "incremental" {
		t.Fatalf("shadowed static edit: mode=%s reason=%s err=%v", res.Mode, res.Reason, err)
	}
	verify("shadowed-static-edit")

	// 6. Language staticRoot file edit: static/en/img/en.txt -> en/img/en.txt ONLY!
	enImg := filepath.Join(src, "static", "en", "img", "en.txt")
	_ = os.WriteFile(enImg, []byte("en-only-v2"), 0o644)
	res, err = eng.Rebuild([]string{enImg})
	if err != nil || res.Mode != "incremental" {
		t.Fatalf("staticRoot edit: mode=%s reason=%s err=%v", res.Mode, res.Reason, err)
	}
	verify("staticroot-edit")

	// 7. Structural edit (tags changed on enPost) -> clean fail-closed fallback to full.
	_ = os.WriteFile(enPost, []byte("---\ntitle: Hello World v2\ndate: 2026-02-01T10:00:00Z\ntags:\n  - \"rust\"\n---\nEN intro v2\n\n<!--more-->\n\nEN body v2\n"), 0o644)
	res, err = eng.Rebuild([]string{enPost})
	if err != nil || res.Mode != "full" {
		t.Fatalf("structural tag edit should fallback to full: mode=%s reason=%s err=%v", res.Mode, res.Reason, err)
	}
	verify("multilang-structural-fallback")
}

func backdateTree(root string, age time.Duration) {
	past := time.Now().Add(-age)
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err == nil {
			_ = os.Chtimes(p, past, past)
		}
		return nil
	})
}

func TestStage3_PersistentCLIEqualsCleanFull(t *testing.T) {
	root := t.TempDir()
	src, out, cleanOut := filepath.Join(root, "site"), filepath.Join(root, "out"), filepath.Join(root, "clean")
	snapDir := snapshot.Dir(src, out)
	hdr := snapshot.Header{Format: snapshot.FormatVersion, Executable: "stage3-test"}
	for _, sub := range []string{"content/posts", "layouts/_default", "layouts", "static/css"} {
		_ = os.MkdirAll(filepath.Join(src, sub), 0o755)
	}
	_ = os.WriteFile(filepath.Join(src, "huan.yaml"), []byte("title: Stage3\nbaseURL: https://s3.example.com/\npaginate: 10\n"), 0o644)
	_ = os.WriteFile(filepath.Join(src, "static/css/app.css"), []byte("body{color:black}"), 0o644)
	_ = os.WriteFile(filepath.Join(src, "layouts/_default/single.html"), []byte(`<html><body><h1>{{ .Title }}</h1>{{ .Content }}</body></html>`), 0o644)
	_ = os.WriteFile(filepath.Join(src, "layouts/_default/list.html"), []byte(`<html><body>{{ range .Pages }}{{ .Title }}{{ end }}</body></html>`), 0o644)
	_ = os.WriteFile(filepath.Join(src, "layouts/index.html"), []byte(`<html><body>{{ range .Paginator.Pages }}{{ .Title }}:{{ .Summary }}{{ end }}</body></html>`), 0o644)
	post := filepath.Join(src, "content/posts/p1.md")
	_ = os.WriteFile(post, []byte("---\ntitle: P1\ndate: 2026-01-01T10:00:00Z\n---\nSummary\n\n<!--more-->\n\nBody v1\n"), 0o644)
	backdateTree(src, 10*time.Second)

	baseOpts := Options{SourceDir: src, OutputDir: out, Logf: func(string, ...any) {}, PersistentSnapDir: snapDir, PersistentHeader: &hdr}
	if _, err := BuildSite(baseOpts); err != nil {
		t.Fatalf("initial BuildSite: %v", err)
	}
	verify := func(stage string) {
		t.Helper()
		_ = os.RemoveAll(cleanOut)
		if _, err := BuildSite(Options{SourceDir: src, OutputDir: cleanOut, Logf: func(string, ...any) {}}); err != nil {
			t.Fatalf("%s clean build: %v", stage, err)
		}
		diff, err := snapshot.CompareTrees(out, cleanOut, nil)
		if err != nil || !diff.Empty() {
			t.Fatalf("%s diff: err=%v onlyA=%v onlyB=%v diff=%v", stage, err, diff.OnlyInA, diff.OnlyInB, diff.Different)
		}
	}

	// 1. No-op build -> stage3-noop.
	handled, res, err := TryPersistentIncremental(baseOpts, snapDir, hdr)
	if !handled || err != nil || res.Mode != "stage3-noop" {
		t.Fatalf("noop: handled=%v mode=%s reason=%s err=%v", handled, res.Mode, res.Reason, err)
	}
	verify("noop")

	// 2. Body-only edit -> stage3 incremental.
	_ = os.WriteFile(post, []byte("---\ntitle: P1\ndate: 2026-01-01T10:00:00Z\n---\nSummary\n\n<!--more-->\n\nBody v2 changed\n"), 0o644)
	handled, res, err = TryPersistentIncremental(baseOpts, snapDir, hdr)
	if !handled || err != nil || res.Mode != "stage3" || len(res.WrittenFiles) == 0 {
		t.Fatalf("body edit: handled=%v mode=%s reason=%s written=%v err=%v", handled, res.Mode, res.Reason, res.WrittenFiles, err)
	}
	verify("body-edit")

	// 3. Static edit -> stage3 incremental.
	_ = os.WriteFile(filepath.Join(src, "static/css/app.css"), []byte("body{color:blue}"), 0o644)
	handled, res, err = TryPersistentIncremental(baseOpts, snapDir, hdr)
	if !handled || err != nil || res.Mode != "stage3" || len(res.WrittenFiles) == 0 {
		t.Fatalf("static edit: handled=%v mode=%s reason=%s written=%v err=%v", handled, res.Mode, res.Reason, res.WrittenFiles, err)
	}
	verify("static-edit")

	// 4. Title edit -> fail-closed fallback (handled=false).
	_ = os.WriteFile(post, []byte("---\ntitle: P1 Renamed\ndate: 2026-01-01T10:00:00Z\n---\nSummary\n\n<!--more-->\n\nBody v2 changed\n"), 0o644)
	handled, res, err = TryPersistentIncremental(baseOpts, snapDir, hdr)
	if handled || err != nil || res.Reason != "metadata_changed" {
		t.Fatalf("title edit should fail-closed: handled=%v reason=%s err=%v", handled, res.Reason, err)
	}
}

func BenchmarkStage3_PersistentCLIIncremental_BodyEdit(b *testing.B) {
	src, out, targetPath := buildLargeBenchSite(b, 2500)
	backdateTree(src, 10*time.Second)
	snapDir := snapshot.Dir(src, out)
	hdr := snapshot.Header{Format: snapshot.FormatVersion, Executable: "bench"}
	opts := Options{SourceDir: src, OutputDir: out, Logf: func(string, ...any) {}, PersistentSnapDir: snapDir, PersistentHeader: &hdr}
	if _, err := BuildSite(opts); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		updated := fmt.Sprintf("---\ntitle: \"Article 1250 现实建构与系统架构\"\ndate: 2023-09-19T10:00:00Z\ntags:\n  - \"systems\"\n  - \"设计\"\n---\n这是第 1250 篇文章的正文开头，用于测试静态站点生成器的增量重建吞吐量与摘要边界。\n\n<!--more-->\n\n## 第二节：深入分析（修订 %d）\n\n修订内容 iteration=%d。\n", i, i)
		if err := os.WriteFile(targetPath, []byte(updated), 0o644); err != nil {
			b.Fatal(err)
		}
		handled, _, err := TryPersistentIncremental(Options{SourceDir: src, OutputDir: out, Logf: func(string, ...any) {}}, snapDir, hdr)
		if !handled || err != nil {
			b.Fatalf("stage3 failed: handled=%v err=%v", handled, err)
		}
	}
}

func BenchmarkStage3_PersistentCLIIncremental_NoOp(b *testing.B) {
	src, out, _ := buildLargeBenchSite(b, 2500)
	backdateTree(src, 10*time.Second)
	snapDir := snapshot.Dir(src, out)
	hdr := snapshot.Header{Format: snapshot.FormatVersion, Executable: "bench"}
	if _, err := BuildSite(Options{SourceDir: src, OutputDir: out, Logf: func(string, ...any) {}, PersistentSnapDir: snapDir, PersistentHeader: &hdr}); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		handled, _, err := TryPersistentIncremental(Options{SourceDir: src, OutputDir: out, Logf: func(string, ...any) {}}, snapDir, hdr)
		if !handled || err != nil {
			b.Fatalf("stage3 noop failed: handled=%v err=%v", handled, err)
		}
	}
}

func BenchmarkStage3_PersistentCLIIncremental_StaticEdit(b *testing.B) {
	src, out, _ := buildLargeBenchSite(b, 2500)
	backdateTree(src, 10*time.Second)
	snapDir := snapshot.Dir(src, out)
	hdr := snapshot.Header{Format: snapshot.FormatVersion, Executable: "bench"}
	if _, err := BuildSite(Options{SourceDir: src, OutputDir: out, Logf: func(string, ...any) {}, PersistentSnapDir: snapDir, PersistentHeader: &hdr}); err != nil {
		b.Fatal(err)
	}
	cssPath := filepath.Join(src, "static", "css", "main.css")
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := os.WriteFile(cssPath, []byte(fmt.Sprintf("body{margin:%dpx;}\n", i%50)), 0o644); err != nil {
			b.Fatal(err)
		}
		handled, _, err := TryPersistentIncremental(Options{SourceDir: src, OutputDir: out, Logf: func(string, ...any) {}}, snapDir, hdr)
		if !handled || err != nil {
			b.Fatalf("stage3 static failed: handled=%v err=%v", handled, err)
		}
	}
}
