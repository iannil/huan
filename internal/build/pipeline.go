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
	"unsafe"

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

type (
	pipeline struct {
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
		siteCtx      *tmpl.SiteContext
		lookup       map[*content.Page]*tmpl.Context
		pageErrors    atomic.Int64
		extraErrors   atomic.Int64
		inMemoryHooks map[string]bool
		staticCopied  bool
	}
	buildInputs struct {
		pages       []*content.Page
		data        map[string]interface{}
		available   map[string]map[string]bool
		stale       *I18nStaleReport
		staticFiles []fileStamp
		staticDirs  []fileStamp
	}
)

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
	var next atomic.Int64
	var wg sync.WaitGroup
	for range min(max(workers, 1), n) {
		wg.Go(func() {
			for i := int(next.Add(1) - 1); i < n; i = int(next.Add(1) - 1) {
				fn(i)
			}
		})
	}
	wg.Wait()
}

func runWorkersErr(n, workers int, fn func(int) error) error {
	var firstErr atomic.Pointer[error]
	runWorkers(n, workers, func(i int) {
		if firstErr.Load() == nil {
			if err := fn(i); err != nil {
				firstErr.CompareAndSwap(nil, &err)
			}
		}
	})
	if ep := firstErr.Load(); ep != nil {
		return *ep
	}
	return nil
}

func renderLeafOutputs(renderer *tmpl.Renderer, writer *output.Writer, opts Options, cfg *config.Config, tmplName string, ctx *tmpl.Context, pg *content.Page, raw []byte) ([]string, error) {
	html, err := renderer.Render(tmplName, ctx)
	if err != nil {
		return nil, err
	}
	rel := strings.TrimPrefix(output.URLToFilePath(pg.URL, ""), "/")
	if err := writer.Write(rel, maybeInjectLiveReload(html, opts)); err != nil {
		return nil, err
	}
	written := []string{rel}
	if cfg.AI.MarkdownMirror && pg.Kind == "page" {
		if raw == nil {
			raw = pg.RawFileBytes
		}
		if raw == nil {
			if raw, err = os.ReadFile(pg.FilePath); err != nil {
				return written, err
			}
		}
		mdRel := strings.TrimPrefix(strings.TrimSuffix(pg.URL, "/")+"/index.md", "/")
		if err := writer.WriteBytesPath(mdRel, raw); err != nil {
			return written, err
		}
		written = append(written, mdRel)
	}
	return written, nil
}

func (p *pipeline) runPrepStages(timed bool, errPrefix string) error {
	for _, s := range []struct {
		name string
		fn   func() error
	}{{"load config", p.loadConfig}, {"load content", p.loadContent}, {"render markdown + tree", p.renderMarkdownAndTree}, {"setup templates + writer", p.setupTemplatesAndWriter}} {
		var err error
		if timed {
			err = p.opts.Timings.Measure(p.timingScope, s.name, s.fn)
		} else {
			err = s.fn()
		}
		if err != nil {
			return fmt.Errorf("%s%s: %w", errPrefix, s.name, err)
		}
	}
	return nil
}

func (p *pipeline) runOnOutputWritten() {
	if p.opts.PluginRegistry == nil {
		return
	}
	failHook := func(kind, name string, err error) {
		p.logf("  WARN: hook %s %s: %v\n", name, kind, err)
	}
	for _, h := range p.opts.PluginRegistry.All() {
		if p.inMemoryHooks[h.Name()] {
			continue
		}
		stage := "static + finalize/hook " + h.Name()
		if ih, ok := h.(pkgplugin.IncrementalPostBuildHook); ok {
			delta := pkgplugin.OutputDelta{Full: true}
			if err := p.opts.Timings.Measure(p.timingScope, stage, func() error {
				_, err := ih.ProcessOutput(context.Background(), p.opts.OutputDir, delta)
				return err
			}); err != nil {
				failHook("ProcessOutput", h.Name(), err)
			}
		} else if ow, ok := h.(interface {
			OnOutputWritten(context.Context, string) error
		}); ok {
			if err := p.opts.Timings.Measure(p.timingScope, stage, func() error { return ow.OnOutputWritten(context.Background(), p.opts.OutputDir) }); err != nil {
				failHook("OnOutputWritten", h.Name(), err)
			}
		}
	}
}

