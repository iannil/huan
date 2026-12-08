package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/iannil/huan/internal/daemon/cache"
	"github.com/iannil/huan/internal/daemon/eventbus"
)

func writeJITBuilderSite(t *testing.T) string {
	t.Helper()
	tmpDir := t.TempDir()
	mustWrite := func(rel, content string) {
		full := filepath.Join(tmpDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("huan.yaml", "baseURL: \"https://example.com/\"\ntitle: \"JIT Builder Test\"\npublishDir: \"docs\"\n")
	mustWrite("content/posts/hello.md", "---\ntitle: \"Hello World\"\ndate: \"2026-01-01\"\n---\nHello body.\n")
	mustWrite("content/posts/draft-page.md", "---\ntitle: \"Draft\"\ndate: \"2026-01-02\"\ndraft: true\n---\nDraft Content.\n")
	mustWrite("layouts/_default/single.html", "<html><body><h1>{{ .Title }}</h1>{{ .Content }}</body></html>")
	mustWrite("layouts/_default/list.html", "<html><body>{{ range .Pages }}<a href=\"{{ .RelPermalink }}\">{{ .Title }}</a>{{ end }}</body></html>")
	return tmpDir
}

func TestRenderPageJIT_RendersBuiltPage(t *testing.T) {
	tmpDir := writeJITBuilderSite(t)
	outDir := t.TempDir()
	bus := eventbus.NewChannelBus()
	defer bus.Close()

	builder := NewBuilder(BuilderOptions{
		SourceDir: tmpDir, OutputDir: outDir, Bus: bus,
		JITCache: cache.NewJITCache(100, 5*time.Minute), Metrics: NewMetricsCollector(),
		BuildDrafts: false, Logf: t.Logf,
	})
	if err := builder.FullBuild(context.Background()); err != nil {
		t.Fatalf("FullBuild: %v", err)
	}
	html, err := builder.RenderPageJIT(context.Background(), "/posts/hello/")
	if err != nil {
		t.Fatalf("RenderPageJIT published page: %v", err)
	}
	if !strings.Contains(html, "Hello World") || !strings.Contains(html, "Hello body") {
		t.Errorf("unexpected JIT html:\n%s", html)
	}
}

func TestRenderPageJIT_RendersDraftPage(t *testing.T) {
	tmpDir := writeJITBuilderSite(t)
	outDir := t.TempDir()
	bus := eventbus.NewChannelBus()
	defer bus.Close()

	builder := NewBuilder(BuilderOptions{
		SourceDir: tmpDir, OutputDir: outDir, Bus: bus,
		JITCache: cache.NewJITCache(100, 5*time.Minute), Metrics: NewMetricsCollector(),
		BuildDrafts: true, Logf: t.Logf,
	})
	if err := builder.FullBuild(context.Background()); err != nil {
		t.Fatalf("FullBuild: %v", err)
	}
	html, err := builder.RenderPageJIT(context.Background(), "/posts/draft-page/")
	if err != nil {
		t.Fatalf("RenderPageJIT draft page: %v", err)
	}
	if !strings.Contains(html, "Draft Content") {
		t.Errorf("draft render missing content; got:\n%s", html)
	}
}

func TestRenderPageJIT_NotFound(t *testing.T) {
	tmpDir := writeJITBuilderSite(t)
	outDir := t.TempDir()
	bus := eventbus.NewChannelBus()
	defer bus.Close()

	builder := NewBuilder(BuilderOptions{
		SourceDir: tmpDir, OutputDir: outDir, Bus: bus,
		JITCache: cache.NewJITCache(100, 5*time.Minute), Logf: t.Logf,
	})
	if err := builder.FullBuild(context.Background()); err != nil {
		t.Fatalf("FullBuild: %v", err)
	}
	if _, err := builder.RenderPageJIT(context.Background(), "/nonexistent/"); err == nil {
		t.Fatal("expected error for nonexistent page")
	}
}
