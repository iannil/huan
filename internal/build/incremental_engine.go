package build

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"text/template/parse"
	"time"

	"github.com/iannil/huan/internal/config"
	"github.com/iannil/huan/internal/content"
	"github.com/iannil/huan/internal/i18n"
	"github.com/iannil/huan/internal/image"
	"github.com/iannil/huan/internal/markdown"
	"github.com/iannil/huan/internal/output"
	"github.com/iannil/huan/internal/plugin"
	"github.com/iannil/huan/internal/shortcode"
	"github.com/iannil/huan/internal/taxonomy"
	tmpl "github.com/iannil/huan/internal/template"
	"github.com/iannil/huan/internal/theme"
	pkgplugin "github.com/iannil/huan/pkg/plugin"
)

type templateDepKind uint8

const (
	depNone templateDepKind = iota
	depSectionSiblings
	depSitePages

	maxSiteDepLeafIncremental = 64
)

type (
	IncrementalRebuildResult struct {
		Mode, Reason               string
		WrittenFiles, AffectedURLs []string
		Duration                   time.Duration
	}
	sectionAPICache struct {
		idxByPage map[*content.Page]int
		itemJSON  [][]byte
	}
	langSubEngine struct {
		code, urlPrefix, staticRoot string
		isDefault                   bool
		engine                      *IncrementalEngine
	}
	parsedChange struct {
		oldPg, newPg *content.Page
		rawData      []byte
	}
	staticChange      struct{ abs, destRel string }
	IncrementalEngine struct {
		mu                                                                         sync.Mutex
		opts                                                                       Options
		ready, canInc, hasSearchTmpl, isMultiLang, hasNonLeafSiteDep, listUsesBody bool
		disableReason, srcAbs, contentAbs, staticAbs                               string
		cfg, masterCfg                                                             *config.Config
		langEngines                                                                []*langSubEngine
		available                                                                  map[string]map[string]bool
		now                                                                        time.Time
		tmpls                                                                      *template.Template
		renderer                                                                   *tmpl.Renderer
		i18nBundle                                                                 *i18n.Bundle
		scRegistry                                                                 *shortcode.Registry
		md                                                                         *markdown.Renderer
		writer                                                                     *output.Writer
		site                                                                       *content.Site
		siteCtx                                                                    *tmpl.SiteContext
		lookup                                                                     map[*content.Page]*tmpl.Context
		tagPages                                                                   map[string]tmpl.PageSlice
		pagesByAbs                                                                 map[string]*content.Page
		homeCtx                                                                    *tmpl.Context
		mainPageItems                                                              tmpl.PageSlice
		apiCache                                                                   map[string]*sectionAPICache
		tmplDeps                                                                   map[string]templateDepKind
		staticDestSet                                                              map[string]bool
		siteDepLeafPages                                                           []*content.Page
	}
)

func NewIncrementalEngine(opts Options) *IncrementalEngine { return &IncrementalEngine{opts: opts} }

func (e *IncrementalEngine) FullBuild() (*Result, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.fullBuildLocked()
}

func (e *IncrementalEngine) fullBuildLocked() (*Result, error) {
	e.ready, e.canInc, e.isMultiLang, e.disableReason, e.langEngines = false, false, false, "", nil
	cfg, err := config.Load(e.opts.SourceDir)
	if err != nil {
		return nil, err
	}
	opts := e.opts
	opts.Engine = nil
	if cfg.IsMultiLanguage() {
		ms, masterCfg, subs, avail, err := buildMultiSite(opts, true)
		if err != nil {
			return nil, err
		}
		e.captureMultiLangLocked(masterCfg, opts, subs, avail)
		res := &Result{Duration: ms.TotalDuration}
		for _, lr := range ms.PerLanguage {
			if lr.Result != nil {
				res.PagesRendered += lr.Result.PagesRendered
				res.FilesWritten += lr.Result.FilesWritten
				res.BytesWritten += lr.Result.BytesWritten
				res.Errors += lr.Result.Errors
			}
		}
		return res, nil
	}
	opts.CfgOverride = cfg
	p, err := runBuildPipeline(opts, nil)
	if err != nil {
		if p != nil {
			return p.result, err
		}
		return nil, err
	}
	e.capturePipelineLocked(p)
	return p.result, nil
}

func (e *IncrementalEngine) Reset() {
	if e == nil {
		return
	}
	e.mu.Lock()
	e.ready, e.canInc, e.isMultiLang, e.disableReason = false, false, false, "reset"
	for _, ls := range e.langEngines {
		ls.engine.Reset()
	}
	e.langEngines = nil
	e.mu.Unlock()
}

func newConfiguredWriter(outDir string, cfg *config.Config, minifyOverride *bool, onRewrite func(string)) *output.Writer {
	minify := cfg.Minify
	if minifyOverride != nil {
		minify = *minifyOverride
	}
	w := output.NewWriter(outDir)
	if minify {
		w = output.NewWriterWithMinify(outDir)
	}
	w.SetCanonify(output.CanonifyOptions{BaseURL: cfg.BaseURL, OnRewrite: onRewrite})
	return w
}

func langOutputDir(baseDir string, isDefault bool, urlPrefix string) string {
	if isDefault || urlPrefix == "" {
		return baseDir
	}
	return filepath.Join(baseDir, filepath.FromSlash(urlPrefix))
}

