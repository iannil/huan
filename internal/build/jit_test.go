package build

import (
	"strings"
	"testing"
)

func TestResolveSourceFromURL(t *testing.T) {
	cases := []struct {
		name string
		url  string
		want string
	}{
		{"home", "/", "_index.md"},
		{"section", "/posts/", "posts/_index.md"},
		{"simple page", "/posts/hello/", "posts/hello.md"},
		{"nested page", "/posts/2026/new-year/", "posts/2026/new-year.md"},
		{"deep page", "/books/v1/ch1/", "books/v1/ch1.md"},
		{"explicit _index", "/posts/_index/", "posts/_index.md"},
		{"no trailing slash", "/posts/hello", "posts/hello.md"},
		{"leading+trailing slash stripped", "/posts/hello/", "posts/hello.md"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ResolveSourceFromURL(tc.url); got != tc.want {
				t.Errorf("ResolveSourceFromURL(%q) = %q, want %q", tc.url, got, tc.want)
			}
		})
	}
}

func TestIncrementalEngine_RenderPageJIT(t *testing.T) {
	tmpDir := writeJITTestSite(t)
	outDir := t.TempDir()
	eng := NewIncrementalEngine(Options{SourceDir: tmpDir, OutputDir: outDir, IncludeDrafts: false, Logf: t.Logf})
	if _, err := eng.FullBuild(); err != nil {
		t.Fatalf("FullBuild: %v", err)
	}
	html, err := eng.RenderPageJIT("/posts/hello/")
	if err != nil {
		t.Fatalf("RenderPageJIT: %v", err)
	}
	if !strings.Contains(html, "Hello World") || !strings.Contains(html, "Hello body") {
		t.Errorf("rendered HTML missing content; got:\n%s", html)
	}
	if _, err := eng.RenderPageJIT("/nonexistent/"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("expected not found error, got %v", err)
	}
	if _, err := eng.RenderPageJIT("/posts/draft-page/"); err == nil {
		t.Errorf("expected draft page to be rejected when IncludeDrafts=false")
	}

	// With IncludeDrafts=true, draft page renders cleanly.
	engDraft := NewIncrementalEngine(Options{SourceDir: tmpDir, OutputDir: t.TempDir(), IncludeDrafts: true, Logf: t.Logf})
	if _, err := engDraft.FullBuild(); err != nil {
		t.Fatalf("FullBuild drafts: %v", err)
	}
	dhtml, err := engDraft.RenderPageJIT("/posts/draft-page/")
	if err != nil || !strings.Contains(dhtml, "Draft Content") {
		t.Fatalf("draft JIT failed: err=%v html=%q", err, dhtml)
	}
}

func writeJITTestSite(t *testing.T) string {
	t.Helper()
	tmpDir := t.TempDir()
	writeFile(t, tmpDir, "huan.yaml", "baseURL: \"https://example.com/\"\ntitle: \"JIT Test\"\npublishDir: \"docs\"\n")
	writeFile(t, tmpDir, "content/posts/hello.md", "---\ntitle: \"Hello World\"\ndate: \"2026-01-01\"\n---\nHello body.\n")
	writeFile(t, tmpDir, "content/posts/draft-page.md", "---\ntitle: \"Draft\"\ndate: \"2026-01-02\"\ndraft: true\n---\nDraft Content.\n")
	writeFile(t, tmpDir, "layouts/_default/single.html", "<html><body><h1>{{ .Title }}</h1>{{ .Content }}</body></html>")
	writeFile(t, tmpDir, "layouts/_default/list.html", "<html><body>{{ range .Pages }}<a href=\"{{ .RelPermalink }}\">{{ .Title }}</a>{{ end }}</body></html>")
	return tmpDir
}
