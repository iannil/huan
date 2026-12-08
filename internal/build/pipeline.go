package build

import (
	"context"
	"crypto/sha256"
	"fmt"
	"html/template"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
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
	"github.com/iannil/huan/internal/taxonomy"
	tmpl "github.com/iannil/huan/internal/template"
	"github.com/iannil/huan/internal/theme"
	pkgplugin "github.com/iannil/huan/pkg/plugin"
)

type pipeline struct {
	inputs       *buildInputs
	timingScope  string
	opts         Options
	noClean      bool
	logf         func(string, ...any)
	result       *Result
	themeManager *theme.Manager
	cfg          *config.Config
	now          time.Time
	cleanupWg    sync.WaitGroup
	pages        []*content.Page
	data         map[string]interface{}
	site         *content.Site
	scRegistry   *shortcode.Registry
	md           *markdown.Renderer
	markupHash   [sha256.Size]byte
	tmpls        *template.Template
	i18nBundle   *i18n.Bundle
	renderer     *tmpl.Renderer
	writer       *output.Writer
	assetRefs    *assetRefs
	snap         *snapshot.LangSession
	siteCtx      *tmpl.SiteContext
	lookup       map[*content.Page]*tmpl.Context
}

type buildInputs struct {
	pages     []*content.Page
	data      map[string]interface{}
	available map[string]map[string]bool
	stale     *I18nStaleReport
	staleErr  error
}

func newPipeline(opts Options) *pipeline {
	scope := "site"
	if opts.CfgOverride != nil && opts.CfgOverride.LanguageCode != "" {
		scope = opts.CfgOverride.LanguageCode
	}
	return &pipeline{timingScope: scope, opts: opts, logf: opts.logf(), result: &Result{}, now: time.Now(), themeManager: opts.ThemeManager}
}

func (p *pipeline) workerCount() int {
	if p.opts.MaxWorkers > 0 {
		return p.opts.MaxWorkers
	}
	return max(runtime.GOMAXPROCS(0), 1)
}

func runWorkers(n, workers int, fn func(int)) {
	if n <= 0 {
		return
	}
	workers = min(max(workers, 1), n)
	ch := make(chan int, n)
	for i := range n {
		ch <- i
	}
	close(ch)
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for i := range ch {
				fn(i)
			}
		}()
	}
	wg.Wait()
}

func (p *pipeline) prepareWithCache(caller string, pc *PipelineCache) error {
	if pc != nil && pc.SiteCfg != nil {
		p.cfg = pc.SiteCfg
		if p.opts.BaseURLOverride != "" {
			p.cfg.BaseURL = p.opts.BaseURLOverride
		}
		if p.opts.MinifyOverride != nil {
			p.cfg.Minify = *p.opts.MinifyOverride
		}
	} else if err := p.loadConfig(); err != nil {
		return fmt.Errorf("%s loadConfig: %w", caller, err)
	}
	if err := p.loadContent(); err != nil {
		return fmt.Errorf("%s loadContent: %w", caller, err)
	}
	if err := p.renderMarkdownAndTree(); err != nil {
		return fmt.Errorf("%s renderMarkdownAndTree: %w", caller, err)
	}
	if pc != nil && pc.Templates != nil && pc.Writer != nil {
		p.tmpls, p.i18nBundle, p.scRegistry, p.md, p.writer = pc.Templates, pc.I18nBundle, pc.SCRegistry, pc.MDRenderer, pc.Writer
		p.renderer = tmpl.NewRenderer(pc.Templates, tmpl.FuncMapWithI18n(p.cfg.BaseURL, p.i18nBundle))
		tmpl.SetI18nBundle(p.i18nBundle)
	} else if err := p.setupTemplatesAndWriter(); err != nil {
		return fmt.Errorf("%s setupTemplatesAndWriter: %w", caller, err)
	}
	p.buildContexts()
	return nil
}

func (p *pipeline) runOnContentLoaded() {
	if p.opts.PluginRegistry == nil {
		return
	}
	for _, h := range p.opts.PluginRegistry.All() {
		hook, ok := h.(Hook)
		if !ok {
			continue
		}
		var modified []*content.Page
		err := p.opts.Timings.Measure(p.timingScope, "load content/hook "+hook.Name(), func() error {
			var err error
			modified, err = hook.OnContentLoaded(context.Background(), p.pages)
			return err
		})
		if err != nil {
			p.logf("  WARN: hook %s OnContentLoaded: %v\n", hook.Name(), err)
		} else if modified != nil {
			p.pages = modified
			p.logf("  hook %s: OnContentLoaded modified pages (%d)\n", hook.Name(), len(modified))
		}
	}
}

func (p *pipeline) runOnPageRendered(pg *content.Page) {
	if p.opts.PluginRegistry == nil {
		return
	}
	for _, h := range p.opts.PluginRegistry.All() {
		if hook, ok := h.(Hook); ok {
			if err := p.opts.Timings.Measure(p.timingScope, "pages render + write/hook "+hook.Name(), func() error {
				return hook.OnPageRendered(context.Background(), pg)
			}); err != nil {
				p.logf("  WARN: hook %s OnPageRendered %s: %v\n", hook.Name(), pg.RelPath, err)
			}
		}
	}
}