func (e *IncrementalEngine) RebindOutputDir(outDir string) {
	if e == nil || outDir == "" {
		return
	}
	e.mu.Lock()
	e.opts.OutputDir = outDir
	if e.isMultiLang {
		for _, ls := range e.langEngines {
			ls.engine.RebindOutputDir(langOutputDir(outDir, ls.isDefault, ls.urlPrefix))
		}
	} else if e.cfg != nil {
		e.writer = newConfiguredWriter(outDir, e.cfg, e.opts.MinifyOverride, nil)
	}
	e.mu.Unlock()
}

func incrementalDisableReason(opts Options, th theme.ThemeHooks) string {
	if th != nil {
		return "theme_hooks"
	}
	if NonIncrementalOutputPlugin(opts.PluginRegistry) != "" {
		return "non_incremental_hook"
	}
	if opts.PluginRegistry != nil {
		for _, h := range opts.PluginRegistry.All() {
			if _, ok := h.(Hook); ok {
				return "build_hook_plugin"
			}
		}
		if len(plugin.Find[image.ImageProcessor](opts.PluginRegistry)) > 0 {
			return "image_processor"
		}
	}
	return ""
}

func runIncrementalPostChecks(opts Options, written []string, refs *assetRefs) error {
	if len(written) > 0 && opts.PluginRegistry != nil {
		sort.Strings(written)
		delta := pkgplugin.OutputDelta{Changed: written}
		for _, h := range opts.PluginRegistry.All() {
			if ih, ok := h.(pkgplugin.IncrementalPostBuildHook); ok {
				if _, err := ih.ProcessOutput(context.Background(), opts.OutputDir, delta); err != nil {
					return err
				}
			}
		}
	}
	if refs != nil {
		if missing := refs.findMissing(func(rel string) bool {
			info, err := os.Stat(filepath.Join(opts.OutputDir, filepath.FromSlash(rel)))
			return err == nil && !info.IsDir()
		}); len(missing) > 0 {
			return fmt.Errorf("asset check failed: %d referenced asset(s) missing from %s (first: %s)", len(missing), opts.OutputDir, missing[0])
		}
	}
	return nil
}

func (e *IncrementalEngine) captureMultiLang(masterCfg *config.Config, opts Options, subs []*langSubEngine, available map[string]map[string]bool) {
	if e != nil {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.captureMultiLangLocked(masterCfg, opts, subs, available)
	}
}

func (e *IncrementalEngine) captureMultiLangLocked(masterCfg *config.Config, opts Options, subs []*langSubEngine, available map[string]map[string]bool) {
	e.ready, e.canInc, e.isMultiLang, e.disableReason, e.langEngines = false, false, true, "", nil
	e.opts, e.masterCfg, e.available = opts, masterCfg, available
	e.opts.Engine = nil
	e.srcAbs = canonicalAbs(opts.SourceDir)
	e.contentAbs, e.staticAbs = filepath.Join(e.srcAbs, "content"), filepath.Join(e.srcAbs, "static")
	if len(subs) == 0 {
		e.disableReason = "no_languages"
		return
	}
	for _, ls := range subs {
		ls.engine.mu.Lock()
		ok, reason := ls.engine.ready && ls.engine.canInc, ls.engine.disableReason
		ls.engine.mu.Unlock()
		if !ok {
			e.disableReason = cmp.Or(reason, "sub_engine_not_ready")
			return
		}
	}
	e.langEngines, e.ready, e.canInc = subs, true, true
}

func (e *IncrementalEngine) capturePipeline(p *pipeline) {
	if e != nil && p != nil {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.opts = p.opts
		e.opts.Engine = nil
		e.capturePipelineLocked(p)
	}
}

func (e *IncrementalEngine) capturePipelineLocked(p *pipeline) {
	e.ready, e.canInc, e.disableReason = false, false, ""
	if p.result.Errors > 0 || p.writer.Failures() > 0 {
		e.disableReason = "build_errors"
		return
	}
	if reason := incrementalDisableReason(p.opts, p.themeHooks()); reason != "" {
		e.disableReason = reason
		return
	}
	e.srcAbs = canonicalAbs(p.opts.SourceDir)
	e.contentAbs, e.staticAbs = filepath.Join(e.srcAbs, "content"), filepath.Join(e.srcAbs, "static")
	e.cfg, e.now, e.tmpls, e.renderer = p.cfg, p.now, p.tmpls, p.renderer
	e.i18nBundle, e.scRegistry, e.md = p.i18nBundle, p.scRegistry, p.md
	e.writer = newConfiguredWriter(p.opts.OutputDir, p.cfg, p.opts.MinifyOverride, nil)
	e.site, e.siteCtx, e.lookup = p.site, p.siteCtx, p.lookup
	e.hasSearchTmpl = p.tmpls.Lookup("_default/index.searchindex.json") != nil
	e.tagPages = make(map[string]tmpl.PageSlice, len(p.site.Taxonomies["tags"]))
	for term, pages := range p.site.Taxonomies["tags"] {
		for _, pg := range pages {
			if c := p.lookup[pg]; c != nil {
				e.tagPages[term] = append(e.tagPages[term], c)
			}
		}
	}
	e.pagesByAbs = make(map[string]*content.Page, len(p.site.Pages))
	e.tmplDeps, e.listUsesBody = analyzeTemplateDeps(e.tmpls)
	e.hasNonLeafSiteDep = hasNonLeafSiteDep(e.tmplDeps)
	e.siteDepLeafPages = nil
	for _, pg := range e.site.Pages {
		if pg.FilePath != "" {
			e.pagesByAbs[canonicalAbs(pg.FilePath)] = pg
		}
		if pg.Kind == "page" && e.pageRenderable(pg, e.now) {
			if tm := ResolveTemplateName(e.tmpls, pg); tm != "" && e.tmplDeps[tm] == depSitePages {
				e.siteDepLeafPages = append(e.siteDepLeafPages, pg)
			}
		}
	}
	e.homeCtx, e.mainPageItems, e.apiCache = FindHomeContext(p.lookup, p.site), nil, nil
	if e.homeCtx != nil {
		e.mainPageItems = FilterMainSections(e.siteCtx.RegularPages, e.cfg.Params.MainSections)
	}
	if e.cfg.AI.ContentAPI {
		e.apiCache = buildSectionAPICaches(e.site, e.cfg, false, e.opts.IncludeFuture, e.opts.IncludeExpired, e.now)
	}
	e.staticDestSet = map[string]bool{}
	if files, err := expectedStaticFiles(e.srcAbs, e.opts.StaticRoot, e.opts.StaticExclude); err == nil {
		for _, f := range files {
			e.staticDestSet[strings.TrimPrefix(f, "/")] = true
		}
	}
	e.ready, e.canInc = true, true
}

