package build

import (
	"context"
	"fmt"
	"html/template"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/iannil/huan/internal/build/cache"
	"github.com/iannil/huan/internal/build/snapshot"
	"github.com/iannil/huan/internal/config"
	"github.com/iannil/huan/internal/content"
	"github.com/iannil/huan/internal/i18n"
	"github.com/iannil/huan/internal/markdown"
	"github.com/iannil/huan/internal/output"
	"github.com/iannil/huan/internal/plugin"
	"github.com/iannil/huan/internal/shortcode"
	tmpl "github.com/iannil/huan/internal/template"
	"github.com/iannil/huan/internal/theme"
)

// Hook is the capability interface for plugins that participate in BuildSite stages.
type Hook interface {
	plugin.Plugin
	OnContentLoaded(ctx context.Context, pages []*content.Page) ([]*content.Page, error)
	OnPageRendered(ctx context.Context, page *content.Page) error
	OnOutputWritten(ctx context.Context, outputDir string) error
}

// Options controls a single BuildSite invocation.
type Options struct {
	Timings                                                                        *Timings
	MarkdownCache                                                                  *MarkdownCache
	ParseCache                                                                     *content.ParseCache
	SourceDir, OutputDir, LiveReloadURL, BaseURLOverride, StaticRoot, snapshotLang string
	IncludeDrafts, IncludeFuture, IncludeExpired, InjectLiveReload                 bool
	CheckStaticParity, ParallelLanguages                                           bool
	MinifyOverride                                                                 *bool
	Logf                                                                           func(format string, args ...any)
	CfgOverride                                                                    *config.Config
	PageFilter                                                                     func(*content.Page) bool
	AvailableTranslations                                                          map[string]map[string]bool
	AfterBuild                                                                     func(*Result, RenderPageFunc) error
	AfterBuildSite                                                                 func(*content.Site) error
	PipelineCache                                                                  *PipelineCache
	PluginRegistry                                                                 *plugin.Registry
	ThemeManager                                                                   *theme.Manager
	StaticExclude                                                                  []string
	MaxWorkers                                                                     int
	Snapshot                                                                       *snapshot.Session
	Engine                                                                         *IncrementalEngine
}

// RenderPageFunc is the callback signature for single-page rendering.
type RenderPageFunc func(pg *content.Page) (string, error)

// Result reports what happened during the build.
type Result struct {
	PagesRendered, FilesWritten, Errors, MissingAssets, MissingStatic int
	BytesWritten                                                      int64
	Duration                                                          time.Duration
}

func (o *Options) logf() func(string, ...any) {
	if o.Logf == nil {
		return func(format string, args ...any) { fmt.Printf(format, args...) }
	}
	return o.Logf
}

// BuildSite renders the full site from SourceDir into OutputDir.
func BuildSite(opts Options) (*Result, error) { return buildSiteWithInputs(opts, nil) }

func buildSiteWithInputs(opts Options, inputs *buildInputs) (*Result, error) {
	p, err := runBuildPipeline(opts, inputs)
	if p == nil {
		return nil, err
	}
	return p.result, err
}

func runBuildPipeline(opts Options, inputs *buildInputs) (*pipeline, error) {
	start := time.Now()
	p := newPipeline(opts)
	p.inputs = inputs
	defer p.waitCleanup()

	if hooks := p.themeHooks(); hooks != nil {
		if err := opts.Timings.Measure(p.timingScope, "theme before render", func() error { return hooks.BeforeRender(context.Background()) }); err != nil {
			return nil, fmt.Errorf("theme before render: %w", err)
		}
	}
	for _, s := range []struct {
		name string
		fn   func() error
	}{
		{"load config", p.loadConfig},
		{"load content", p.loadContent},
		{"render markdown + tree", p.renderMarkdownAndTree},
		{"setup templates + writer", p.setupTemplatesAndWriter},
	} {
		if err := opts.Timings.Measure(p.timingScope, s.name, s.fn); err != nil {
			return nil, fmt.Errorf("%s: %w", s.name, err)
		}
	}

	p.measureVoid("contexts", p.buildContexts)
	p.measureVoid("pages render + write", p.renderPages)
	p.measureVoid("feeds + specials", p.renderFeedsAndSpecials)
	if err := opts.Timings.Measure(p.timingScope, "static + finalize", p.copyStaticAndFinalize); err != nil {
		return p, err
	}
	p.result.Duration = time.Since(start)

	if hooks := p.themeHooks(); hooks != nil {
		if err := opts.Timings.Measure(p.timingScope, "theme after render", func() error { return hooks.AfterRender(context.Background()) }); err != nil {
			p.logf("WARN: theme after render: %v\n", err)
		}
	}
	if opts.AfterBuild != nil {
		if err := opts.Timings.Measure(p.timingScope, "AfterBuild", func() error { return opts.AfterBuild(p.result, p.renderSinglePage) }); err != nil {
			return p, fmt.Errorf("AfterBuild callback: %w", err)
		}
	}
	if opts.AfterBuildSite != nil {
		if err := opts.Timings.Measure(p.timingScope, "AfterBuildSite", func() error { return opts.AfterBuildSite(p.site) }); err != nil {
			return p, fmt.Errorf("AfterBuildSite callback: %w", err)
		}
	}
	if opts.PipelineCache != nil {
		p.populateCache(opts.PipelineCache)
	}
	if opts.Engine != nil {
		opts.Engine.capturePipeline(p)
	}
	return p, nil
}