func (p *pipeline) loadConfig() error {
	if p.opts.CfgOverride != nil {
		p.cfg = p.opts.CfgOverride
	} else if cfg, err := config.Load(p.opts.SourceDir); err != nil {
		return fmt.Errorf("load config: %w", err)
	} else {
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
	p.logf("Building site: %s\n  Source:      %s\n  Output:      %s\n  BaseURL:     %s\n", p.cfg.Title, p.opts.SourceDir, p.opts.OutputDir, p.cfg.BaseURL)
	return nil
}

func (p *pipeline) loadContent() error {
	contentDir := filepath.Join(p.opts.SourceDir, "content")
	if p.cfg.IsMultiLanguage() {
		var report *I18nStaleReport
		var err error
		if p.inputs != nil {
			report = p.inputs.stale
		} else {
			report, err = checkStaleTranslations(contentDir)
		}
		if err != nil {
			p.logf("  WARN: i18n stale check error: %v\n", err)
		} else if report != nil && (report.Stale > 0 || report.Missing > 0) {
			if strictI18nEnabled() {
				return fmt.Errorf("%s", report.Error())
			}
			p.logf("  WARN: stale translations found:\n%s\n", report.Error())
		}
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
		var err error
		if p.pages, err = content.LoadDirWithCache(contentDir, p.opts.ParseCache, nil); err != nil {
			return fmt.Errorf("load content: %w", err)
		}
		if p.data, err = content.LoadDataFiles(filepath.Join(p.opts.SourceDir, "data")); err != nil {
			return fmt.Errorf("load data: %w", err)
		}
	}
	if p.opts.PageFilter != nil {
		filtered := make([]*content.Page, 0, len(p.pages))
		for _, pg := range p.pages {
			if p.opts.PageFilter(pg) {
				filtered = append(filtered, pg)
			}
		}
		p.pages = filtered
	}
	if p.opts.PluginRegistry != nil {
		for _, h := range p.opts.PluginRegistry.All() {
			if hook, ok := h.(Hook); ok {
				var modified []*content.Page
				if err := p.opts.Timings.Measure(p.timingScope, "load content/hook "+hook.Name(), func() (err error) {
					modified, err = hook.OnContentLoaded(context.Background(), p.pages)
					return
				}); err != nil {
					p.logf("  WARN: hook %s OnContentLoaded: %v\n", hook.Name(), err)
				} else if modified != nil {
					p.pages = modified
				}
			}
		}
	}
	return nil
}

func (p *pipeline) renderMarkdownAndTree() error {
	p.scRegistry, p.md = shortcode.NewRegistry(), markdown.NewRenderer(&p.cfg.Markup)
	if p.opts.MarkdownCache != nil {
		var err error
		if p.markupHash, err = markdownConfigDigest(p.cfg.Markup); err != nil {
			return fmt.Errorf("hash markup config: %w", err)
		}
	}
	if p.themeManager != nil {
		if sp, ok := p.themeManager.Active().(theme.ShortcodeProvider); ok {
			for name, h := range sp.Shortcodes() {
				p.scRegistry.Register(name, func(ctx *shortcode.Context) (string, error) {
					return h(pkgplugin.ShortcodeContext{Params: ctx.Params, Inner: ctx.Inner})
				})
			}
		}
	}
	if err := p.opts.Timings.Measure(p.timingScope, "markdown", func() error {
		return runWorkersErr(len(p.pages), p.workerCount(), func(i int) error {
			if p.pages[i].RawContent == "" {
				return nil
			}
			return p.renderPageMarkdown(p.pages[i])
		})
	}); err != nil {
		return err
	}
	return p.opts.Timings.Measure(p.timingScope, "tree + taxonomy", func() error {
		site, err := content.BuildTree(p.pages, p.cfg, p.opts.SourceDir)
		if err != nil {
			return fmt.Errorf("build tree: %w", err)
		}
		site.Data, p.site = p.data, site
		taxonomies, originalCases := taxonomy.BuildAllWithOriginalCase(p.site.Pages)
		converted := make(map[string]content.Taxonomy, len(taxonomies))
		for name, tax := range taxonomies {
			entry := make(content.Taxonomy, len(tax))
			for term, pages := range tax {
				entry[term] = pages
			}
			converted[name] = entry
		}
		p.site.Taxonomies, p.site.TaxonomyOriginalCase = converted, originalCases
		return nil
	})
}

func (p *pipeline) renderPageMarkdown(pg *content.Page) error {
	return renderMarkdownWithCache(pg, p.scRegistry, p.md, nil, p.opts.MarkdownCache, p.markupHash)
}

func renderMarkdownWithCache(pg *content.Page, sc *shortcode.Registry, md *markdown.Renderer, site *content.Site, cache *MarkdownCache, markupHash [sha256.Size]byte) error {
	expanded, err := sc.Expand(pg.RawContent, pg, site)
	if err != nil {
		return fmt.Errorf("shortcode %s: %w", pg.RelPath, err)
	}
	var key markdownKey
	if cache != nil {
		key = markdownContentKey(pg.RawContent, expanded, markupHash)
		if cached, ok := cache.get(key); ok {
			pg.Content, pg.Plain, pg.Summary, pg.WordCount = template.HTML(cached.HTML), cached.Plain, template.HTML(cached.Summary), cached.WordCount
			return nil
		}
	}
	html, err := md.Render(expanded)
	if err != nil {
		return fmt.Errorf("render %s: %w", pg.RelPath, err)
	}
	plain, summary := StripHTMLTagsForSummary(html), html
	if idx := strings.Index(pg.RawContent, "<!--more-->"); idx >= 0 {
		if beforeHTML, err := md.Render(pg.RawContent[:idx]); err == nil {
			summary = beforeHTML
		}
	} else {
		summary = TruncateHTMLToBlockBoundary(html, 120)
	}
	pg.Content, pg.Plain, pg.WordCount, pg.Summary = template.HTML(html), plain, CountWordsInPlain(plain), template.HTML(summary)
	cache.put(key, markdownValue{html, plain, summary, pg.WordCount})
	return nil
}

func markdownContentKey(raw, expanded string, markup [sha256.Size]byte) markdownKey {
	rawHash := sha256.Sum256(unsafe.Slice(unsafe.StringData(raw), len(raw)))
	expandedHash := rawHash
	if expanded != raw {
		expandedHash = sha256.Sum256(unsafe.Slice(unsafe.StringData(expanded), len(expanded)))
	}
	return markdownKey{rawHash, expandedHash, markup}
}

func (p *pipeline) measureVoid(stage string, fn func()) {
	if p.opts.Timings == nil {
		fn()
		return
	}
	start, before := time.Now(), p.pageErrors.Load()+p.extraErrors.Load()
	fn()
	p.opts.Timings.Record(p.timingScope, stage, time.Since(start), p.pageErrors.Load()+p.extraErrors.Load() > before)
}

func sameDir(a, b string) bool {
	absA, errA := filepath.Abs(a)
	absB, errB := filepath.Abs(b)
	return errA == nil && errB == nil && filepath.Clean(absA) == filepath.Clean(absB)
}

func (p *pipeline) setupTemplatesAndWriter() error {
	if p.opts.inPlaceNoClean {
		p.noClean = true
	}
	if !p.noClean && p.cfg.ShouldCleanPublishDir() && !sameDir(p.opts.OutputDir, p.opts.SourceDir) {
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
	p.tmpls = tmpls
	p.i18nBundle = loadI18nBundleFrom(p.opts.SourceDir, DetectThemeName(p.opts.SourceDir), p.cfg.LanguageCode, p.cfg.IsMultiLanguage())
	tmpl.SetI18nBundle(p.i18nBundle)
	p.renderer = tmpl.NewRenderer(tmpls, tmpl.FuncMapWithI18n(p.cfg.BaseURL, p.i18nBundle))
	p.assetRefs = newAssetRefs()
	p.writer = newConfiguredWriter(p.opts.OutputDir, p.cfg, nil, p.assetRefs.record)
	if !p.noClean && p.cfg.ShouldCleanPublishDir() && !sameDir(p.opts.OutputDir, p.opts.SourceDir) {
		p.writer.SetFreshDir(true)
	}
	if p.opts.PluginRegistry != nil {
		var transforms []func(string, string) (string, error)
		for _, h := range p.opts.PluginRegistry.All() {
			if th, ok := h.(pkgplugin.HTMLTransformHook); ok {
				if p.inMemoryHooks == nil {
					p.inMemoryHooks = make(map[string]bool)
				}
				p.inMemoryHooks[h.Name()] = true
				transforms = append(transforms, th.TransformHTML)
			}
		}
		if len(transforms) > 0 {
			p.writer.SetHTMLTransforms(transforms...)
		}
	}
	if p.opts.inPlaceRecord {
		var neverSkip map[string]bool
		if p.opts.PluginRegistry != nil {
			for _, h := range p.opts.PluginRegistry.All() {
				if !p.inMemoryHooks[h.Name()] {
					neverSkip = map[string]bool{".xml": true}
					break
				}
			}
		}
		p.writer.EnableInPlaceIndex(p.opts.inPlacePrev, p.opts.inPlacePrefix, p.opts.inPlaceSkip, neverSkip)
	}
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
	p.cleanupWg.Go(func() { removeDirParallel(trash, min(p.workerCount(), 8)) })
	return nil
}

func removeDirParallel(root string, workers int) {
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) <= 1 || workers <= 1 {
		_ = os.RemoveAll(root)
		return
	}
	// Flatten up to 2 levels when subdirs hold many entries (e.g. posts/ and en/posts/).
	var targets []string
	var collect func(dir string, depth int)
	collect = func(dir string, depth int) {
		es, derr := os.ReadDir(dir)
		if derr != nil {
			targets = append(targets, dir)
			return
		}
		for _, e := range es {
			sub := filepath.Join(dir, e.Name())
			if e.IsDir() && depth < 2 {
				if subEs, serr := os.ReadDir(sub); serr == nil && (len(subEs) > 32 || (depth == 0 && len(subEs) > 2)) {
					collect(sub, depth+1)
					continue
				}
			}
			targets = append(targets, sub)
		}
	}
	collect(root, 0)
	runWorkers(len(targets), workers, func(i int) { _ = os.RemoveAll(targets[i]) })
	_ = os.RemoveAll(root)
}

func (p *pipeline) waitCleanup() { p.cleanupWg.Wait() }

func loadI18nBundleFrom(sourceDir, themeName, lang string, multiLang bool) *i18n.Bundle {
	bundle := i18n.New()
	for _, dir := range []string{filepath.Join(sourceDir, "themes", themeName, "i18n"), filepath.Join(sourceDir, "i18n")} {
		if multiLang && lang != "" {
			if f := filepath.Join(dir, lang+".yaml"); fileStatOK(f) {
				_ = bundle.LoadFile(f)
			}
		} else if fileStatOK(dir) {
			_ = bundle.LoadDir(dir)
		}
	}
	return bundle
}

func fileStatOK(p string) bool { _, err := os.Stat(p); return err == nil }

func (p *pipeline) buildContexts() {
	siteCtx := tmpl.NewSiteContext(p.site, p.cfg)
	siteCtx.AvailableTranslations = p.opts.AvailableTranslations
	lookup := make(map[*content.Page]*tmpl.Context, len(p.site.Pages))
	for _, pg := range p.site.Pages {
		lookup[pg] = tmpl.NewContext(pg, siteCtx, p.cfg)
	}
	for _, pg := range p.site.Pages {
		if ctx := lookup[pg]; ctx != nil {
			tmpl.LinkPageRelationships(ctx, pg, lookup, p.opts.IncludeDrafts)
			if pg.Kind == "section" || pg.Kind == "home" {
				ctx.Data = &tmpl.DataAccessor{Pages: ctx.RegularPages}
			}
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
	var renderedCount atomic.Int64
	runWorkers(len(p.site.Pages), p.workerCount(), func(i int) {
		pg := p.site.Pages[i]
		tmplName, ctx := ResolveTemplateName(p.tmpls, pg), p.lookup[pg]
		if !p.shouldRender(pg) || tmplName == "" || ctx == nil {
			return
		}
		written, err := renderLeafOutputs(p.renderer, p.writer, p.opts, p.cfg, tmplName, ctx, pg, nil)
		if len(written) > 0 {
			renderedCount.Add(1)
		}
		if err != nil {
			p.logf("  WARN: render/write %s: %v\n", pg.RelPath, err)
			p.pageErrors.Add(1)
			if len(written) == 0 {
				return
			}
		}
		if pg.Kind == "home" || pg.Kind == "section" {
			p.renderTo(ResolveRSSOutput(pg), ctx, strings.TrimPrefix(strings.TrimSuffix(pg.URL, "/")+"/index.xml", "/"), "render RSS "+pg.URL)
		}
		if p.opts.PluginRegistry != nil {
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
	})
	p.result.PagesRendered, p.result.Errors = int(renderedCount.Load()), int(p.pageErrors.Load())
}

func (p *pipeline) renderSinglePage(pg *content.Page) (string, error) {
	tmplName := ResolveTemplateName(p.tmpls, pg)
	if !p.shouldRender(pg) || tmplName == "" {
		return "", nil
	}
	ctx := p.lookup[pg]
	if ctx == nil {
		return "", fmt.Errorf("renderSinglePage: no context for %s", pg.URL)
	}
	if pg.Kind == "section" || pg.Kind == "home" {
		ctx.Data = &tmpl.DataAccessor{Pages: ctx.RegularPages}
	}
	return p.renderer.Render(tmplName, ctx)
}

func (p *pipeline) renderFeedsAndSpecials() {
	hc := FindHomeContext(p.lookup, p.site)
	var searchHC *tmpl.Context
	if hc != nil {
		cp := *hc
		cp.Scratch = tmpl.NewScratch()
		searchHC = &cp
	}
	p.renderFeedsAndSpecialsWith(hc, searchHC, nil)
}

func (p *pipeline) hasTaxonomyPathCollision() bool {
	for _, pg := range p.site.Pages {
		if strings.HasPrefix(pg.URL, "/tags/") || strings.HasPrefix(pg.URL, "/categories/") {
			return true
		}
	}
	return false
}

func (p *pipeline) renderFeedsAndSpecialsWith(homeCtx, searchHomeCtx *tmpl.Context, pagesDone <-chan struct{}) {
	waitCollision := func() {
		if pagesDone != nil && p.hasTaxonomyPathCollision() {
			<-pagesDone
		}
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		p.measureVoid("feeds/taxonomy", func() {
			waitCollision()
			taxCtx := BuildTaxonomyContext(p.siteCtx, p.lookup, p.site, p.cfg)
			if taxCtx == nil {
				return
			}
			p.renderTo("_default/terms.html", taxCtx, "tags/index.html", "terms")
			p.renderTo("_default/rss.xml", taxCtx, "tags/index.xml", "")
			if p.tmpls.Lookup("_default/list.html") != nil {
				runWorkers(len(taxCtx.DataTerms), p.workerCount(), func(i int) {
					term := taxCtx.DataTerms[i]
					termCtx, slug := BuildTermContext(p.siteCtx, p.lookup, p.site, p.cfg, term.Name, term.Pages), URLEscape(term.Name)
					p.renderTo("_default/list.html", termCtx, "tags/"+slug+"/index.html", "")
					p.renderTo("_default/rss.xml", termCtx, "tags/"+slug+"/index.xml", "")
				})
			}
		})
	})
	wg.Go(func() {
		p.measureVoid("feeds/empty categories", func() {
			waitCollision()
			catCtx := BuildEmptyTaxonomyContext(p.siteCtx, "Categories", "categories")
			p.renderTo("_default/terms.html", catCtx, "categories/index.html", "")
			p.renderTo("_default/rss.xml", catCtx, "categories/index.xml", "")
		})
		p.measureVoid("feeds/404", func() {
			if p.tmpls.Lookup("404.html") != nil {
				perm := p.siteCtx.BaseURL + "404.html"
				p.renderTo("404.html", &tmpl.Context{
					Kind: "404", Title: "404 Page not found", Site: p.siteCtx, Data: p.siteCtx.Data,
					Scratch: tmpl.NewScratch(), RelPermalink: "/404.html", Permalink: perm,
					OutputFormats: tmpl.HTMLOnlyOutputFormats(perm, "/404.html"),
				}, "404.html", "")
			}
		})
	})
	wg.Go(func() {
		p.measureVoid("feeds/paginated home", func() {
			if homeCtx == nil {
				return
			}
			mainPageItems, pageSize := FilterMainSections(p.siteCtx.RegularPages, p.cfg.Params.MainSections), p.cfg.Paginate
			if pageSize <= 0 {
				pageSize = 10
			}
			totalPages := (len(mainPageItems) + pageSize - 1) / pageSize
			redirect := fmt.Sprintf(`<!doctype html><html lang=%s><head><title>%s</title><link rel=canonical href=%s><meta charset=utf-8><meta http-equiv=refresh content="0; url=%s"></head></html>`,
				p.cfg.LanguageCode, p.cfg.BaseURL, p.cfg.BaseURL, p.cfg.BaseURL)
			_ = p.writer.WriteBytesPath("page/1/index.html", []byte(redirect))
			if totalPages >= 2 {
				runWorkers(totalPages-1, p.workerCount(), func(idx int) {
					p.renderTo("index.html", CloneContextForPagination(homeCtx, mainPageItems, pageSize, idx+2, totalPages), fmt.Sprintf("page/%d/index.html", idx+2), "")
				})
			}
		})
	})
	wg.Go(func() {
		p.measureVoid("feeds/sitemap", func() {
			p.renderTo("_default/sitemap.xml", BuildSitemapContext(p.siteCtx, p.lookup, p.site, p.cfg), "sitemap.xml", "sitemap")
		})
	})
	wg.Go(func() {
		p.measureVoid("feeds/search index", func() {
			if searchHomeCtx != nil {
				p.renderTo("_default/index.searchindex.json", searchHomeCtx, "search.json", "search")
			}
		})
	})
	wg.Go(func() {
		p.measureVoid("feeds/ai outputs", func() {
			if p.cfg.AI.LlmsTxt && output.GenerateLlmsTxtWith(p.writer.WriteBytesPath, p.opts.SourceDir, p.cfg) != nil {
				p.extraErrors.Add(1)
			}
			if p.cfg.AI.ContentAPI && output.GenerateContentAPIWith(p.writer.WriteBytesPath, p.site, p.cfg, false, p.opts.IncludeFuture, p.opts.IncludeExpired, p.now) != nil {
				p.extraErrors.Add(1)
			}
		})
	})
	wg.Wait()
}

func (p *pipeline) renderTo(tmplName string, ctx *tmpl.Context, rel, warnLabel string) {
	if p.tmpls.Lookup(tmplName) == nil {
		return
	}
	html, err := p.renderer.Render(tmplName, ctx)
	if err != nil || p.writer.Write(rel, html) != nil {
		p.extraErrors.Add(1)
		if warnLabel != "" && err != nil {
			p.logf("  WARN: %s: %v\n", warnLabel, err)
		}
	}
}

func (p *pipeline) staticCanOverlap() bool {
	// Overlap CopyStatic with renderPages when no static file can collide with rendered HTML/XML/JSON
	// and no plugin requires post-write HTML transforms on static HTML files.
	checkDir := func(dir string) bool {
		if !fileStatOK(dir) {
			return true
		}
		ok := true
		_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			ext := strings.ToLower(filepath.Ext(d.Name()))
			if ext == ".html" || ext == ".htm" || ext == ".xml" || ext == ".json" {
				ok = false
				return filepath.SkipAll
			}
			return nil
		})
		return ok
	}
	if themeName := DetectThemeName(p.opts.SourceDir); themeName != "" {
		if !checkDir(filepath.Join(p.opts.SourceDir, "themes", themeName, "static")) {
			return false
		}
	}
	return checkDir(filepath.Join(p.opts.SourceDir, "static"))
}

func (p *pipeline) copyStaticAndFinalize() error {
	if !p.staticCopied {
		p.measureVoid("static copy", p.copyStatic)
	}
	p.result.Errors += int(p.extraErrors.Load())
	p.result.FilesWritten, p.result.BytesWritten = p.writer.Stats()
	p.logf("Build complete.\n")
	p.runOnOutputWritten()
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
			_ = p.writer.CopyStatic(themeStatic, nil)
		}
	}
	p.writeThemePluginAssets()
	projectStatic, excludes := filepath.Join(p.opts.SourceDir, "static"), append([]string{}, p.opts.StaticExclude...)
	if p.opts.StaticRoot != "" {
		excludes = append(excludes, strings.Trim(filepath.ToSlash(p.opts.StaticRoot), "/")+"/")
	}
	if p.writer.CopyStatic(projectStatic, excludes) != nil {
		p.extraErrors.Add(1)
	}
	if p.opts.StaticRoot != "" && p.writer.CopyStatic(filepath.Join(projectStatic, p.opts.StaticRoot), nil) != nil {
		p.extraErrors.Add(1)
	}
}