func (p *pipeline) runOnOutputWritten() {
	if p.opts.PluginRegistry == nil {
		return
	}
	for _, h := range p.opts.PluginRegistry.All() {
		if ih, ok := h.(pkgplugin.IncrementalPostBuildHook); ok {
			p.runProcessOutput(ih)
			continue
		}
		var run func(context.Context, string) error
		if hook, ok := h.(Hook); ok {
			run = hook.OnOutputWritten
		} else if pbh, ok := h.(pkgplugin.PostBuildHook); ok {
			run = pbh.OnOutputWritten
		}
		if run != nil {
			if err := p.opts.Timings.Measure(p.timingScope, "static + finalize/hook "+h.Name(), func() error {
				return run(context.Background(), p.opts.OutputDir)
			}); err != nil {
				p.logf("  WARN: hook %s OnOutputWritten: %v\n", h.Name(), err)
				p.noteHookFailure()
			}
		}
	}
}

func (p *pipeline) loadConfig() error {
	if p.opts.CfgOverride != nil {
		p.cfg = p.opts.CfgOverride
	} else {
		cfg, err := config.Load(p.opts.SourceDir)
		if err != nil {
			return fmt.Errorf("load config: %w", err)
		}
		p.cfg = cfg
	}
	if p.cfg.LanguageCode != "" {
		p.timingScope = p.cfg.LanguageCode
	}
	if p.opts.BaseURLOverride != "" {
		p.cfg.BaseURL = p.opts.BaseURLOverride
	}
	if p.opts.MinifyOverride != nil {
		p.cfg.Minify = *p.opts.MinifyOverride
	}
	if p.cfg.IsMultiLanguage() && !p.cfg.IsDefaultLanguageCurrent() {
		p.logf("  i18n: per-language params for %s\n", p.cfg.LanguageCode)
	}
	p.logf("Building site: %s\n  Source:      %s\n  Output:      %s\n  BaseURL:     %s\n",
		p.cfg.Title, p.opts.SourceDir, p.opts.OutputDir, p.cfg.BaseURL)
	return nil
}

func (p *pipeline) loadContent() error {
	contentDir := filepath.Join(p.opts.SourceDir, "content")
	if err := p.checkStaleTranslations(contentDir); err != nil {
		return err
	}
	var contentCache *cache.ContentCache
	if p.opts.PipelineCache != nil {
		contentCache = p.opts.PipelineCache.ContentCache
	}
	if p.inputs != nil {
		_ = p.opts.Timings.Measure(p.timingScope, "load content/language copy", func() error {
			p.pages = make([]*content.Page, len(p.inputs.pages))
			for i, pg := range p.inputs.pages {
				p.pages[i] = cloneInputPage(pg)
			}
			p.data = cloneInputData(p.inputs.data).(map[string]interface{})
			return nil
		})
	} else {
		pages, err := content.LoadDirWithCache(contentDir, p.opts.ParseCache, nil)
		if err != nil {
			return fmt.Errorf("load content: %w", err)
		}
		p.pages = pages
	}
	if p.opts.PageFilter != nil {
		filtered := make([]*content.Page, 0, len(p.pages))
		for _, pg := range p.pages {
			if p.opts.PageFilter(pg) {
				filtered = append(filtered, pg)
			}
		}
		p.logf("  Pages after filter: %d (of %d loaded)\n", len(filtered), len(p.pages))
		p.pages = filtered
	}
	if contentCache != nil {
		for _, pg := range p.pages {
			fi, err := os.Stat(pg.FilePath)
			if err != nil {
				return fmt.Errorf("load content: %w", err)
			}
			contentCache.Store(pg.RelPath, pg, fi.ModTime())
		}
	}
	p.logf("  Pages loaded: %d\n", len(p.pages))
	if p.inputs == nil {
		data, err := content.LoadDataFiles(filepath.Join(p.opts.SourceDir, "data"))
		if err != nil {
			return fmt.Errorf("load data: %w", err)
		}
		p.data = data
	}
	p.logf("  Data files:   %d\n", len(p.data))
	p.runOnContentLoaded()
	return nil
}

func (p *pipeline) checkStaleTranslations(contentDir string) error {
	if !p.cfg.IsMultiLanguage() {
		return nil
	}
	var report *I18nStaleReport
	var err error
	if p.inputs != nil {
		report, err = p.inputs.stale, p.inputs.staleErr
	} else {
		report, err = checkStaleTranslations(contentDir)
	}
	if err != nil {
		p.logf("  WARN: i18n stale check error: %v\n", err)
		return nil
	}
	if report.Checked == 0 && report.Stale == 0 && report.Missing == 0 {
		return nil
	}
	p.logf("  i18n stale check: %d checked, %d stale, %d missing source_hash\n", report.Checked, report.Stale, report.Missing)
	if report.Stale > 0 || report.Missing > 0 {
		if strictI18nEnabled() {
			return fmt.Errorf("%s", report.Error())
		}
		p.logf("  WARN: stale translations found:\n%s\n", report.Error())
	}
	return nil
}