func (p *pipeline) themeHooks() theme.ThemeHooks {
	if p.themeManager != nil {
		if tp := p.themeManager.Active(); tp != nil {
			if hooks, ok := tp.(theme.ThemeHooks); ok {
				return hooks
			}
		}
	}
	return nil
}

// RenderPage renders a single page using a fresh pipeline without cleaning OutputDir.
func RenderPage(opts Options, pg *content.Page) (string, error) {
	p := newPipeline(opts)
	p.noClean = true
	defer p.waitCleanup()
	if err := p.prepareWithCache("RenderPage", nil); err != nil {
		return "", err
	}
	target := p.findPage(pg.RelPath)
	if target == nil {
		return "", fmt.Errorf("RenderPage: page not found: %s", pg.RelPath)
	}
	html, err := p.renderSinglePage(target)
	if err != nil {
		return "", fmt.Errorf("RenderPage: %w", err)
	}
	return html, nil
}

// RenderPageToBytes renders a single page and returns its HTML as bytes.
func RenderPageToBytes(opts Options, pg *content.Page) ([]byte, error) {
	html, err := RenderPage(opts, pg)
	if err != nil {
		return nil, err
	}
	return []byte(html), nil
}

// ResolveSourceFromURL derives the content-relative source file path from a page URL.
func ResolveSourceFromURL(pageURL string) string {
	u := strings.Trim(pageURL, "/")
	if u == "" {
		return "_index.md"
	}
	parts := strings.Split(u, "/")
	if len(parts) == 1 && parts[0] != "_index" {
		return parts[0] + "/_index.md"
	}
	return strings.Join(parts, "/") + ".md"
}

// RenderPageWithCache renders one page on demand using cached pipeline infrastructure.
func RenderPageWithCache(opts Options, pc *PipelineCache, pageURL string) (string, error) {
	p := newPipeline(opts)
	p.noClean = true
	defer p.waitCleanup()
	if err := p.prepareWithCache("RenderPageWithCache", pc); err != nil {
		return "", err
	}
	var target *content.Page
	for _, pg := range p.site.Pages {
		if pg.URL == pageURL {
			target = pg
			break
		}
	}
	if target == nil {
		return "", fmt.Errorf("RenderPageWithCache: page not found: %s", pageURL)
	}
	if !p.shouldRender(target) {
		return "", fmt.Errorf("RenderPageWithCache: page not publishable: %s", pageURL)
	}
	html, err := p.renderSinglePage(target)
	if err != nil {
		return "", fmt.Errorf("RenderPageWithCache render %s: %w", pageURL, err)
	}
	p.logf("  JIT render: %s\n", pageURL)
	return maybeInjectLiveReload(html, opts), nil
}