func (p *pipeline) writeThemePluginAssets() {
	if p.themeManager == nil {
		return
	}
	if tp, name := p.themeManager.Active(), p.themeManager.ActiveName(); tp != nil && name != "" && tp.Assets() != nil {
		assets, base := tp.Assets(), "theme/"+name
		_ = fs.WalkDir(assets, ".", func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			if data, err := fs.ReadFile(assets, path); err == nil {
				return p.writer.WriteBytesPath(base+"/"+path, data)
			}
			return nil
		})
	}
}

func NonIncrementalOutputPlugin(reg *plugin.Registry) string {
	if reg == nil {
		return ""
	}
	for _, h := range reg.All() {
		if _, ok := h.(pkgplugin.IncrementalPostBuildHook); ok {
			continue
		}
		if _, ok := h.(interface {
			OnOutputWritten(context.Context, string) error
		}); ok {
			return h.Name()
		}
	}
	return ""
}

func (p *pipeline) outputHasFile(rel string) bool {
	info, err := os.Stat(filepath.Join(p.opts.OutputDir, filepath.FromSlash(rel)))
	return err == nil && !info.IsDir()
}

func loadBuildInputs(sourceDir string, cfg *config.Config, timings *Timings) (*buildInputs, error) {
	return loadBuildInputsWithCache(sourceDir, cfg, timings, nil)
}