func (p *pipeline) renderMarkdownAndTree() error {
	p.scRegistry = shortcode.NewRegistry()
	p.md = markdown.NewRenderer(&p.cfg.Markup)
	if p.opts.MarkdownCache != nil {
		var err error
		if p.markupHash, err = markdownConfigDigest(p.cfg.Markup); err != nil {
			return fmt.Errorf("hash markup config: %w", err)
		}
	}
	if p.themeManager != nil {
		if tp := p.themeManager.Active(); tp != nil {
			if sp, ok := tp.(theme.ShortcodeProvider); ok {
				for name, handler := range sp.Shortcodes() {
					h := handler
					p.scRegistry.Register(name, func(ctx *shortcode.Context) (string, error) {
						return h(pkgplugin.ShortcodeContext{Params: ctx.Params, Inner: ctx.Inner})
					})
					p.logf("  shortcode: theme registered %q\n", name)
				}
			}
		}
	}
	if err := p.opts.Timings.Measure(p.timingScope, "markdown", func() error {
		var errMu sync.Mutex
		var firstErr error
		runWorkers(len(p.pages), p.workerCount(), func(i int) {
			pg := p.pages[i]
			if pg.RawContent == "" {
				return
			}
			errMu.Lock()
			failed := firstErr != nil
			errMu.Unlock()
			if failed {
				return
			}
			if err := p.renderPageMarkdown(pg); err != nil {
				errMu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				errMu.Unlock()
			}
		})
		return firstErr
	}); err != nil {
		return err
	}
	return p.opts.Timings.Measure(p.timingScope, "tree + taxonomy", func() error {
		site, err := content.BuildTree(p.pages, p.cfg, p.opts.SourceDir)
		if err != nil {
			return fmt.Errorf("build tree: %w", err)
		}
		site.Data, p.site = p.data, site
		p.buildTaxonomies()
		return nil
	})
}

func (p *pipeline) renderPageMarkdown(pg *content.Page) error {
	expanded, err := p.scRegistry.Expand(pg.RawContent, pg, nil)
	if err != nil {
		return fmt.Errorf("shortcode %s: %w", pg.RelPath, err)
	}
	var key markdownKey
	if p.opts.MarkdownCache != nil {
		key = markdownContentKey(pg.RawContent, expanded, p.markupHash)
		if cached, ok := p.opts.MarkdownCache.get(key); ok {
			pg.Content, pg.Plain, pg.Summary, pg.WordCount = template.HTML(cached.HTML), cached.Plain, template.HTML(cached.Summary), cached.WordCount
			return nil
		}
	}
	html, err := p.md.Render(expanded)
	if err != nil {
		return fmt.Errorf("render %s: %w", pg.RelPath, err)
	}
	pg.Content, pg.Plain = template.HTML(html), StripHTMLTagsForSummary(html)
	pg.WordCount = CountWordsInPlain(pg.Plain)
	if idx := strings.Index(pg.RawContent, "<!--more-->"); idx >= 0 {
		beforeHTML, err := p.md.Render(pg.RawContent[:idx])
		if err != nil {
			return nil
		}
		pg.Summary = template.HTML(beforeHTML)
	} else {
		pg.Summary = template.HTML(TruncateHTMLToBlockBoundary(html, 120))
	}
	p.opts.MarkdownCache.put(key, markdownValue{HTML: html, Plain: pg.Plain, Summary: string(pg.Summary), WordCount: pg.WordCount})
	return nil
}

func markdownContentKey(raw, expanded string, markup [sha256.Size]byte) markdownKey {
	rawHash := sha256.Sum256([]byte(raw))
	expandedHash := rawHash
	if expanded != raw {
		expandedHash = sha256.Sum256([]byte(expanded))
	}
	return markdownKey{Raw: rawHash, Expanded: expandedHash, Markup: markup}
}

func (p *pipeline) buildTaxonomies() {
	taxonomies, originalCases := taxonomy.BuildAllWithOriginalCase(p.site.Pages)
	p.logf("  Tags:         %d unique\n", len(taxonomies["tags"]))
	converted := make(map[string]content.Taxonomy, len(taxonomies))
	for name, tax := range taxonomies {
		entry := make(content.Taxonomy, len(tax))
		for term, pages := range tax {
			entry[term] = pages
		}
		converted[name] = entry
	}
	p.site.Taxonomies, p.site.TaxonomyOriginalCase = converted, originalCases
}

func (p *pipeline) populateCache(c *PipelineCache) {
	c.Templates, c.I18nBundle, c.SCRegistry, c.MDRenderer = p.tmpls, p.i18nBundle, p.scRegistry, p.md
	c.SiteCfg, c.Renderer, c.BuiltAt = p.cfg, p.renderer, time.Now()
	if p.snap == nil {
		c.Writer = p.writer
	}
}