// JITRenderFast renders a single leaf page in O(1) using PipelineCache without reloading all content.
func JITRenderFast(opts Options, pc *PipelineCache, pageURL string) (string, error) {
	sourceRel := ResolveSourceFromURL(pageURL)
	if sourceRel == "" {
		return "", fmt.Errorf("JITRenderFast: cannot resolve source for %s", pageURL)
	}
	sourcePath := filepath.Join(opts.SourceDir, "content", sourceRel)
	fi, err := os.Stat(sourcePath)
	if err != nil {
		return "", fmt.Errorf("JITRenderFast: stat %s: %w", sourcePath, err)
	}
	fileMtime := fi.ModTime()
	pg, err := pc.ContentCache.GetOrLoad(sourceRel, func(string) (*content.Page, time.Time, error) {
		data, rerr := os.ReadFile(sourcePath)
		if rerr != nil {
			return nil, time.Time{}, rerr
		}
		page, perr := content.LoadPageFromFrontmatterData(data, sourceRel)
		if perr != nil {
			return nil, time.Time{}, perr
		}
		page.FilePath = sourcePath
		return page, fileMtime, nil
	})
	if err != nil {
		return "", fmt.Errorf("JITRenderFast: load %s: %w", sourceRel, err)
	}
	if !pagePublishable(pg, opts.IncludeDrafts, opts.IncludeFuture, opts.IncludeExpired, time.Now()) {
		return "", nil
	}
	if pg.RawContent != "" && pg.Content == "" {
		expanded, err := pc.SCRegistry.Expand(pg.RawContent, pg, nil)
		if err != nil {
			return "", fmt.Errorf("JITRenderFast: shortcode %s: %w", sourceRel, err)
		}
		htmlContent, err := pc.MDRenderer.Render(expanded)
		if err != nil {
			return "", fmt.Errorf("JITRenderFast: render %s: %w", sourceRel, err)
		}
		pg.Content, pg.Plain = template.HTML(htmlContent), StripHTMLTagsForSummary(htmlContent)
		pg.WordCount = CountWordsInPlain(pg.Plain)
	}
	ctx := pc.ContextCache.Get(pg)
	if ctx == nil {
		ctx = tmpl.NewContext(pg, &tmpl.SiteContext{Config: pc.SiteCfg}, pc.SiteCfg)
		pc.ContextCache.Set(pg, ctx)
	}
	tmplName := ResolveTemplateName(pc.Templates, pg)
	if tmplName == "" {
		return "", fmt.Errorf("JITRenderFast: no template for %s", sourceRel)
	}
	if pg.Kind == "section" || pg.Kind == "home" {
		return "", fmt.Errorf("JITRenderFast: list page %s not supported, use RenderPageWithCache", pageURL)
	}
	renderer := pc.Renderer
	if renderer == nil {
		renderer = tmpl.NewRenderer(pc.Templates, tmpl.FuncMapWithI18n(pc.SiteCfg.BaseURL, pc.I18nBundle))
	}
	out, err := renderer.Render(tmplName, ctx)
	if err != nil {
		return "", fmt.Errorf("JITRenderFast: render %s: %w", pageURL, err)
	}
	return maybeInjectLiveReload(out, opts), nil
}

// IncrementalRender re-renders only affectedURLs plus site-wide aggregates, reusing PipelineCache.
func IncrementalRender(opts Options, pc *PipelineCache, affectedURLs []string) error {
	if len(affectedURLs) == 0 {
		return nil
	}
	if pc != nil && opts.PipelineCache == nil {
		opts.PipelineCache = pc
	}
	p := newPipeline(opts)
	defer p.waitCleanup()
	if err := p.prepareWithCache("IncrementalRender", pc); err != nil {
		return err
	}
	affectedSet := make(map[string]bool, len(affectedURLs))
	for _, u := range affectedURLs {
		affectedSet[u] = true
	}
	renderedCount, errs := 0, 0
	for _, pg := range p.site.Pages {
		if !affectedSet[pg.URL] || !p.shouldRender(pg) {
			continue
		}
		html, err := p.renderSinglePage(pg)
		if err != nil || html == "" {
			if err != nil {
				p.logf("  WARN: incremental render %s: %v\n", pg.URL, err)
				errs++
			}
			continue
		}
		if err := p.writer.Write(output.URLToFilePath(pg.URL, ""), maybeInjectLiveReload(html, opts)); err != nil {
			p.logf("  WARN: incremental write %s: %v\n", pg.URL, err)
			errs++
			continue
		}
		renderedCount++
	}
	p.renderTaxonomyPages()
	p.renderPaginatedHome()
	p.renderSitemap()
	p.renderSearchIndex()
	p.renderAIOutputs()
	p.logf("  Incremental render: %d pages re-rendered (%d affected, %d errors)\n", renderedCount, len(affectedURLs), errs)
	return nil
}

// InjectLiveReload inserts the livereload <script> before </head>, </body>, or at the end.
func InjectLiveReload(html, wsURL string) string {
	host, port := hostFromURL(wsURL), portFromURL(wsURL)
	tag := `<script src="http://` + host + `:` + port + `/livereload.js?mindelay=10&v=2" data-livereload-port="` + port + `" data-livereload-host="` + host + `"></script>`
	for _, marker := range []string{"</head>", "</body>"} {
		if idx := strings.Index(html, marker); idx >= 0 {
			return html[:idx] + tag + html[idx:]
		}
	}
	return html + tag
}

func portFromURL(wsURL string) string {
	if u, err := url.Parse(wsURL); err == nil && u.Port() != "" {
		return u.Port()
	}
	return "1313"
}