func loadBuildInputsWithCache(sourceDir string, cfg *config.Config, timings *Timings, parseCache *content.ParseCache) (*buildInputs, error) {
	in, contentDir := &buildInputs{}, filepath.Join(sourceDir, "content")
	var snap *staleTranslationSnapshot
	var observe func(string, []byte)
	if cfg.IsMultiLanguage() {
		snap = newStaleTranslationSnapshot()
		observe = snap.observe
	}
	var contentErr, dataErr error
	var wg sync.WaitGroup
	wg.Go(func() {
		contentErr = timings.Measure("multi", "shared input preparation/content", func() (err error) {
			in.pages, err = content.LoadDirWithCache(contentDir, parseCache, observe)
			return
		})
	})
	wg.Go(func() {
		dataErr = timings.Measure("multi", "shared input preparation/data", func() (err error) {
			in.data, err = content.LoadDataFiles(filepath.Join(sourceDir, "data"))
			return
		})
	})
	wg.Go(func() {
		srcAbs := canonicalAbs(sourceDir)
		staticAbs := filepath.Join(srcAbs, "static")
		walkStamps(srcAbs, staticAbs, &in.staticDirs, nil, false)
		if len(in.staticDirs) > 0 {
			walkStamps(staticAbs, staticAbs, nil, &in.staticFiles, false)
		}
	})
	wg.Wait()
	if contentErr != nil {
		return nil, fmt.Errorf("load content: %w", contentErr)
	}
	if dataErr != nil {
		return nil, fmt.Errorf("load data: %w", dataErr)
	}
	if snap != nil {
		_ = timings.Measure("multi", "shared input preparation/stale check", func() error { in.stale = snap.report(contentDir); return nil })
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

func cloneInputMap[K comparable](m map[K]interface{}) map[K]interface{} {
	out := make(map[K]interface{}, len(m))
	for k, val := range m {
		out[k] = cloneInputData(val)
	}
	return out
}

func cloneInputData(v interface{}) interface{} {
	switch x := v.(type) {
	case map[string]interface{}:
		return cloneInputMap(x)
	case map[interface{}]interface{}:
		return cloneInputMap(x)
	case []interface{}:
		out := make([]interface{}, len(x))
		for i, val := range x {
			out[i] = cloneInputData(val)
		}
		return out
	}
	return v
}

func availableTranslationsFromPages(pages []*content.Page, cfg *config.Config) map[string]map[string]bool {
	out, defCode, langs := map[string]map[string]bool{}, cfg.DefaultLanguageCode(), cfg.SortedLanguages()
	for _, p := range pages {
		if p.Draft || p.Build.Render == "never" {
			continue
		}
		if out[p.RelPath] == nil {
			out[p.RelPath] = map[string]bool{}
		}
		lang := p.Language
		if lang == "" {
			lang = defCode
		}
		out[p.RelPath][lang] = true
		if lang == defCode && !strings.HasPrefix(filepath.Base(p.RelPath), "_index.") {
			top := config.TopSection(p.RelPath)
			for _, entry := range langs {
				if entry.Code != defCode && slices.Contains(entry.Lang.NeutralSections, top) {
					out[p.RelPath][entry.Code] = true
				}
			}
		}
	}
	return out
}