func (e *IncrementalEngine) pageRenderable(pg *content.Page, now time.Time) bool {
	return pagePublishable(pg, e.opts.IncludeDrafts, e.opts.IncludeFuture, e.opts.IncludeExpired, now) && pg.Build.Render != "never"
}

func (e *IncrementalEngine) RenderPageJIT(pageURL string) (string, error) {
	if e == nil {
		return "", fmt.Errorf("JIT: engine not initialized")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.ready || e.site == nil || e.renderer == nil {
		return "", fmt.Errorf("JIT: engine not ready")
	}
	want := "/"
	if trimmed := strings.Trim(pageURL, "/"); trimmed != "" {
		want = "/" + trimmed + "/"
	}
	for _, pg := range e.site.Pages {
		if pg.URL != want && pg.URL != pageURL {
			continue
		}
		if !e.pageRenderable(pg, time.Now()) {
			return "", fmt.Errorf("JIT: page not publishable: %s", pageURL)
		}
		ctx, tmplName := e.lookup[pg], ResolveTemplateName(e.tmpls, pg)
		if ctx == nil || tmplName == "" {
			return "", fmt.Errorf("JIT: no template for %s", pageURL)
		}
		cp := *ctx
		cp.Scratch = tmpl.NewScratch()
		html, err := e.renderer.Render(tmplName, &cp)
		if err != nil {
			return "", fmt.Errorf("JIT render %s: %w", pageURL, err)
		}
		return maybeInjectLiveReload(html, e.opts), nil
	}
	return "", fmt.Errorf("JIT: page not found: %s", pageURL)
}

func (e *IncrementalEngine) TryIncremental(changedPaths []string) (bool, IncrementalRebuildResult, error) {
	if e == nil {
		return false, IncrementalRebuildResult{Reason: "nil_engine"}, nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.tryIncrementalLocked(changedPaths)
}

func (e *IncrementalEngine) Rebuild(changedPaths []string) (IncrementalRebuildResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	start := time.Now()
	if handled, res, err := e.tryIncrementalLocked(changedPaths); handled {
		return res, err
	} else {
		_, ferr := e.fullBuildLocked()
		return IncrementalRebuildResult{Mode: "full", Reason: res.Reason, Duration: time.Since(start)}, ferr
	}
}

func (e *IncrementalEngine) resolveChangedPath(raw string, targets []*langSubEngine) string {
	if filepath.IsAbs(raw) {
		return canonicalAbs(raw)
	}
	for _, base := range []string{e.srcAbs, e.contentAbs} {
		if base == "" {
			continue
		}
		cand := canonicalAbs(filepath.Join(base, raw))
		for _, ls := range targets {
			if _, ok := ls.engine.pagesByAbs[cand]; ok {
				return cand
			}
		}
		if base == e.srcAbs {
			if _, ok := relUnderDir(e.staticAbs, cand); ok {
				return cand
			}
		}
	}
	return canonicalAbs(raw)
}

func (e *IncrementalEngine) tryIncrementalLocked(changedPaths []string) (bool, IncrementalRebuildResult, error) {
	start := time.Now()
	fallback := func(reason string) (bool, IncrementalRebuildResult, error) {
		return false, IncrementalRebuildResult{Reason: reason, Duration: time.Since(start)}, nil
	}
	incErr := func(err error, written, urls []string) (bool, IncrementalRebuildResult, error) {
		return true, IncrementalRebuildResult{Mode: "incremental", WrittenFiles: written, AffectedURLs: urls, Duration: time.Since(start)}, err
	}
	if !e.ready || !e.canInc {
		return fallback(cmp.Or(e.disableReason, "not_initialized"))
	}
	if len(changedPaths) == 0 || len(changedPaths) > 32 {
		return fallback("batch_size")
	}
	targets := e.langEngines
	if !e.isMultiLang {
		targets = []*langSubEngine{{isDefault: true, engine: e}}
	}
	n := len(targets)
	langContent, langStatic, seen := make([][]*content.Page, n), make([][]staticChange, n), map[string]bool{}
	for _, raw := range changedPaths {
		abs := e.resolveChangedPath(raw, targets)
		if seen[abs] {
			continue
		}
		seen[abs] = true
		claimed := false
		for i, ls := range targets {
			if pg, ok := ls.engine.pagesByAbs[abs]; ok {
				if (e.isMultiLang && strictI18nEnabled()) || pg.Kind != "page" {
					return fallback("non_incremental_page")
				}
				langContent[i], claimed = append(langContent[i], pg), true
			}
		}
		if !claimed {
			if rel, ok := relUnderDir(e.staticAbs, abs); ok {
				if info, err := os.Stat(abs); err == nil && info.Mode().IsRegular() {
					for i, ls := range targets {
						if destRel, ok := ls.engine.staticDestRel(filepath.ToSlash(rel)); ok {
							langStatic[i], claimed = append(langStatic[i], staticChange{abs, destRel}), true
						}
					}
				}
			}
		}
		if !claimed {
			return fallback("non_incremental_path")
		}
	}
	withSub := func(eng *IncrementalEngine, fn func()) {
		if e.isMultiLang {
			eng.mu.Lock()
			defer eng.mu.Unlock()
		}
		fn()
	}
	langParsed := make([][]parsedChange, n)
	for i, ls := range targets {
		if len(langContent[i]) == 0 {
			continue
		}
		var reason string
		var err error
		withSub(ls.engine, func() { langParsed[i], reason, err = ls.engine.validateContentChangesLocked(langContent[i]) })
		if err != nil {
			return incErr(err, nil, nil)
		}
		if reason != "" {
			return fallback(reason)
		}
	}
	var written, affectedURLs []string
	for i, ls := range targets {
		if len(langParsed[i]) == 0 && len(langStatic[i]) == 0 {
			continue
		}
		var handled bool
		var subRes IncrementalRebuildResult
		var err error
		withSub(ls.engine, func() { handled, subRes, err = ls.engine.applyIncrementalLocked(start, langParsed[i], langStatic[i]) })
		if !handled {
			if e.isMultiLang {
				e.ready = false
			}
			return fallback(subRes.Reason)
		}
		prefix := ""
		if !ls.isDefault && ls.urlPrefix != "" {
			prefix = ls.urlPrefix
		}
		for _, f := range subRes.WrittenFiles {
			if prefix != "" {
				f = prefix + "/" + f
			}
			written = append(written, f)
		}
		for _, u := range subRes.AffectedURLs {
			if prefix != "" {
				u = "/" + prefix + u
			}
			affectedURLs = append(affectedURLs, u)
		}
		if err != nil {
			if e.isMultiLang {
				e.ready = false
			}
			return incErr(err, written, affectedURLs)
		}
	}
	return true, IncrementalRebuildResult{Mode: "incremental", WrittenFiles: written, AffectedURLs: affectedURLs, Duration: time.Since(start)}, nil
}

func (e *IncrementalEngine) validateContentChangesLocked(contentFiles []*content.Page) ([]parsedChange, string, error) {
	parsed, titleChanges := make([]parsedChange, 0, len(contentFiles)), 0
	for _, oldPg := range contentFiles {
		data, err := os.ReadFile(oldPg.FilePath)
		if err != nil {
			return nil, "deleted_or_unreadable", nil
		}
		newPg, err := content.LoadPageFromFrontmatterData(data, oldPg.RelPath)
		if err != nil {
			return nil, "", err
		}
		if !metadataTopologyEqual(oldPg, newPg) {
			return nil, "metadata_changed", nil
		}
		if newPg.Title != oldPg.Title {
			titleChanges++
			if titleChanges > 1 || !e.sortOrderStableOnTitleChange(oldPg, newPg.Title) {
				return nil, "title_or_order_changed", nil
			}
		}
		if (newPg.Title != oldPg.Title || newPg.Description != oldPg.Description) && (e.hasNonLeafSiteDep || len(e.siteDepLeafPages) > maxSiteDepLeafIncremental) {
			return nil, "site_pages_template_dep", nil
		}
		if e.staticDestSet[strings.TrimPrefix(output.URLToFilePath(oldPg.URL, ""), "/")] {
			return nil, "static_shadow", nil
		}
		parsed = append(parsed, parsedChange{oldPg, newPg, data})
	}
	return parsed, "", nil
}

func dedupStrings(in []string) []string {
	seen, out := make(map[string]bool, len(in)), in[:0]
	for _, s := range in {
		if s != "" && !seen[s] {
			seen[s], out = true, append(out, s)
		}
	}
	return out
}

func (e *IncrementalEngine) applyIncrementalLocked(start time.Time, parsed []parsedChange, staticFiles []staticChange) (bool, IncrementalRebuildResult, error) {
	defer func() {
		if r := recover(); r != nil {
			e.ready = false
			panic(r)
		}
	}()
	fallback := func(reason string) (bool, IncrementalRebuildResult, error) {
		return false, IncrementalRebuildResult{Reason: reason, Duration: time.Since(start)}, nil
	}
	incErr := func(err error, written, urls []string) (bool, IncrementalRebuildResult, error) {
		e.ready = false
		return true, IncrementalRebuildResult{Mode: "incremental", WrittenFiles: written, AffectedURLs: urls, Duration: time.Since(start)}, err
	}

	var refs *assetRefs
	if e.cfg != nil && !assetCheckDisabled() {
		refs = newAssetRefs()
		e.writer.SetCanonify(output.CanonifyOptions{BaseURL: e.cfg.BaseURL, OnRewrite: refs.record})
	}
	var writeMu sync.Mutex
	var written, affectedURLs []string
	recWritten := func(rels ...string) {
		writeMu.Lock()
		for _, rel := range rels {
			written = append(written, strings.TrimPrefix(filepath.ToSlash(rel), "/"))
		}
		writeMu.Unlock()
	}
	renderWrite := func(tmplName string, ctx *tmpl.Context, rel string, injectLR bool) error {
		html, err := e.renderer.Render(tmplName, ctx)
		if err != nil {
			return err
		}
		if injectLR {
			html = maybeInjectLiveReload(html, e.opts)
		}
		if err := e.writer.Write(rel, html); err != nil {
			return err
		}
		recWritten(rel)
		return nil
	}

	for _, sf := range staticFiles {
		data, err := os.ReadFile(sf.abs)
		if err != nil {
			return fallback("static_read_error")
		}
		if err := e.writer.WriteBytesPath(sf.destRel, data); err != nil {
			return incErr(err, nil, nil)
		}
		recWritten(sf.destRel)
	}

	needHomeRSS, needSearch := false, false
	dirtySections, dirtyHomePages := map[*content.Page]bool{}, map[int]bool{}
	dirtyTags, dirtyAPISections := map[string]bool{}, map[string]bool{}
	dirtyLeafPages, updatedPages := map[*content.Page]bool{}, make(map[*content.Page]bool, len(parsed))
	for _, ch := range parsed {
		updatedPages[ch.oldPg] = true
	}
	pageSize := e.cfg.Paginate
	if pageSize <= 0 {
		pageSize = 10
	}

	for _, ch := range parsed {
		pg, ctx := ch.oldPg, e.lookup[ch.oldPg]
		if ctx == nil {
			e.ready = false
			return fallback("missing_context")
		}
		oldTitle, oldDesc, oldSummary, oldPlain := pg.Title, pg.Description, pg.Summary, pg.Plain
		pg.Title, pg.Description, pg.RawContent = ch.newPg.Title, ch.newPg.Description, ch.newPg.RawContent
		if err := renderMarkdownFields(pg, e.scRegistry, e.md, e.site); err != nil {
			return incErr(err, nil, nil)
		}
		pg.Version++
		ctx.Title, ctx.Description, ctx.Content, ctx.RawContent = pg.Title, pg.Description, pg.Content, pg.RawContent
		ctx.Plain, ctx.WordCount, ctx.Summary = pg.Plain, pg.WordCount, pg.Summary
		ctx.ReadingTime = (pg.WordCount + 199) / 200
		if ctx.ReadingTime < 1 && pg.WordCount > 0 {
			ctx.ReadingTime = 1
		}
		if ctx.Params != nil {
			ctx.Params["title"], ctx.Params["description"] = pg.Title, pg.Description
		}
		if pg.Title != oldTitle && e.siteCtx != nil {
			for _, tax := range e.siteCtx.Taxonomies {
				for _, pages := range tax {
					for _, c := range pages {
						if c != nil && c.RelPermalink == pg.URL {
							c.Title = pg.Title
						}
					}
				}
			}
		}
		if e.pageRenderable(pg, e.now) {
			affectedURLs = append(affectedURLs, pg.URL)
			if tm := ResolveTemplateName(e.tmpls, pg); tm != "" {
				w, err := renderLeafOutputs(e.renderer, e.writer, e.opts, e.cfg, tm, ctx, pg, ch.rawData)
				if err != nil {
					return incErr(err, nil, nil)
				}
				recWritten(w...)
			}
		}
		plainDiff := pg.Plain != oldPlain
		metaDiff := pg.Title != oldTitle || pg.Description != oldDesc || pg.Summary != oldSummary || (plainDiff && e.listUsesBody)
		if metaDiff {
			if e.hasNonLeafSiteDep || len(e.siteDepLeafPages) > maxSiteDepLeafIncremental {
				e.ready = false
				return fallback("site_pages_template_dep")
			}
			for _, sp := range e.siteDepLeafPages {
				if !updatedPages[sp] {
					dirtyLeafPages[sp] = true
				}
			}
			for anc := pg.Parent; anc != nil && anc.Kind == "section"; anc = anc.Parent {
				dirtySections[anc] = true
				sibs := anc.RegularPagesRecursive
				if len(sibs) == 0 {
					sibs = anc.RegularPages
				}
				for _, sib := range sibs {
					if !updatedPages[sib] && !dirtyLeafPages[sib] && e.pageRenderable(sib, e.now) {
						if tm := ResolveTemplateName(e.tmpls, sib); tm != "" && e.tmplDeps[tm] >= depSectionSiblings {
							dirtyLeafPages[sib] = true
						}
					}
				}
			}
			dirtyHomePages[1], needHomeRSS = true, true
			if idx := slices.Index(e.mainPageItems, any(ctx)); idx >= 0 {
				dirtyHomePages[(idx/pageSize)+1] = true
			}
			for _, tag := range pg.Tags {
				if key := taxonomy.HugoUrlize(tag); key != "" {
					dirtyTags[key] = true
				}
			}
		}
		if e.cfg.AI.ContentAPI && (metaDiff || plainDiff) {
			if sc, ok := e.apiCache[pg.Section]; ok && sc.updatePage(pg, e.cfg) == nil {
				dirtyAPISections[pg.Section] = true
			}
		}
		needSearch = needSearch || (e.hasSearchTmpl && (metaDiff || plainDiff))
	}

	cloneCtx := func(src *tmpl.Context, withData bool) *tmpl.Context {
		cp := *src
		cp.Scratch = tmpl.NewScratch()
		if withData {
			var plural string
			if da, ok := src.Data.(*tmpl.DataAccessor); ok && da != nil {
				plural = da.Plural
			}
			cp.Data = &tmpl.DataAccessor{Pages: src.RegularPages, Plural: plural}
		}
		return &cp
	}
	var jobs []func() error
	addRender := func(tmplName string, ctx *tmpl.Context, rel string, injectLR bool) {
		if e.tmpls.Lookup(tmplName) != nil {
			jobs = append(jobs, func() error { return renderWrite(tmplName, ctx, rel, injectLR) })
		}
	}
	for sib := range dirtyLeafPages {
		if sibCtx, tm := e.lookup[sib], ResolveTemplateName(e.tmpls, sib); sibCtx != nil && tm != "" {
			affectedURLs = append(affectedURLs, sib.URL)
			addRender(tm, cloneCtx(sibCtx, false), output.URLToFilePath(sib.URL, ""), true)
		}
	}
	for sec := range dirtySections {
		if secCtx := e.lookup[sec]; secCtx != nil {
			affectedURLs = append(affectedURLs, sec.URL)
			if tm := ResolveTemplateName(e.tmpls, sec); tm != "" {
				addRender(tm, cloneCtx(secCtx, true), output.URLToFilePath(sec.URL, ""), true)
			}
			addRender(ResolveRSSOutput(sec), cloneCtx(secCtx, true), strings.TrimPrefix(strings.TrimSuffix(sec.URL, "/")+"/index.xml", "/"), false)
		}
	}
	if len(dirtyHomePages) > 0 && e.homeCtx != nil {
		totalPages := (len(e.mainPageItems) + pageSize - 1) / pageSize
		for pageNum := range dirtyHomePages {
			if pageNum == 1 {
				affectedURLs = append(affectedURLs, "/")
				addRender("index.html", cloneCtx(e.homeCtx, true), "index.html", true)
			} else if pageNum <= totalPages {
				affectedURLs = append(affectedURLs, fmt.Sprintf("/page/%d/", pageNum))
				addRender("index.html", CloneContextForPagination(e.homeCtx, e.mainPageItems, pageSize, pageNum, totalPages), fmt.Sprintf("page/%d/index.html", pageNum), false)
			}
		}
	}
	if needHomeRSS && e.homeCtx != nil {
		addRender("_default/rss.xml", cloneCtx(e.homeCtx, true), "index.xml", false)
	}
	for termKey := range dirtyTags {
		if pages, ok := e.tagPages[termKey]; ok {
			enc, termCtx := URLEscape(termKey), BuildTermContext(e.siteCtx, e.lookup, e.site, e.cfg, termKey, pages)
			affectedURLs = append(affectedURLs, "/tags/"+enc+"/")
			addRender("_default/list.html", cloneCtx(termCtx, true), "tags/"+enc+"/index.html", false)
			addRender("_default/rss.xml", termCtx, "tags/"+enc+"/index.xml", false)
		}
	}
	for sec := range dirtyAPISections {
		rel, sc := "api/"+sec+".json", e.apiCache[sec]
		jobs = append(jobs, func() error {
			if err := e.writer.WriteBytesPath(rel, sc.marshalArray()); err != nil {
				return err
			}
			recWritten(rel)
			return nil
		})
	}
	if needSearch && e.homeCtx != nil {
		addRender("_default/index.searchindex.json", cloneCtx(e.homeCtx, true), "search.json", false)
	}
	if err := runWorkersErr(len(jobs), max(runtime.GOMAXPROCS(0), 4), func(i int) error { return jobs[i]() }); err != nil {
		return incErr(err, nil, nil)
	}
	written, affectedURLs = dedupStrings(written), dedupStrings(affectedURLs)
	if err := runIncrementalPostChecks(e.opts, written, refs); err != nil {
		return incErr(err, written, affectedURLs)
	}
	return true, IncrementalRebuildResult{Mode: "incremental", WrittenFiles: written, AffectedURLs: affectedURLs, Duration: time.Since(start)}, nil
}

func renderMarkdownFields(pg *content.Page, sc *shortcode.Registry, md *markdown.Renderer, site *content.Site) error {
	return renderMarkdownWithCache(pg, sc, md, site, nil, [32]byte{})
}

func (e *IncrementalEngine) staticDestRel(rel string) (string, bool) {
	rel = filepath.ToSlash(rel)
	excluded := slices.ContainsFunc(e.opts.StaticExclude, func(ex string) bool { return strings.HasPrefix(rel, strings.TrimPrefix(filepath.ToSlash(ex), "/")) })
	if e.opts.StaticRoot != "" {
		if dest, ok := strings.CutPrefix(rel, strings.Trim(filepath.ToSlash(e.opts.StaticRoot), "/")+"/"); ok {
			return dest, dest != ""
		}
		return rel, !excluded && !fileStatOK(filepath.Join(e.staticAbs, filepath.FromSlash(e.opts.StaticRoot), filepath.FromSlash(rel)))
	}
	return rel, !excluded
}

func metadataTopologyEqual(a, b *content.Page) bool {
	return a.Slug == b.Slug && a.Date == b.Date && a.Lastmod == b.Lastmod && a.Weight == b.Weight && a.Draft == b.Draft &&
		a.PublishDate == b.PublishDate && a.ExpiryDate == b.ExpiryDate && a.Hidden == b.Hidden && a.Build == b.Build &&
		a.Cascade == b.Cascade && a.Sitemap == b.Sitemap && a.Author == b.Author && a.Image == b.Image &&
		a.FeaturedImage == b.FeaturedImage && a.Type == b.Type && slices.Equal(a.Tags, b.Tags) && slices.Equal(a.Keywords, b.Keywords)
}

func (e *IncrementalEngine) sortOrderStableOnTitleChange(oldPg *content.Page, newTitle string) bool {
	coll := i18n.BuildCollator(e.cfg.LanguageCode)
	okNeighbor := func(d time.Time, w int, title string) bool {
		return !d.Equal(oldPg.DateParsed) || w != oldPg.Weight ||
			cmp.Compare(coll.CompareString(oldPg.Title, title), 0) == cmp.Compare(coll.CompareString(newTitle, title), 0)
	}
	if oldPg.Parent != nil {
		for _, peers := range [][]*content.Page{oldPg.Parent.RegularPages, oldPg.Parent.Pages} {
			if idx := slices.Index(peers, oldPg); idx >= 0 {
				for _, ni := range []int{idx - 1, idx + 1} {
					if ni >= 0 && ni < len(peers) && !okNeighbor(peers[ni].DateParsed, peers[ni].Weight, peers[ni].Title) {
						return false
					}
				}
			}
		}
	}
	if ctx := e.lookup[oldPg]; ctx != nil && e.siteCtx != nil {
		if idx := slices.Index(e.siteCtx.RegularPages, any(ctx)); idx >= 0 {
			for _, ni := range []int{idx - 1, idx + 1} {
				if ni >= 0 && ni < len(e.siteCtx.RegularPages) {
					if nb := tmpl.AsCtx(e.siteCtx.RegularPages[ni]); nb != nil && !okNeighbor(nb.Date, nb.Weight, nb.Title) {
						return false
					}
				}
			}
		}
	}
	return true
}

func hasNonLeafSiteDep(deps map[string]templateDepKind) bool {
	for name, dep := range deps {
		if dep == depSitePages && (name == "404.html" || strings.HasSuffix(name, "/list.html") || strings.HasSuffix(name, "/terms.html") || name == "_default/baseof.html") {
			return true
		}
	}
	return false
}

func analyzeTemplateDeps(root *template.Template) (map[string]templateDepKind, bool) {
	if root == nil {
		return nil, false
	}
	resolved, calls, dynPartial, bodyMetrics := map[string]templateDepKind{}, map[string][]string{}, map[string]bool{}, map[string]bool{}
	var allPartials []string
	for _, t := range root.Templates() {
		if t == nil {
			continue
		}
		if name := t.Name(); strings.HasPrefix(name, "partials/") {
			allPartials = append(allPartials, name)
		}
		if t.Tree != nil && t.Tree.Root != nil {
			w := depWalker{siteVars: map[string]bool{}}
			w.walk(t.Tree.Root, false)
			resolved[t.Name()], calls[t.Name()], dynPartial[t.Name()], bodyMetrics[t.Name()] = w.dep, w.calls, w.dynPartial, w.usesBody
		}
	}
	for changed := true; changed; {
		changed = false
		for name := range resolved {
			cur, curBody, targets := resolved[name], bodyMetrics[name], calls[name]
			if dynPartial[name] {
				targets = append(targets, allPartials...)
			}
			for _, c := range targets {
				cur, curBody = max(cur, resolved[c]), curBody || bodyMetrics[c]
			}
			if cur > resolved[name] || (curBody && !bodyMetrics[name]) {
				resolved[name], bodyMetrics[name], changed = cur, curBody, true
			}
		}
	}
	for name, uses := range bodyMetrics {
		if uses && (name == "index.html" || strings.HasSuffix(name, "/list.html") || resolved[name] >= depSectionSiblings) {
			return resolved, true
		}
	}
	return resolved, false
}

type depWalker struct {
	siteVars             map[string]bool
	dep                  templateDepKind
	calls                []string
	dynPartial, usesBody bool
}

func (w *depWalker) noteIdents(idents []string, sawSite bool) {
	for _, id := range idents {
		switch id {
		case "GetPage", "Taxonomies":
			w.dep = depSitePages
		case "Site":
			sawSite = true
		case "Pages", "RegularPages", "RegularPagesRecursive":
			if sawSite {
				w.dep = depSitePages
			}
		case "Parent":
			w.dep = max(w.dep, depSectionSiblings)
		case "WordCount", "ReadingTime", "Content", "Plain", "RawContent":
			w.usesBody = true
		}
	}
}

func (w *depWalker) isSiteExpr(n parse.Node) bool {
	switch x := n.(type) {
	case *parse.IdentifierNode:
		return x.Ident == "site"
	case *parse.FieldNode:
		return len(x.Ident) > 0 && x.Ident[len(x.Ident)-1] == "Site"
	case *parse.VariableNode:
		return (len(x.Ident) == 1 && w.siteVars[x.Ident[0]]) || (len(x.Ident) > 1 && x.Ident[len(x.Ident)-1] == "Site")
	case *parse.PipeNode:
		return x != nil && len(x.Cmds) == 1 && len(x.Cmds[0].Args) == 1 && w.isSiteExpr(x.Cmds[0].Args[0])
	}
	return false
}

func (w *depWalker) containsSite(n parse.Node) bool {
	if w.isSiteExpr(n) {
		return true
	}
	switch x := n.(type) {
	case *parse.PipeNode:
		return slices.ContainsFunc(x.Cmds, func(c *parse.CommandNode) bool { return w.containsSite(c) })
	case *parse.CommandNode:
		return slices.ContainsFunc(x.Args, w.containsSite)
	}
	return false
}

func (w *depWalker) walk(node parse.Node, dotIsSite bool) {
	switch n := node.(type) {
	case *parse.ListNode:
		if n != nil {
			for _, child := range n.Nodes {
				w.walk(child, dotIsSite)
			}
		}
	case *parse.ActionNode:
		w.walk(n.Pipe, dotIsSite)
	case *parse.PipeNode:
		if n != nil {
			for _, cmd := range n.Cmds {
				w.walk(cmd, dotIsSite)
			}
			if len(n.Decl) > 0 && w.isSiteExpr(n) {
				if decl := n.Decl[len(n.Decl)-1]; len(decl.Ident) > 0 {
					w.siteVars[decl.Ident[0]] = true
				}
			}
		}
	case *parse.CommandNode:
		if len(n.Args) >= 2 {
			if id, ok := n.Args[0].(*parse.IdentifierNode); ok && (id.Ident == "partial" || id.Ident == "partialCached") {
				if sn, ok := n.Args[1].(*parse.StringNode); ok {
					w.calls = append(w.calls, "partials/"+strings.TrimPrefix(sn.Text, "partials/"))
					if slices.ContainsFunc(n.Args[2:], w.containsSite) {
						w.dep = depSitePages
					}
				} else {
					w.dynPartial = true
				}
			}
		}
		for _, arg := range n.Args {
			w.walk(arg, dotIsSite)
		}
	case *parse.TemplateNode:
		w.calls = append(w.calls, n.Name)
		if w.containsSite(n.Pipe) {
			w.dep = depSitePages
		}
		w.walk(n.Pipe, dotIsSite)
	case *parse.IfNode:
		w.walk(n.Pipe, dotIsSite)
		w.walk(n.List, dotIsSite)
		w.walk(n.ElseList, dotIsSite)
	case *parse.RangeNode:
		w.walk(n.Pipe, dotIsSite)
		w.walk(n.List, false)
		w.walk(n.ElseList, dotIsSite)
	case *parse.WithNode:
		w.walk(n.Pipe, dotIsSite)
		w.walk(n.List, w.isSiteExpr(n.Pipe))
		w.walk(n.ElseList, dotIsSite)
	case *parse.FieldNode:
		w.noteIdents(n.Ident, dotIsSite)
	case *parse.VariableNode:
		w.noteIdents(n.Ident, len(n.Ident) > 0 && w.siteVars[n.Ident[0]])
	case *parse.ChainNode:
		w.walk(n.Node, dotIsSite)
		w.noteIdents(n.Field, w.isSiteExpr(n.Node))
	}
}

func canonicalAbs(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return filepath.Clean(p)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved
	}
	if resolvedDir, err := filepath.EvalSymlinks(filepath.Dir(abs)); err == nil {
		return filepath.Join(resolvedDir, filepath.Base(abs))
	}
	return abs
}

func relUnderDir(dirAbs, fileAbs string) (string, bool) {
	rel, err := filepath.Rel(dirAbs, fileAbs)
	return rel, err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func buildSectionAPICaches(site *content.Site, cfg *config.Config, includeDrafts, includeFuture, includeExpired bool, now time.Time) map[string]*sectionAPICache {
	bySec := map[string][]*content.Page{}
	for _, p := range site.Pages {
		if p.Kind == "page" && p.Section != "" && p.Build.List != "never" && p.Build.Render != "never" && pagePublishable(p, includeDrafts, includeFuture, includeExpired, now) {
			bySec[p.Section] = append(bySec[p.Section], p)
		}
	}
	out := make(map[string]*sectionAPICache, len(bySec))
	for sec, pages := range bySec {
		slices.SortStableFunc(pages, func(a, b *content.Page) int { return cmp.Or(cmp.Compare(b.Date, a.Date), cmp.Compare(a.URL, b.URL)) })
		sc := &sectionAPICache{idxByPage: make(map[*content.Page]int, len(pages)), itemJSON: make([][]byte, len(pages))}
		for i, p := range pages {
			sc.idxByPage[p] = i
			sc.itemJSON[i], _ = marshalIndentedAPIItem(p, cfg)
		}
		out[sec] = sc
	}
	return out
}

func marshalIndentedAPIItem(p *content.Page, cfg *config.Config) ([]byte, error) {
	return json.MarshalIndent(output.ContentItem{
		Title: p.Title, URL: cfg.BaseURL + strings.TrimPrefix(p.URL, "/"),
		Date: p.Date, Description: p.Description, Summary: string(p.Summary), Plain: p.Plain, Tags: p.Tags,
	}, "  ", "  ")
}

func (sc *sectionAPICache) updatePage(p *content.Page, cfg *config.Config) error {
	idx, ok := sc.idxByPage[p]
	if !ok {
		return fmt.Errorf("page not in section API cache")
	}
	b, err := marshalIndentedAPIItem(p, cfg)
	if err == nil {
		sc.itemJSON[idx] = b
	}
	return err
}

func (sc *sectionAPICache) marshalArray() []byte {
	if len(sc.itemJSON) == 0 {
		return []byte("[]")
	}
	return append(append([]byte("[\n  "), bytes.Join(sc.itemJSON, []byte(",\n  "))...), "\n]"...)
}
