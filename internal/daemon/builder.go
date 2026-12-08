package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/iannil/huan/internal/build"
	"github.com/iannil/huan/internal/content"
	"github.com/iannil/huan/internal/daemon/cache"
	"github.com/iannil/huan/internal/daemon/contentindex"
	"github.com/iannil/huan/internal/daemon/dag"
	"github.com/iannil/huan/internal/daemon/eventbus"
	"github.com/iannil/huan/internal/plugin"
	"github.com/iannil/huan/internal/theme"
)

// BuilderOptions configures the daemon Builder.
type BuilderOptions struct {
	SourceDir      string
	OutputDir      string
	Bus            eventbus.EventBus
	DAG            *dag.DependencyGraph
	JITCache       *cache.JITCache
	Metrics        *MetricsCollector
	BuildDrafts    bool
	Logf           func(format string, args ...any)
	OnAfterBuild   func(*build.Result) error
	PipelineCache  *build.PipelineCache
	ContentIndex   *contentindex.ContentIndex
	ThemeManager   *theme.Manager
	PluginRegistry *plugin.Registry
}

// Builder manages full builds, incremental rebuilds, and JIT rendering.
type Builder struct {
	opts         BuilderOptions
	queueMu      sync.Mutex
	busy         bool
	pendingFn    func() error
	renderPageFn build.RenderPageFunc
	themeManager *theme.Manager
	engine       *build.IncrementalEngine
}

// NewBuilder creates a Builder.
func NewBuilder(opts BuilderOptions) *Builder {
	return &Builder{
		opts:         opts,
		themeManager: opts.ThemeManager,
		engine:       build.NewIncrementalEngine(build.Options{SourceDir: opts.SourceDir, OutputDir: opts.OutputDir, IncludeDrafts: opts.BuildDrafts}),
	}
}

func (b *Builder) baseBuildOpts() build.Options {
	return build.Options{
		SourceDir: b.opts.SourceDir, OutputDir: b.opts.OutputDir,
		IncludeDrafts: b.opts.BuildDrafts, Logf: b.opts.Logf,
		PipelineCache: b.opts.PipelineCache, ThemeManager: b.themeManager,
		PluginRegistry: b.opts.PluginRegistry,
	}
}

func (b *Builder) publish(ctx context.Context, et eventbus.EventType, payload any) {
	_ = b.opts.Bus.Publish(ctx, eventbus.Event{Type: et, Timestamp: time.Now(), Payload: payload})
}

func (b *Builder) reloadContentIndex() {
	if b.opts.ContentIndex != nil {
		if err := b.opts.ContentIndex.LoadFromDir(b.opts.OutputDir); err != nil {
			b.opts.Logf("builder: content index reload: %v", err)
		}
	}
}

func (b *Builder) finishIncremental(ctx context.Context, dur time.Duration, affectedURLs []string, reloadIdx bool) {
	if b.opts.Metrics != nil {
		b.opts.Metrics.RecordBuild(dur)
	}
	if b.opts.JITCache != nil {
		for _, u := range affectedURLs {
			b.opts.JITCache.Remove(u)
		}
	}
	if reloadIdx {
		b.reloadContentIndex()
	}
	b.publish(ctx, eventbus.EventBuildCompleted, map[string]any{"incremental": true, "pages": len(affectedURLs)})
}

// FullBuild runs a serialized full site build.
func (b *Builder) FullBuild(ctx context.Context) error {
	return b.QueueBuild(ctx, func() error { return b.executeFullBuild(ctx) })
}

