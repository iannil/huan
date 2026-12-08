package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iannil/huan/internal/build"
	"github.com/iannil/huan/internal/content"
	"github.com/iannil/huan/internal/daemon/cache"
	"github.com/iannil/huan/internal/daemon/dag"
	"github.com/iannil/huan/internal/daemon/eventbus"
)

// Regression for G2a: DAG.OrderByDependency terminates cleanly on duplicate known paths.
func TestRegression_G2a_DAGOrderByDependencyHandlesDuplicates(t *testing.T) {
	dg := dag.NewDependencyGraph()
	dg.BuildFromSite(&content.Site{
		Pages: []*content.Page{
			{Kind: "page", Section: "posts", URL: "/posts/a/", RelPath: "posts/a.md"},
		},
	})

	done := make(chan []string, 1)
	go func() {
		done <- dg.OrderByDependency([]string{"/posts/a/", "/posts/a/"})
	}()

	select {
	case res := <-done:
		if len(res) != 1 || res[0] != "/posts/a/" {
			t.Fatalf("unexpected deduped result: %v", res)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatalf("OrderByDependency hung on duplicate known path")
	}
}

// Regression for B1b: QueueBuild executes the newest queued buildFn instead of re-running the stale closure.
func TestRegression_B1b_DaemonQueueBuildRunsLatestClosure(t *testing.T) {
	b := NewBuilder(BuilderOptions{Bus: eventbus.NewChannelBus(), Logf: t.Logf})
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var firstCalls, secondCalls atomic.Int32

	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = b.QueueBuild(context.Background(), func() error {
			firstCalls.Add(1)
			close(firstStarted)
			<-releaseFirst
			return nil
		})
	}()
	<-firstStarted

	_ = b.QueueBuild(context.Background(), func() error {
		secondCalls.Add(1)
		return nil
	})
	close(releaseFirst)
	<-done

	if firstCalls.Load() != 1 || secondCalls.Load() != 1 {
		t.Fatalf("expected firstCalls=1 secondCalls=1, got first=%d second=%d", firstCalls.Load(), secondCalls.Load())
	}
}

// Regression for B2a: TriggerRebuild payload triggers an actual rebuild updating output.
func TestRegression_B2a_DaemonTriggerRebuildUpdatesOutput(t *testing.T) {
	src := t.TempDir()
	out := t.TempDir()
	_ = os.MkdirAll(filepath.Join(src, "content", "posts"), 0o755)
	_ = os.MkdirAll(filepath.Join(src, "layouts", "_default"), 0o755)
	_ = os.WriteFile(filepath.Join(src, "huan.yaml"), []byte("title: T\nbaseURL: http://example.com/\n"), 0o644)
	_ = os.WriteFile(filepath.Join(src, "layouts", "_default", "single.html"), []byte("POST:{{ .Title }}"), 0o644)
	_ = os.WriteFile(filepath.Join(src, "layouts", "_default", "list.html"), []byte("LIST"), 0o644)
	_ = os.WriteFile(filepath.Join(src, "layouts", "index.html"), []byte("HOME"), 0o644)
	_ = os.WriteFile(filepath.Join(src, "content", "posts", "a.md"), []byte("---\ntitle: OldTitle\n---\nbody\n"), 0o644)

	b := NewBuilder(BuilderOptions{
		SourceDir:     src,
		OutputDir:     out,
		Bus:           eventbus.NewChannelBus(),
		DAG:           dag.NewDependencyGraph(),
		JITCache:      cache.NewJITCache(10, time.Minute),
		PipelineCache: build.NewPipelineCache(),
		Logf:          t.Logf,
	})
	if err := b.FullBuild(context.Background()); err != nil {
		t.Fatalf("FullBuild: %v", err)
	}

	_ = os.WriteFile(filepath.Join(src, "content", "posts", "a.md"), []byte("---\ntitle: NewTitle\n---\nbody\n"), 0o644)
	if err := b.HandleContentChanged(context.Background(), eventbus.Event{
		Type:    eventbus.EventContentChanged,
		Payload: map[string]interface{}{"trigger": "admin"},
	}); err != nil {
		t.Fatalf("HandleContentChanged: %v", err)
	}

	data, err := os.ReadFile(filepath.Join(out, "posts", "a", "index.html"))
	if err != nil || !strings.Contains(string(data), "NewTitle") {
		t.Fatalf("TriggerRebuild failed to update output: err=%v data=%q", err, string(data))
	}
}

// Regression for G3e: RenderPageJIT refuses to serve unpublished drafts when BuildDrafts == false.
func TestRegression_G3e_DaemonJITBlocksDraftWhenBuildDraftsFalse(t *testing.T) {
	src := t.TempDir()
	out := t.TempDir()
	_ = os.MkdirAll(filepath.Join(src, "content", "posts"), 0o755)
	_ = os.MkdirAll(filepath.Join(src, "layouts", "_default"), 0o755)
	_ = os.WriteFile(filepath.Join(src, "huan.yaml"), []byte("title: T\nbaseURL: http://example.com/\n"), 0o644)
	_ = os.WriteFile(filepath.Join(src, "layouts", "_default", "single.html"), []byte("DRAFT:{{ .Title }}"), 0o644)
	_ = os.WriteFile(filepath.Join(src, "layouts", "_default", "list.html"), []byte("LIST"), 0o644)
	_ = os.WriteFile(filepath.Join(src, "layouts", "index.html"), []byte("HOME"), 0o644)
	_ = os.WriteFile(filepath.Join(src, "content", "posts", "secret.md"), []byte("---\ntitle: TopSecret\ndraft: true\n---\nclassified\n"), 0o644)

	b := NewBuilder(BuilderOptions{
		SourceDir:     src,
		OutputDir:     out,
		Bus:           eventbus.NewChannelBus(),
		DAG:           dag.NewDependencyGraph(),
		JITCache:      cache.NewJITCache(10, time.Minute),
		PipelineCache: build.NewPipelineCache(),
		BuildDrafts:   false,
		Logf:          t.Logf,
	})
	if err := b.FullBuild(context.Background()); err != nil {
		t.Fatalf("FullBuild: %v", err)
	}
	html, err := b.RenderPageJIT(context.Background(), "/posts/secret/")
	if err == nil || strings.Contains(html, "TopSecret") {
		t.Fatalf("RenderPageJIT served unpublished draft despite BuildDrafts=false: err=%v html=%q", err, html)
	}
}