func (p *pipeline) measureVoid(stage string, fn func()) {
	if p.opts.Timings == nil {
		fn()
		return
	}
	start, before := time.Now(), p.result.Errors
	fn()
	p.opts.Timings.Record(p.timingScope, stage, time.Since(start), p.result.Errors > before)
}

func sameDir(a, b string) bool {
	absA, errA := filepath.Abs(a)
	absB, errB := filepath.Abs(b)
	return errA == nil && errB == nil && filepath.Clean(absA) == filepath.Clean(absB)
}

func (p *pipeline) setupTemplatesAndWriter() error {
	p.bindSnapshot()
	if !p.noClean && p.cfg.ShouldCleanPublishDir() && !sameDir(p.opts.OutputDir, p.opts.SourceDir) && p.snapshotAllowsClean() {
		if err := p.opts.Timings.Measure(p.timingScope, "setup templates + writer/cleanup", p.cleanPublishDir); err != nil {
			return fmt.Errorf("clean publish dir: %w", err)
		}
	}
	var tmpls *template.Template
	if err := p.opts.Timings.Measure(p.timingScope, "templates", func() (err error) {
		tmpls, err = tmpl.LoadAllTemplates(p.opts.SourceDir, p.cfg.BaseURL, p.themeManager)
		return
	}); err != nil {
		return err
	}
	p.tmpls, p.i18nBundle = tmpls, p.loadI18nBundle()
	tmpl.SetI18nBundle(p.i18nBundle)
	p.logf("  Templates:    %d\n", len(tmpls.Templates()))
	p.renderer = tmpl.NewRenderer(tmpls, tmpl.FuncMapWithI18n(p.cfg.BaseURL, p.i18nBundle))
	p.assetRefs = newAssetRefs()
	p.writer = newConfiguredWriter(p.opts.OutputDir, p.cfg, nil, p.assetRefs.record)
	p.attachSnapshot()
	return nil
}

func (p *pipeline) cleanPublishDir() error {
	if _, err := os.Stat(p.opts.OutputDir); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	trash := fmt.Sprintf("%s.trash-%d", strings.TrimRight(p.opts.OutputDir, string(filepath.Separator)), time.Now().UnixNano())
	if err := os.Rename(p.opts.OutputDir, trash); err != nil {
		return output.CleanPublishDir(p.opts.OutputDir)
	}
	p.cleanupWg.Add(1)
	go func() { defer p.cleanupWg.Done(); _ = os.RemoveAll(trash) }()
	return nil
}

func (p *pipeline) waitCleanup() { p.cleanupWg.Wait() }

func (p *pipeline) loadI18nBundle() *i18n.Bundle {
	bundle := i18n.New()
	dirs := []string{filepath.Join(p.opts.SourceDir, "themes", DetectThemeName(p.opts.SourceDir), "i18n"), filepath.Join(p.opts.SourceDir, "i18n")}
	if lang := p.cfg.LanguageCode; p.cfg.IsMultiLanguage() && lang != "" {
		for _, dir := range dirs {
			if f := filepath.Join(dir, lang+".yaml"); fileStatOK(f) {
				_ = bundle.LoadFile(f)
			}
		}
		p.logf("  i18n bundle:  %s (%d keys)\n", lang, bundle.Keys())
	} else {
		for _, dir := range dirs {
			if fileStatOK(dir) {
				_ = bundle.LoadDir(dir)
			}
		}
	}
	return bundle
}

func fileStatOK(p string) bool { _, err := os.Stat(p); return err == nil }

func (p *pipeline) buildContexts() {
	siteCtx := tmpl.NewSiteContext(p.site, p.cfg)
	siteCtx.AvailableTranslations = p.opts.AvailableTranslations
	lookup := make(map[*content.Page]*tmpl.Context, len(p.site.Pages))
	var ctxCache *cache.ContextCache
	if p.opts.PipelineCache != nil {
		ctxCache = p.opts.PipelineCache.ContextCache
		ctxCache.Clear()
	}
	for _, pg := range p.site.Pages {
		if ctxCache != nil {
			if cached := ctxCache.Get(pg); cached != nil {
				lookup[pg] = cached
				continue
			}
		}
		ctx := tmpl.NewContext(pg, siteCtx, p.cfg)
		lookup[pg] = ctx
		if ctxCache != nil {
			ctxCache.Set(pg, ctx)
		}
	}
	for _, pg := range p.site.Pages {
		if ctx, ok := lookup[pg]; ok {
			tmpl.LinkPageRelationships(ctx, pg, lookup, p.opts.IncludeDrafts)
		}
	}
	tmpl.PopulateSitePages(siteCtx, p.site, lookup, p.opts.IncludeDrafts)
	p.siteCtx, p.lookup = siteCtx, lookup
}