func (b *Builder) executeFullBuild(ctx context.Context) error {
	b.publish(ctx, eventbus.EventBuildStarted, nil)
	_ = os.MkdirAll(b.opts.OutputDir, 0755)

	var renderPageFn build.RenderPageFunc
	opts := b.baseBuildOpts()
	opts.Engine = b.engine
	opts.AfterBuildSite = b.buildAndPersistDAG
	opts.AfterBuild = func(r *build.Result, fn build.RenderPageFunc) error {
		renderPageFn = fn
		if b.opts.OnAfterBuild != nil {
			return b.opts.OnAfterBuild(r)
		}
		return nil
	}

	start := time.Now()
	result, err := build.BuildSite(opts)
	if err != nil {
		b.engine.Reset()
		b.publish(ctx, eventbus.EventBuildFailed, err.Error())
		if b.opts.Metrics != nil {
			b.opts.Metrics.RecordBuildFailure()
		}
		return fmt.Errorf("full build: %w", err)
	}
	b.renderPageFn = renderPageFn
	if b.opts.Metrics != nil {
		b.opts.Metrics.RecordBuild(time.Since(start))
	}
	b.opts.Logf("builder: full build complete: %d pages, %d files, %d bytes",
		result.PagesRendered, result.FilesWritten, result.BytesWritten)
	if b.opts.JITCache != nil {
		b.opts.JITCache.Clear()
	}
	b.reloadContentIndex()
	b.publish(ctx, eventbus.EventBuildCompleted, result)
	return nil
}

// QueueBuild serializes builds, coalescing concurrent triggers to the latest pendingFn.
func (b *Builder) QueueBuild(ctx context.Context, buildFn func() error) error {
	b.queueMu.Lock()
	if b.busy {
		b.pendingFn = buildFn
		b.queueMu.Unlock()
		if b.opts.Logf != nil {
			b.opts.Logf("builder: build in progress, queuing pending rebuild")
		}
		return nil
	}
	b.busy = true
	b.queueMu.Unlock()

	cur := buildFn
	var lastErr error
	defer func() {
		b.queueMu.Lock()
		b.busy, b.pendingFn = false, nil
		b.queueMu.Unlock()
	}()
	for {
		if err := cur(); err != nil {
			lastErr = err
		}
		b.queueMu.Lock()
		next := b.pendingFn
		if next == nil {
			b.busy = false
			b.queueMu.Unlock()
			return lastErr
		}
		b.pendingFn = nil
		b.queueMu.Unlock()
		if b.opts.Logf != nil {
			b.opts.Logf("builder: pending rebuild detected, running latest queued build")
		}
		cur = next
	}
}

func (b *Builder) buildAndPersistDAG(site *content.Site) error {
	b.opts.DAG.BuildFromSite(site)
	dagPath := filepath.Join(b.opts.OutputDir, ".dag.json")
	if data, err := b.opts.DAG.Serialize(); err == nil {
		_ = os.WriteFile(dagPath, data, 0644)
		b.opts.Logf("builder: DAG persisted to %s (%d nodes)", dagPath, b.opts.DAG.NodeCount())
	}
	return nil
}

// HandleContentChanged dispatches a full or incremental build for content-changed events.
func (b *Builder) HandleContentChanged(ctx context.Context, event eventbus.Event) error {
	var changedFiles []string
	if payload, ok := event.Payload.(map[string]any); ok {
		changedFiles, _ = payload["changed_files"].([]string)
	}
	if b.opts.DAG.NodeCount() == 0 || len(changedFiles) == 0 {
		if b.opts.Logf != nil {
			b.opts.Logf("builder: full build triggered (dag=%d changed=%d)", b.opts.DAG.NodeCount(), len(changedFiles))
		}
		return b.FullBuild(ctx)
	}
	return b.QueueBuild(ctx, func() error { return b.IncrementalBuild(ctx, changedFiles) })
}