func hostFromURL(wsURL string) string {
	if u, err := url.Parse(wsURL); err == nil && u.Hostname() != "" {
		return u.Hostname()
	}
	return "localhost"
}

func maybeInjectLiveReload(html string, opts Options) string {
	if opts.InjectLiveReload && opts.LiveReloadURL != "" {
		return InjectLiveReload(html, opts.LiveReloadURL)
	}
	return html
}

// PipelineCache holds reusable build rendering infrastructure across incremental builds.
type PipelineCache struct {
	Templates    *template.Template
	I18nBundle   *i18n.Bundle
	SCRegistry   *shortcode.Registry
	MDRenderer   *markdown.Renderer
	SiteCfg      *config.Config
	Writer       *output.Writer
	BuiltAt      time.Time
	ContentCache *cache.ContentCache
	ContextCache *cache.ContextCache
	Renderer     *tmpl.Renderer
}

// NewPipelineCache returns an initialized PipelineCache.
func NewPipelineCache() *PipelineCache {
	return &PipelineCache{BuiltAt: time.Now(), ContentCache: cache.NewContentCache(5000), ContextCache: cache.NewContextCache()}
}

// HasTemplateChanges reports whether any changed file under sourceDir invalidates templates/i18n/config.
func HasTemplateChanges(changedFiles []string, sourceDir string) bool {
	for _, f := range changedFiles {
		rel, err := filepath.Rel(sourceDir, f)
		if err != nil {
			continue
		}
		rel = filepath.ToSlash(rel)
		if !strings.HasPrefix(rel, "../") && (rel == "huan.yaml" || strings.HasPrefix(rel, "layouts/") || strings.HasPrefix(rel, "i18n/") || strings.HasPrefix(rel, "themes/")) {
			return true
		}
	}
	return false
}

// TimingEntry reports wall time for a stage.
type TimingEntry struct {
	Scope, Stage string
	Duration     time.Duration
	Failed       bool
}

// Timings collects one build's measurements safely across concurrent hooks.
type Timings struct {
	mu      sync.Mutex
	entries []TimingEntry
}

func NewTimings() *Timings { return &Timings{} }

func (c *Timings) Measure(scope, stage string, fn func() error) error {
	if c == nil {
		return fn()
	}
	start := time.Now()
	err := fn()
	c.Record(scope, stage, time.Since(start), err != nil)
	return err
}

func (c *Timings) Record(scope, stage string, d time.Duration, failed bool) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.entries = append(c.entries, TimingEntry{scope, stage, d, failed})
	c.mu.Unlock()
}

func (c *Timings) Entries() []TimingEntry {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]TimingEntry(nil), c.entries...)
}

func (c *Timings) Report(logf func(string, ...any)) {
	for _, e := range c.Entries() {
		suffix := ""
		if e.Failed {
			suffix = " failed"
		}
		logf("[timings] %s/%s %s%s\n", e.Scope, e.Stage, e.Duration, suffix)
	}
}

// BuildDirSwapper publishes complete builds while deleting the old output asynchronously.
type BuildDirSwapper struct {
	workers sync.WaitGroup
	cleanup func(string)
}

func (s *BuildDirSwapper) Swap(liveDir, nextDir string) error {
	s.Wait()
	return swapBuildDir(liveDir, nextDir, func(oldDir string) {
		cleanup := s.cleanup
		if cleanup == nil {
			cleanup = func(path string) { _ = os.RemoveAll(path) }
		}
		s.workers.Add(1)
		go func() { defer s.workers.Done(); cleanup(oldDir) }()
	})
}

func (s *BuildDirSwapper) Wait() { s.workers.Wait() }

// SwapBuildDir replaces liveDir with nextDir via rename and removes the old directory synchronously.
func SwapBuildDir(liveDir, nextDir string) error {
	return swapBuildDir(liveDir, nextDir, func(path string) { _ = os.RemoveAll(path) })
}

func swapBuildDir(liveDir, nextDir string, cleanup func(string)) error {
	liveDir, nextDir = filepath.Clean(liveDir), filepath.Clean(nextDir)
	oldDir := liveDir + ".old"
	if _, err := os.Lstat(liveDir); os.IsNotExist(err) {
		if err := os.Rename(nextDir, liveDir); err != nil {
			return err
		}
		cleanup(oldDir)
		return nil
	}
	if err := os.RemoveAll(oldDir); err != nil {
		return err
	}
	if err := os.Rename(liveDir, oldDir); err != nil {
		return err
	}
	if err := os.Rename(nextDir, liveDir); err != nil {
		_ = os.Rename(oldDir, liveDir)
		return err
	}
	cleanup(oldDir)
	return nil
}