func pagePublishable(pg *content.Page, includeDrafts, includeFuture, includeExpired bool, now time.Time) bool {
	return (!pg.Draft || includeDrafts) &&
		(includeFuture || pg.PublishDateParsed.IsZero() || !pg.PublishDateParsed.After(now)) &&
		(includeExpired || pg.ExpiryDateParsed.IsZero() || !pg.ExpiryDateParsed.Before(now))
}

func (p *pipeline) shouldRender(pg *content.Page) bool {
	return pagePublishable(pg, p.opts.IncludeDrafts, p.opts.IncludeFuture, p.opts.IncludeExpired, p.now) && pg.Build.Render != "never"
}

func (p *pipeline) renderPages() {
	var renderedCount, errors atomic.Int64
	runWorkers(len(p.site.Pages), p.workerCount(), func(i int) {
		pg := p.site.Pages[i]
		if !p.shouldRender(pg) {
			return
		}
		tmplName, ctx := ResolveTemplateName(p.tmpls, pg), p.lookup[pg]
		if tmplName == "" || ctx == nil {
			return
		}
		if pg.Kind == "section" || pg.Kind == "home" {
			ctx.Data = &tmpl.DataAccessor{Pages: ctx.RegularPages}
		}
		html, err := p.renderer.Render(tmplName, ctx)
		if err != nil {
			p.logf("  WARN: render %s with %s: %v\n", pg.RelPath, tmplName, err)
			errors.Add(1)
			return
		}
		if err := p.writer.Write(output.URLToFilePath(pg.URL, ""), maybeInjectLiveReload(html, p.opts)); err != nil {
			p.logf("  WARN: write %s: %v\n", pg.URL, err)
			errors.Add(1)
			return
		}
		renderedCount.Add(1)
		if p.cfg.AI.MarkdownMirror && pg.Kind == "page" {
			mdRel := strings.TrimPrefix(strings.TrimSuffix(pg.URL, "/")+"/index.md", "/")
			if data, err := os.ReadFile(pg.FilePath); err != nil {
				p.logf("  WARN: mirror md %s: %v\n", pg.FilePath, err)
			} else if err := p.writer.Write(mdRel, string(data)); err != nil {
				p.logf("  WARN: write md %s: %v\n", mdRel, err)
			}
		}
		if pg.Kind == "home" || pg.Kind == "section" {
			if rssName := ResolveRSSOutput(pg); rssName != "" {
				p.renderTo(rssName, ctx, strings.TrimPrefix(strings.TrimSuffix(pg.URL, "/")+"/index.xml", "/"), "render RSS "+pg.URL)
			}
		}
		p.runOnPageRendered(pg)
	})
	p.result.PagesRendered, p.result.Errors = int(renderedCount.Load()), int(errors.Load())
}

func (p *pipeline) renderSinglePage(pg *content.Page) (string, error) {
	if !p.shouldRender(pg) {
		return "", nil
	}
	tmplName := ResolveTemplateName(p.tmpls, pg)
	if tmplName == "" {
		return "", nil
	}
	ctx := p.lookup[pg]
	if ctx == nil {
		return "", fmt.Errorf("renderSinglePage: no context for %s", pg.URL)
	}
	if pg.Kind == "section" || pg.Kind == "home" {
		ctx.Data = &tmpl.DataAccessor{Pages: ctx.RegularPages}
	}
	html, err := p.renderer.Render(tmplName, ctx)
	if err != nil {
		return "", fmt.Errorf("render %s with %s: %w", pg.RelPath, tmplName, err)
	}
	return html, nil
}

func (p *pipeline) findPage(relPath string) *content.Page {
	for _, pg := range p.site.Pages {
		if pg.RelPath == relPath {
			return pg
		}
	}
	return nil
}

func (p *pipeline) renderFeedsAndSpecials() {
	p.measureVoid("feeds/taxonomy", p.renderTaxonomyPages)
	p.measureVoid("feeds/empty categories", p.renderEmptyCategories)
	p.measureVoid("feeds/paginated home", p.renderPaginatedHome)
	p.measureVoid("feeds/404", p.render404)
	p.measureVoid("feeds/sitemap", p.renderSitemap)
	p.measureVoid("feeds/search index", p.renderSearchIndex)
	p.measureVoid("feeds/ai outputs", p.renderAIOutputs)
}

func (p *pipeline) renderTo(tmplName string, ctx *tmpl.Context, rel, warnLabel string) {
	html, err := p.renderer.Render(tmplName, ctx)
	if err != nil {
		if warnLabel != "" {
			p.logf("  WARN: %s: %v\n", warnLabel, err)
		}
		return
	}
	if err := p.writer.Write(rel, html); err != nil && warnLabel != "" {
		p.logf("  WARN: write %s: %v\n", rel, err)
	}
}