// IncrementalBuild rebuilds only affected pages, falling back to a full build when needed.
func (b *Builder) IncrementalBuild(ctx context.Context, changedFiles []string) error {
	if build.HasTemplateChanges(changedFiles, b.opts.SourceDir) {
		b.opts.Logf("builder: template/config change detected, doing full build")
		return b.executeFullBuild(ctx)
	}
	if b.engine != nil && len(changedFiles) > 0 {
		if handled, res, err := b.engine.TryIncremental(changedFiles); handled {
			if err != nil {
				b.opts.Logf("builder: stage-2 incremental render failed: %v", err)
				return fmt.Errorf("incremental build: %w", err)
			}
			b.opts.Logf("builder: stage-2 incremental build complete (%d files) in %v", len(res.WrittenFiles), res.Duration)
			reloadIdx := false
			for _, f := range res.WrittenFiles {
				if strings.HasPrefix(f, "api/") {
					reloadIdx = true
					break
				}
			}
			b.finishIncremental(ctx, res.Duration, res.AffectedURLs, reloadIdx)
			return nil
		}
	}
	if b.opts.PipelineCache == nil || b.opts.DAG.NodeCount() == 0 {
		b.opts.Logf("builder: no pipeline cache or empty DAG, doing full build")
		return b.executeFullBuild(ctx)
	}

	normalized := normalizeChangedFiles(changedFiles, b.opts.SourceDir)
	affected := b.opts.DAG.AffectedBy(normalized)
	if len(affected) == 0 {
		b.opts.Logf("builder: no pages affected by %d file changes", len(changedFiles))
		return nil
	}
	ordered := b.opts.DAG.OrderByDependency(affected)
	b.opts.Logf("builder: incremental build: %d pages affected by %d file changes", len(ordered), len(changedFiles))
	for _, cf := range normalized {
		b.opts.PipelineCache.ContentCache.Invalidate(cf)
	}

	start := time.Now()
	if err := build.IncrementalRender(b.baseBuildOpts(), b.opts.PipelineCache, ordered); err != nil {
		b.opts.Logf("builder: incremental render failed: %v", err)
		return fmt.Errorf("incremental build: %w", err)
	}
	dur := time.Since(start)
	b.opts.Logf("builder: incremental build complete in %v", dur)
	b.finishIncremental(ctx, dur, ordered, true)
	return nil
}

func normalizeChangedFiles(files []string, sourceDir string) []string {
	if len(files) == 0 {
		return files
	}
	out := make([]string, 0, len(files))
	for _, f := range files {
		out = append(out, normalizeOneChangedFile(f, sourceDir))
	}
	return out
}

func normalizeOneChangedFile(f, sourceDir string) string {
	if f == "" {
		return f
	}
	rel := filepath.ToSlash(f)
	if filepath.IsAbs(f) && sourceDir != "" {
		if r, err := filepath.Rel(sourceDir, f); err == nil && !strings.HasPrefix(r, "..") {
			rel = filepath.ToSlash(r)
		}
	}
	return strings.TrimPrefix(rel, "content/")
}

// TriggerRebuild publishes an admin-triggered content change event.
func (b *Builder) TriggerRebuild() {
	b.publish(context.Background(), eventbus.EventContentChanged, map[string]any{"trigger": "admin"})
}

// RenderPageJIT renders a single page on demand using cached pipeline state.
func (b *Builder) RenderPageJIT(ctx context.Context, pageURL string) (string, error) {
	pc := b.opts.PipelineCache
	if pc != nil && pc.ContentCache != nil && pc.Templates != nil && pc.MDRenderer != nil && !isListPage(pageURL) {
		if html, err := build.JITRenderFast(b.baseBuildOpts(), pc, pageURL); err == nil && html != "" {
			return html, nil
		} else if err != nil {
			b.opts.Logf("JIT fast path failed for %s: %v, falling back\n", pageURL, err)
		}
	}
	sourceRel, ok := resolveSourceFile(b.opts.DAG, pageURL)
	if !ok {
		return "", fmt.Errorf("JIT: cannot resolve source for %s", pageURL)
	}
	sourcePath := filepath.Join(b.opts.SourceDir, "content", sourceRel)
	if _, err := os.Stat(sourcePath); err != nil {
		return "", fmt.Errorf("JIT: source not found: %s", sourcePath)
	}
	html, err := build.RenderPageWithCache(b.baseBuildOpts(), pc, pageURL)
	if err != nil {
		return "", fmt.Errorf("JIT render %s: %w", pageURL, err)
	}
	return html, nil
}

func isListPage(pageURL string) bool {
	clean := strings.Trim(pageURL, "/")
	if clean == "" || strings.HasPrefix(clean, "tags/") || strings.HasPrefix(clean, "categories/") {
		return true
	}
	parts := strings.Split(clean, "/")
	return len(parts) == 1 && !strings.HasSuffix(parts[0], ".html")
}

func resolveSourceFile(dg *dag.DependencyGraph, pageURL string) (string, bool) {
	if dg != nil {
		if src, ok := dg.SourceFromPagePath(pageURL); ok {
			return src, true
		}
	}
	if src := build.ResolveSourceFromURL(pageURL); src != "" {
		return src, true
	}
	return "", false
}