func (p *pipeline) renderTaxonomyPages() {
	taxCtx := BuildTaxonomyContext(p.siteCtx, p.lookup, p.site, p.cfg)
	if taxCtx == nil {
		return
	}
	p.renderTo("_default/terms.html", taxCtx, "tags/index.html", "terms")
	p.renderTo("_default/rss.xml", taxCtx, "tags/index.xml", "")
	if p.tmpls.Lookup("_default/list.html") != nil {
		runWorkers(len(taxCtx.DataTerms), p.workerCount(), func(i int) {
			term := taxCtx.DataTerms[i]
			if termCtx := BuildTermContext(p.siteCtx, p.lookup, p.site, p.cfg, term.Name, term.Pages); termCtx != nil {
				slug := URLEscape(term.Name)
				p.renderTo("_default/list.html", termCtx, "tags/"+slug+"/index.html", "")
				p.renderTo("_default/rss.xml", termCtx, "tags/"+slug+"/index.xml", "")
			}
		})
	}
}

func (p *pipeline) renderEmptyCategories() {
	if catCtx := BuildEmptyTaxonomyContext(p.siteCtx, "Categories", "categories"); catCtx != nil {
		p.renderTo("_default/terms.html", catCtx, "categories/index.html", "")
		p.renderTo("_default/rss.xml", catCtx, "categories/index.xml", "")
	}
}

func (p *pipeline) renderPaginatedHome() {
	homeCtx := FindHomeContext(p.lookup, p.site)
	if homeCtx == nil {
		return
	}
	mainPageItems := FilterMainSections(p.siteCtx.RegularPages, p.cfg.Params.MainSections)
	pageSize := p.cfg.Paginate
	if pageSize <= 0 {
		pageSize = 10
	}
	totalPages := (len(mainPageItems) + pageSize - 1) / pageSize
	redirect := fmt.Sprintf(
		`<!doctype html><html lang=%s><head><title>%s</title><link rel=canonical href=%s><meta charset=utf-8><meta http-equiv=refresh content="0; url=%s"></head></html>`,
		p.cfg.LanguageCode, p.cfg.BaseURL, p.cfg.BaseURL, p.cfg.BaseURL)
	if err := p.writer.WriteBytesPath("page/1/index.html", []byte(redirect)); err != nil {
		p.logf("  WARN: write page/1: %v\n", err)
	}
	if totalPages >= 2 {
		runWorkers(totalPages-1, p.workerCount(), func(idx int) {
			pageNum := idx + 2
			p.renderTo("index.html", CloneContextForPagination(homeCtx, mainPageItems, pageSize, pageNum, totalPages), fmt.Sprintf("page/%d/index.html", pageNum), "")
		})
	}
}

func (p *pipeline) render404() {
	if p.tmpls.Lookup("404.html") == nil {
		return
	}
	perm := p.siteCtx.BaseURL + "404.html"
	p.renderTo("404.html", &tmpl.Context{
		Kind: "404", Title: "404 Page not found", Site: p.siteCtx, Data: p.siteCtx.Data,
		Scratch: tmpl.NewScratch(), RelPermalink: "/404.html", Permalink: perm,
		OutputFormats: tmpl.HTMLOnlyOutputFormats(perm, "/404.html"),
	}, "404.html", "")
}

func (p *pipeline) renderSitemap() {
	if ctx := BuildSitemapContext(p.siteCtx, p.lookup, p.site, p.cfg); ctx != nil {
		p.renderTo("_default/sitemap.xml", ctx, "sitemap.xml", "sitemap")
	}
}

func (p *pipeline) renderSearchIndex() {
	if homeCtx := FindHomeContext(p.lookup, p.site); homeCtx != nil {
		p.renderTo("_default/index.searchindex.json", homeCtx, "search.json", "search")
	}
}

func (p *pipeline) renderAIOutputs() {
	if p.cfg.AI.LlmsTxt {
		if err := output.GenerateLlmsTxtWith(p.writer.WriteBytesPath, p.opts.SourceDir, p.cfg); err != nil {
			p.logf("  WARN: llms.txt: %v\n", err)
		}
	}
	if p.cfg.AI.ContentAPI {
		if err := output.GenerateContentAPIWith(p.writer.WriteBytesPath, p.site, p.cfg, false, p.opts.IncludeFuture, p.opts.IncludeExpired, p.now); err != nil {
			p.logf("  WARN: content api: %v\n", err)
		}
	}
}

func (p *pipeline) copyStaticAndFinalize() error {
	p.measureVoid("static copy", p.copyStatic)
	if err := p.removeStaleOutput(); err != nil {
		return err
	}
	p.finalize()
	if err := p.scanOutputAfterHooks(); err != nil {
		return err
	}
	p.invalidateOnBuildErrors()
	return p.opts.Timings.Measure(p.timingScope, "asset gates", func() error {
		if err := p.checkReferencedAssets(); err != nil {
			return err
		}
		if p.opts.CheckStaticParity {
			return p.checkStaticParity()
		}
		return nil
	})
}

func (p *pipeline) copyStatic() {
	if themeName := DetectThemeName(p.opts.SourceDir); themeName != "" {
		if themeStatic := filepath.Join(p.opts.SourceDir, "themes", themeName, "static"); fileStatOK(themeStatic) {
			if err := p.writer.CopyStatic(themeStatic, nil); err != nil {
				p.logf("  WARN: theme static: %v\n", err)
			}
		}
	}
	p.writeThemePluginAssets()
	projectStatic := filepath.Join(p.opts.SourceDir, "static")
	excludes := append([]string{}, p.opts.StaticExclude...)
	if p.opts.StaticRoot != "" {
		excludes = append(excludes, p.opts.StaticRoot+"/")
	}
	if err := p.writer.CopyStatic(projectStatic, excludes); err != nil {
		p.logf("  WARN: static: %v\n", err)
	}
	if p.opts.StaticRoot != "" {
		if err := p.writer.CopyStatic(filepath.Join(projectStatic, p.opts.StaticRoot), nil); err != nil {
			p.logf("  WARN: lang static: %v\n", err)
		}
	}
}

func (p *pipeline) finalize() {
	files, bytes := p.writer.Stats()
	p.result.FilesWritten, p.result.BytesWritten = files, bytes
	p.logf("  Rendered:     %d pages\n  Output:       %d files, %.1f KB\n", p.result.PagesRendered, files, float64(bytes)/1024)
	if p.result.Errors > 0 {
		p.logf("  Errors:       %d\n", p.result.Errors)
	}
	p.logf("Build complete.\n")
	p.runOnOutputWritten()
}

func (p *pipeline) writeThemePluginAssets() {
	if p.themeManager == nil {
		return
	}
	tp, name := p.themeManager.Active(), p.themeManager.ActiveName()
	if tp == nil || name == "" || tp.Assets() == nil {
		return
	}
	assets, base := tp.Assets(), "theme/"+name
	if err := fs.WalkDir(assets, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := fs.ReadFile(assets, path)
		if err != nil {
			return err
		}
		return p.writer.WriteBytesPath(base+"/"+path, data)
	}); err != nil {
		p.logf("  WARN: theme plugin assets: %v\n", err)
	}
}

// NonIncrementalOutputPlugin returns the first plugin that post-processes output without implementing IncrementalPostBuildHook.
func NonIncrementalOutputPlugin(reg *plugin.Registry) string {
	if reg == nil {
		return ""
	}
	for _, h := range reg.All() {
		if _, ok := h.(pkgplugin.IncrementalPostBuildHook); ok {
			continue
		}
		_, isHook := h.(Hook)
		_, isPost := h.(pkgplugin.PostBuildHook)
		if isHook || isPost {
			return h.Name()
		}
	}
	return ""
}

func (p *pipeline) snapshotIncremental() bool { return p.snap != nil && p.opts.Snapshot.Incremental() }
func (p *pipeline) snapshotAllowsClean() bool {
	return p.opts.Snapshot == nil || !p.opts.Snapshot.Incremental()
}

func (p *pipeline) bindSnapshot() {
	if p.opts.Snapshot == nil {
		return
	}
	if p.opts.Snapshot.Disabled() {
		p.opts.Snapshot = nil
		return
	}
	ls := p.opts.Snapshot.Lang(p.opts.snapshotLang, p.opts.OutputDir)
	if !ls.Tracked() {
		p.logf("  Snapshot:     output dir %s is outside the publish dir; building without a snapshot\n", p.opts.OutputDir)
		p.opts.Snapshot.Invalidate()
		p.opts.Snapshot = nil
		return
	}
	p.snap = ls
}

func (p *pipeline) attachSnapshot() {
	if p.snap == nil {
		return
	}
	p.writer.SetRecorder(p.snap)
	if p.opts.Snapshot.Incremental() {
		p.logf("  Snapshot:     incremental (language %q)\n", p.opts.snapshotLang)
	} else {
		p.logf("  Snapshot:     full build (language %q, reason %s)\n", p.opts.snapshotLang, p.opts.Snapshot.Reason())
	}
}

func (p *pipeline) removeStaleOutput() error {
	if p.snap == nil {
		return nil
	}
	return p.opts.Timings.Measure(p.timingScope, "snapshot/remove stale", func() error {
		removed, err := p.snap.RemoveStale()
		if len(removed) > 0 {
			p.logf("  Snapshot:     removed %d stale files\n", len(removed))
		}
		if err != nil {
			return fmt.Errorf("snapshot remove stale output: %w", err)
		}
		return nil
	})
}

func (p *pipeline) scanOutputAfterHooks() error {
	if p.snap == nil {
		return nil
	}
	return p.opts.Timings.Measure(p.timingScope, "snapshot/scan after hooks", func() error {
		if err := p.snap.ScanAfterHooks(); err != nil {
			return fmt.Errorf("snapshot scan output: %w", err)
		}
		return nil
	})
}

func (p *pipeline) invalidateOnBuildErrors() {
	if p.snap == nil {
		return
	}
	if n := p.writer.Failures(); n > 0 {
		p.logf("  Snapshot:     %d output writes failed; no snapshot will be saved\n", n)
		p.opts.Snapshot.Invalidate()
	}
	if n := p.result.Errors; n > 0 {
		p.logf("  Snapshot:     %d page errors; no snapshot will be saved\n", n)
		p.opts.Snapshot.Invalidate()
	}
}

func (p *pipeline) runProcessOutput(h pkgplugin.IncrementalPostBuildHook) {
	delta := pkgplugin.OutputDelta{Full: true}
	if p.snapshotIncremental() {
		changed, removed := p.snap.Delta()
		delta = pkgplugin.OutputDelta{Changed: changed, Removed: removed}
	}
	var report pkgplugin.OutputReport
	err := p.opts.Timings.Measure(p.timingScope, "static + finalize/hook "+h.Name(), func() (err error) {
		report, err = h.ProcessOutput(context.Background(), p.opts.OutputDir, delta)
		return
	})
	if err != nil {
		p.logf("  WARN: hook %s ProcessOutput: %v\n", h.Name(), err)
		p.noteHookFailure()
	}
	if p.snap != nil && len(report.Unsettled) > 0 {
		p.snap.MarkUnsettled(report.Unsettled)
	}
}

func (p *pipeline) noteHookFailure() {
	if p.opts.Snapshot != nil {
		p.opts.Snapshot.HookFailed()
	}
}

func (p *pipeline) outputHasFile(rel string) bool {
	if p.snapshotIncremental() {
		return p.snap.Present(rel)
	}
	info, err := os.Stat(filepath.Join(p.opts.OutputDir, filepath.FromSlash(rel)))
	return err == nil && !info.IsDir()
}

func registerSnapshotLanguages(s *snapshot.Session, specs []languageSpec) {
	if s == nil || s.Disabled() {
		return
	}
	for i := range specs {
		s.Lang(specs[i].opts.snapshotLang, specs[i].opts.OutputDir)
	}
}

func detachSnapshot(s *snapshot.Session, specs []languageSpec) {
	if s != nil {
		s.Invalidate()
	}
	for i := range specs {
		specs[i].opts.Snapshot = nil
	}
}

func loadBuildInputs(sourceDir string, cfg *config.Config, timings *Timings) (*buildInputs, error) {
	return loadBuildInputsWithCache(sourceDir, cfg, timings, nil)
}

func loadBuildInputsWithCache(sourceDir string, cfg *config.Config, timings *Timings, parseCache *content.ParseCache) (*buildInputs, error) {
	in := &buildInputs{}
	contentDir := filepath.Join(sourceDir, "content")
	var snap *staleTranslationSnapshot
	var observe func(string, []byte)
	if cfg.IsMultiLanguage() {
		snap = newStaleTranslationSnapshot()
		observe = snap.observe
	}
	if err := timings.Measure("multi", "shared input preparation/content", func() (err error) {
		in.pages, err = content.LoadDirWithCache(contentDir, parseCache, observe)
		return
	}); err != nil {
		return nil, fmt.Errorf("load content: %w", err)
	}
	if snap != nil {
		_ = timings.Measure("multi", "shared input preparation/stale check", func() error {
			in.stale = snap.report(contentDir)
			return nil
		})
	}
	if err := timings.Measure("multi", "shared input preparation/data", func() (err error) {
		in.data, err = content.LoadDataFiles(filepath.Join(sourceDir, "data"))
		return
	}); err != nil {
		return nil, fmt.Errorf("load data: %w", err)
	}
	in.available = availableTranslationsFromPages(in.pages, cfg)
	return in, nil
}

func cloneInputPage(src *content.Page) *content.Page {
	out := *src
	out.Tags, out.Keywords = slices.Clone(src.Tags), slices.Clone(src.Keywords)
	out.Parent, out.Pages, out.RegularPages, out.RegularPagesRecursive, out.Sections = nil, nil, nil, nil, nil
	return &out
}

func cloneInputData(v interface{}) interface{} {
	switch x := v.(type) {
	case map[string]interface{}:
		out := make(map[string]interface{}, len(x))
		for k, val := range x {
			out[k] = cloneInputData(val)
		}
		return out
	case map[interface{}]interface{}:
		out := make(map[interface{}]interface{}, len(x))
		for k, val := range x {
			out[k] = cloneInputData(val)
		}
		return out
	case []interface{}:
		out := make([]interface{}, len(x))
		for i, val := range x {
			out[i] = cloneInputData(val)
		}
		return out
	default:
		return v
	}
}

func availableTranslationsFromPages(pages []*content.Page, cfg *config.Config) map[string]map[string]bool {
	out := map[string]map[string]bool{}
	for _, p := range pages {
		if out[p.RelPath] == nil {
			out[p.RelPath] = map[string]bool{}
		}
		lang := p.Language
		if lang == "" {
			lang = cfg.DefaultLanguageCode()
		}
		out[p.RelPath][lang] = true
	}
	return out
}
