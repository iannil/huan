package build

import (
	"bytes"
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
	tmpl "github.com/iannil/huan/internal/template"
	pkgplugin "github.com/iannil/huan/pkg/plugin"
)

type templateDepKind uint8

const (
	depNone templateDepKind = iota
	depSectionSiblings
	depSitePages
)

const maxSiteDepLeafIncremental = 64

// IncrementalRebuildResult reports the outcome of one IncrementalEngine.Rebuild call.
type IncrementalRebuildResult struct {
	Mode, Reason               string
	WrittenFiles, AffectedURLs []string
	Duration                   time.Duration
}

type sectionAPICache struct {
	idxByPage map[*content.Page]int
	itemJSON  [][]byte
}

type langSubEngine struct {
	code       string
	isDefault  bool
	urlPrefix  string
	staticRoot string
	engine     *IncrementalEngine
}

type parsedChange struct {
	oldPg, newPg *content.Page
	rawData      []byte
}

type staticChange struct {
	abs, destRel string
}

// IncrementalEngine is a dependency-tracked resident build engine that re-renders
// only affected outputs on leaf Markdown or static edits and fails closed to FullBuild otherwise.
type IncrementalEngine struct {
	mu                            sync.Mutex
	opts                          Options
	ready, canInc, hasSearchTmpl  bool
	isMultiLang                   bool
	disableReason                 string
	srcAbs, contentAbs, staticAbs string
	cfg                           *config.Config
	masterCfg                     *config.Config
	langEngines                   []*langSubEngine
	available                     map[string]map[string]bool
	now                           time.Time
	tmpls                         *template.Template
	renderer                      *tmpl.Renderer
	i18nBundle                    *i18n.Bundle
	scRegistry                    *shortcode.Registry
	md                            *markdown.Renderer
	writer                        *output.Writer
	site                          *content.Site
	siteCtx                       *tmpl.SiteContext
	lookup                        map[*content.Page]*tmpl.Context
	tagPages                      map[string]tmpl.PageSlice
	pagesByAbs                    map[string]*content.Page
	homeCtx                       *tmpl.Context
	mainPageItems                 tmpl.PageSlice
	homePageIdx                   map[*tmpl.Context]int
	apiCache                      map[string]*sectionAPICache
	tmplDeps                      map[string]templateDepKind
	siteDepLeafPages              []*content.Page
	siteRegIdx                    map[*tmpl.Context]int
	parentRegIdx                  map[*content.Page]int
}

// NewIncrementalEngine creates a resident incremental build engine for opts.
func NewIncrementalEngine(opts Options) *IncrementalEngine { return &IncrementalEngine{opts: opts} }

// FullBuild executes a clean full build and captures resident state for incremental rebuilds.
func (e *IncrementalEngine) FullBuild() (*Result, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.fullBuildLocked()
}

func (e *IncrementalEngine) fullBuildLocked() (*Result, error) {
	e.ready, e.canInc, e.isMultiLang, e.disableReason = false, false, false, ""
	e.langEngines = nil
	cfg, err := config.Load(e.opts.SourceDir)
	if err != nil {
		return nil, err
	}
	if cfg.IsMultiLanguage() {
		opts := e.opts
		opts.Engine = nil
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
	opts := e.opts
	opts.CfgOverride, opts.Engine = cfg, nil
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

// Reset invalidates resident state so the next rebuild falls back to a full build.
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
	var w *output.Writer
	if minify {
		w = output.NewWriterWithMinify(outDir)
	} else {
		w = output.NewWriter(outDir)
	}
	w.SetCanonify(output.CanonifyOptions{BaseURL: cfg.BaseURL, OnRewrite: onRewrite})
	return w
}

// RebindOutputDir updates the writer target after an atomic directory swap.
func (e *IncrementalEngine) RebindOutputDir(outDir string) {
	if e == nil || outDir == "" {
		return
	}
	e.mu.Lock()
	e.opts.OutputDir = outDir
	if e.isMultiLang {
		for _, ls := range e.langEngines {
			target := outDir
			if !ls.isDefault {
				target = filepath.Join(outDir, filepath.FromSlash(ls.urlPrefix))
			}
			ls.engine.RebindOutputDir(target)
		}
	} else if e.cfg != nil {
		e.writer = newConfiguredWriter(outDir, e.cfg, e.opts.MinifyOverride, nil)
	}
	e.mu.Unlock()
}

func (e *IncrementalEngine) captureMultiLang(masterCfg *config.Config, opts Options, subs []*langSubEngine, available map[string]map[string]bool) {
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.captureMultiLangLocked(masterCfg, opts, subs, available)
}

func (e *IncrementalEngine) captureMultiLangLocked(masterCfg *config.Config, opts Options, subs []*langSubEngine, available map[string]map[string]bool) {
	e.ready, e.canInc, e.isMultiLang, e.disableReason = false, false, true, ""
	e.opts = opts
	e.opts.Engine, e.opts.Snapshot = nil, nil
	e.masterCfg = masterCfg
	e.srcAbs = canonicalAbs(opts.SourceDir)
	e.contentAbs, e.staticAbs = filepath.Join(e.srcAbs, "content"), filepath.Join(e.srcAbs, "static")
	e.available = available
	e.langEngines = nil
	if len(subs) == 0 {
		e.disableReason = "no_languages"
		return
	}
	for _, ls := range subs {
		ls.engine.mu.Lock()
		ok := ls.engine.ready && ls.engine.canInc
		reason := ls.engine.disableReason
		ls.engine.mu.Unlock()
		if !ok {
			if reason == "" {
				reason = "sub_engine_not_ready"
			}
			e.disableReason = reason
			return
		}
	}
	e.langEngines = subs
	e.ready, e.canInc = true, true
}

func (e *IncrementalEngine) capturePipeline(p *pipeline) {
	if e == nil || p == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.opts = p.opts
	e.opts.Engine, e.opts.Snapshot = nil, nil
	e.capturePipelineLocked(p)
}

func (e *IncrementalEngine) capturePipelineLocked(p *pipeline) {
	e.ready, e.canInc, e.disableReason = false, false, ""
	if p.result.Errors > 0 || p.writer.Failures() > 0 {
		e.disableReason = "build_errors"
		return
	}
	if p.themeHooks() != nil {
		e.disableReason = "theme_hooks"
		return
	}
	if NonIncrementalOutputPlugin(p.opts.PluginRegistry) != "" {
		e.disableReason = "non_incremental_hook"
		return
	}
	if p.opts.PluginRegistry != nil && len(plugin.Find[image.ImageProcessor](p.opts.PluginRegistry)) > 0 {
		e.disableReason = "image_processor"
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
		var ps tmpl.PageSlice
		for _, pg := range pages {
			if c := p.lookup[pg]; c != nil {
				ps = append(ps, c)
			}
		}
		e.tagPages[term] = ps
	}
	e.pagesByAbs = make(map[string]*content.Page, len(p.site.Pages))
	for _, pg := range p.site.Pages {
		if pg.FilePath != "" {
			e.pagesByAbs[canonicalAbs(pg.FilePath)] = pg
		}
	}
	e.homeCtx = FindHomeContext(p.lookup, p.site)
	e.mainPageItems, e.homePageIdx = nil, nil
	if e.homeCtx != nil {
		e.mainPageItems = FilterMainSections(e.siteCtx.RegularPages, e.cfg.Params.MainSections)
		e.homePageIdx = make(map[*tmpl.Context]int, len(e.mainPageItems))
		for idx, item := range e.mainPageItems {
			if c, ok := item.(*tmpl.Context); ok {
				e.homePageIdx[c] = idx
			}
		}
	}
	e.apiCache = nil
	if e.cfg.AI.ContentAPI {
		e.apiCache = buildSectionAPICaches(e.site, e.cfg, false, e.opts.IncludeFuture, e.opts.IncludeExpired, e.now)
	}
	e.tmplDeps = analyzeTemplateDeps(e.tmpls)
	e.siteDepLeafPages = nil
	for _, pg := range e.site.Pages {
		if pg.Kind == "page" && pagePublishable(pg, e.opts.IncludeDrafts, e.opts.IncludeFuture, e.opts.IncludeExpired, e.now) && pg.Build.Render != "never" {
			if tm := ResolveTemplateName(e.tmpls, pg); tm != "" && e.tmplDeps[tm] == depSitePages {
				e.siteDepLeafPages = append(e.siteDepLeafPages, pg)
			}
		}
	}
	e.siteRegIdx = make(map[*tmpl.Context]int, len(e.siteCtx.RegularPages))
	for idx, item := range e.siteCtx.RegularPages {
		if c := tmpl.AsCtx(item); c != nil {
			e.siteRegIdx[c] = idx
		}
	}
	e.parentRegIdx = make(map[*content.Page]int, len(e.site.Pages))
	for _, pg := range e.site.Pages {
		if pg.Kind == "section" || pg.Kind == "home" {
			for idx, child := range pg.RegularPages {
				e.parentRegIdx[child] = idx
			}
		}
	}
	e.ready, e.canInc = true, true
}

// TryIncremental attempts to apply changedPaths incrementally without running a full build on fallback.
func (e *IncrementalEngine) TryIncremental(changedPaths []string) (bool, IncrementalRebuildResult, error) {
	if e == nil {
		return false, IncrementalRebuildResult{Reason: "nil_engine"}, nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.tryIncrementalLocked(changedPaths)
}

// Rebuild updates affected outputs incrementally, falling back to FullBuild when needed.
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

func (e *IncrementalEngine) resolveChangedPath(raw string) string {
	if filepath.IsAbs(raw) {
		return canonicalAbs(raw)
	}
	hasPage := func(cand string) bool {
		if e.isMultiLang {
			for _, ls := range e.langEngines {
				if _, ok := ls.engine.pagesByAbs[cand]; ok {
					return true
				}
			}
			return false
		}
		_, ok := e.pagesByAbs[cand]
		return ok
	}
	for _, base := range []string{e.srcAbs, e.contentAbs} {
		if base == "" {
			continue
		}
		cand := canonicalAbs(filepath.Join(base, raw))
		if hasPage(cand) {
			return cand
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
	if e.isMultiLang {
		return e.tryIncrementalMultiLangLocked(changedPaths)
	}
	start := time.Now()
	fallback := func(reason string) (bool, IncrementalRebuildResult, error) {
		return false, IncrementalRebuildResult{Reason: reason, Duration: time.Since(start)}, nil
	}
	incErr := func(err error, written, urls []string) (bool, IncrementalRebuildResult, error) {
		return true, IncrementalRebuildResult{Mode: "incremental", WrittenFiles: written, AffectedURLs: urls, Duration: time.Since(start)}, err
	}
	if !e.ready || !e.canInc {
		if e.disableReason != "" {
			return fallback(e.disableReason)
		}
		return fallback("not_initialized")
	}
	if len(changedPaths) == 0 || len(changedPaths) > 32 {
		return fallback("batch_size")
	}

	seen := make(map[string]bool, len(changedPaths))
	var contentFiles []*content.Page
	var staticFiles []staticChange
	for _, raw := range changedPaths {
		abs := e.resolveChangedPath(raw)
		if seen[abs] {
			continue
		}
		seen[abs] = true
		if pg, ok := e.pagesByAbs[abs]; ok {
			if pg.Kind != "page" {
				return fallback("non_leaf_page")
			}
			contentFiles = append(contentFiles, pg)
			continue
		}
		if rel, ok := relUnderDir(e.staticAbs, abs); ok {
			if info, err := os.Stat(abs); err == nil && info.Mode().IsRegular() {
				if destRel, ok := e.staticDestRel(filepath.ToSlash(rel)); ok {
					staticFiles = append(staticFiles, staticChange{abs: abs, destRel: destRel})
					continue
				}
			}
		}
		return fallback("non_incremental_path")
	}

	parsed, reason, err := e.validateContentChangesLocked(contentFiles)
	if err != nil {
		return incErr(err, nil, nil)
	}
	if reason != "" {
		return fallback(reason)
	}
	return e.applyIncrementalLocked(start, parsed, staticFiles)
}

func (e *IncrementalEngine) tryIncrementalMultiLangLocked(changedPaths []string) (bool, IncrementalRebuildResult, error) {
	start := time.Now()
	fallback := func(reason string) (bool, IncrementalRebuildResult, error) {
		return false, IncrementalRebuildResult{Reason: reason, Duration: time.Since(start)}, nil
	}
	incErr := func(err error, written, urls []string) (bool, IncrementalRebuildResult, error) {
		return true, IncrementalRebuildResult{Mode: "incremental", WrittenFiles: written, AffectedURLs: urls, Duration: time.Since(start)}, err
	}
	if !e.ready || !e.canInc {
		if e.disableReason != "" {
			return fallback(e.disableReason)
		}
		return fallback("not_initialized")
	}
	if len(changedPaths) == 0 || len(changedPaths) > 32 {
		return fallback("batch_size")
	}

	n := len(e.langEngines)
	langContent := make([][]*content.Page, n)
	langStatic := make([][]staticChange, n)
	seen := make(map[string]bool, len(changedPaths))
	for _, raw := range changedPaths {
		abs := e.resolveChangedPath(raw)
		if seen[abs] {
			continue
		}
		seen[abs] = true

		claimedContent := false
		for i, ls := range e.langEngines {
			if pg, ok := ls.engine.pagesByAbs[abs]; ok {
				if strictI18nEnabled() {
					return fallback("strict_i18n")
				}
				if pg.Kind != "page" {
					return fallback("non_leaf_page")
				}
				langContent[i] = append(langContent[i], pg)
				claimedContent = true
			}
		}
		if claimedContent {
			continue
		}

		if rel, ok := relUnderDir(e.staticAbs, abs); ok {
			if info, err := os.Stat(abs); err == nil && info.Mode().IsRegular() {
				relSlash := filepath.ToSlash(rel)
				claimedStatic := false
				for i, ls := range e.langEngines {
					if destRel, ok := ls.engine.staticDestRel(relSlash); ok {
						langStatic[i] = append(langStatic[i], staticChange{abs: abs, destRel: destRel})
						claimedStatic = true
					}
				}
				if claimedStatic {
					continue
				}
			}
		}
		return fallback("non_incremental_path")
	}

	// Phase 1: pre-validate every affected language before mutating any sub-engine.
	langParsed := make([][]parsedChange, n)
	for i, ls := range e.langEngines {
		if len(langContent[i]) == 0 {
			continue
		}
		ls.engine.mu.Lock()
		parsed, reason, err := ls.engine.validateContentChangesLocked(langContent[i])
		ls.engine.mu.Unlock()
		if err != nil {
			return incErr(err, nil, nil)
		}
		if reason != "" {
			return fallback(reason)
		}
		langParsed[i] = parsed
	}

	// Phase 2: apply incremental updates only to affected languages.
	var written, affectedURLs []string
	for i, ls := range e.langEngines {
		if len(langParsed[i]) == 0 && len(langStatic[i]) == 0 {
			continue
		}
		ls.engine.mu.Lock()
		handled, subRes, err := ls.engine.applyIncrementalLocked(start, langParsed[i], langStatic[i])
		ls.engine.mu.Unlock()
		if !handled {
			e.ready = false
			return fallback(subRes.Reason)
		}
		for _, f := range subRes.WrittenFiles {
			if ls.isDefault || ls.urlPrefix == "" {
				written = append(written, f)
			} else {
				written = append(written, ls.urlPrefix+"/"+f)
			}
		}
		for _, u := range subRes.AffectedURLs {
			if ls.isDefault || ls.urlPrefix == "" {
				affectedURLs = append(affectedURLs, u)
			} else {
				affectedURLs = append(affectedURLs, "/"+ls.urlPrefix+u)
			}
		}
		if err != nil {
			return incErr(err, written, affectedURLs)
		}
	}
	return true, IncrementalRebuildResult{Mode: "incremental", WrittenFiles: written, AffectedURLs: affectedURLs, Duration: time.Since(start)}, nil
}

func (e *IncrementalEngine) validateContentChangesLocked(contentFiles []*content.Page) ([]parsedChange, string, error) {
	parsed := make([]parsedChange, 0, len(contentFiles))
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
		if !e.sortOrderStableOnTitleChange(oldPg, newPg.Title) {
			return nil, "sort_order_changed", nil
		}
		if (newPg.Title != oldPg.Title || newPg.Description != oldPg.Description) && len(e.siteDepLeafPages) > maxSiteDepLeafIncremental {
			return nil, "site_pages_template_dep", nil
		}
		parsed = append(parsed, parsedChange{oldPg, newPg, data})
	}
	return parsed, "", nil
}

func (e *IncrementalEngine) applyIncrementalLocked(start time.Time, parsed []parsedChange, staticFiles []staticChange) (bool, IncrementalRebuildResult, error) {
	fallback := func(reason string) (bool, IncrementalRebuildResult, error) {
		return false, IncrementalRebuildResult{Reason: reason, Duration: time.Since(start)}, nil
	}
	incErr := func(err error, written, urls []string) (bool, IncrementalRebuildResult, error) {
		return true, IncrementalRebuildResult{Mode: "incremental", WrittenFiles: written, AffectedURLs: urls, Duration: time.Since(start)}, err
	}

	var writeMu sync.Mutex
	var written, affectedURLs []string
	writtenSet, urlSet := map[string]bool{}, map[string]bool{}
	addUnique := func(dst *[]string, set map[string]bool, v string) {
		if v == "" {
			return
		}
		writeMu.Lock()
		if !set[v] {
			set[v] = true
			*dst = append(*dst, v)
		}
		writeMu.Unlock()
	}
	recordWritten := func(rel string) { addUnique(&written, writtenSet, strings.TrimPrefix(filepath.ToSlash(rel), "/")) }
	recordURL := func(u string) { addUnique(&affectedURLs, urlSet, u) }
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
		recordWritten(rel)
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
		recordWritten(sf.destRel)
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
		if ctx.Params != nil {
			ctx.Params["title"], ctx.Params["description"] = pg.Title, pg.Description
		}
		if pg.Title != oldTitle {
			e.updateSiteTaxonomyTitleLocked(pg)
		}
		ctx.ReadingTime = (pg.WordCount + 199) / 200
		if ctx.ReadingTime < 1 && pg.WordCount > 0 {
			ctx.ReadingTime = 1
		}

		if pagePublishable(pg, e.opts.IncludeDrafts, e.opts.IncludeFuture, e.opts.IncludeExpired, e.now) && pg.Build.Render != "never" {
			recordURL(pg.URL)
			if tmplName := ResolveTemplateName(e.tmpls, pg); tmplName != "" {
				if err := renderWrite(tmplName, ctx, output.URLToFilePath(pg.URL, ""), true); err != nil {
					return incErr(err, nil, nil)
				}
			}
			if e.cfg.AI.MarkdownMirror {
				mdRel := strings.TrimPrefix(strings.TrimSuffix(pg.URL, "/")+"/index.md", "/")
				if err := e.writer.Write(mdRel, string(ch.rawData)); err != nil {
					return incErr(err, nil, nil)
				}
				recordWritten(mdRel)
			}
		}

		metaDiff := pg.Title != oldTitle || pg.Description != oldDesc || pg.Summary != oldSummary
		plainDiff := pg.Plain != oldPlain
		if metaDiff {
			if len(e.siteDepLeafPages) > maxSiteDepLeafIncremental {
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
				for _, sib := range anc.RegularPages {
					if updatedPages[sib] || dirtyLeafPages[sib] {
						continue
					}
					if !pagePublishable(sib, e.opts.IncludeDrafts, e.opts.IncludeFuture, e.opts.IncludeExpired, e.now) || sib.Build.Render == "never" {
						continue
					}
					if tm := ResolveTemplateName(e.tmpls, sib); tm != "" && e.tmplDeps[tm] >= depSectionSiblings {
						dirtyLeafPages[sib] = true
					}
				}
			}
			dirtyHomePages[1] = true
			if idx, ok := e.homePageIdx[ctx]; ok {
				dirtyHomePages[(idx/pageSize)+1] = true
			}
			needHomeRSS = true
			for _, tag := range pg.Tags {
				dirtyTags[strings.ToLower(strings.ReplaceAll(tag, " ", "-"))] = true
			}
		}
		if e.cfg.AI.ContentAPI && (metaDiff || plainDiff) {
			if sc, ok := e.apiCache[pg.Section]; ok && sc.updatePage(pg, e.cfg) == nil {
				dirtyAPISections[pg.Section] = true
			}
		}
		if e.hasSearchTmpl && (pg.Title != oldTitle || pg.Summary != oldSummary || plainDiff) {
			needSearch = true
		}
	}

	var aggWG sync.WaitGroup
	var firstErr error
	sem := make(chan struct{}, max(runtime.GOMAXPROCS(0), 4))
	cloneCtx := func(src *tmpl.Context) *tmpl.Context {
		cp := *src
		cp.Scratch, cp.Data = tmpl.NewScratch(), &tmpl.DataAccessor{Pages: src.RegularPages}
		return &cp
	}
	cloneLeafCtx := func(src *tmpl.Context) *tmpl.Context {
		cp := *src
		cp.Scratch = tmpl.NewScratch()
		return &cp
	}
	goRender := func(tmplName string, ctx *tmpl.Context, rel string, injectLR bool) {
		if e.tmpls.Lookup(tmplName) == nil {
			return
		}
		aggWG.Add(1)
		go func() {
			defer aggWG.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if err := renderWrite(tmplName, ctx, rel, injectLR); err != nil {
				writeMu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				writeMu.Unlock()
			}
		}()
	}

	for sib := range dirtyLeafPages {
		if sibCtx := e.lookup[sib]; sibCtx != nil {
			if tmplName := ResolveTemplateName(e.tmpls, sib); tmplName != "" {
				recordURL(sib.URL)
				goRender(tmplName, cloneLeafCtx(sibCtx), output.URLToFilePath(sib.URL, ""), true)
			}
		}
	}

	for sec := range dirtySections {
		if secCtx := e.lookup[sec]; secCtx != nil {
			recordURL(sec.URL)
			if tmplName := ResolveTemplateName(e.tmpls, sec); tmplName != "" {
				goRender(tmplName, cloneCtx(secCtx), output.URLToFilePath(sec.URL, ""), true)
			}
			if rssName := ResolveRSSOutput(sec); rssName != "" {
				goRender(rssName, cloneCtx(secCtx), strings.TrimPrefix(strings.TrimSuffix(sec.URL, "/")+"/index.xml", "/"), false)
			}
		}
	}
	if len(dirtyHomePages) > 0 && e.homeCtx != nil {
		totalPages := (len(e.mainPageItems) + pageSize - 1) / pageSize
		for pageNum := range dirtyHomePages {
			if pageNum == 1 {
				recordURL("/")
				goRender("index.html", cloneCtx(e.homeCtx), "index.html", true)
			} else if pageNum <= totalPages {
				recordURL(fmt.Sprintf("/page/%d/", pageNum))
				goRender("index.html", CloneContextForPagination(e.homeCtx, e.mainPageItems, pageSize, pageNum, totalPages), fmt.Sprintf("page/%d/index.html", pageNum), false)
			}
		}
	}
	if needHomeRSS && e.homeCtx != nil {
		goRender("_default/rss.xml", cloneCtx(e.homeCtx), "index.xml", false)
	}
	if len(dirtyTags) > 0 && len(e.tagPages) > 0 {
		hasListTmpl := e.tmpls.Lookup("_default/list.html") != nil
		for termKey := range dirtyTags {
			if pages, ok := e.tagPages[termKey]; ok {
				enc := URLEscape(termKey)
				recordURL("/tags/" + enc + "/")
				termCtx := BuildTermContext(e.siteCtx, e.lookup, e.site, e.cfg, termKey, pages)
				if hasListTmpl {
					goRender("_default/list.html", cloneCtx(termCtx), "tags/"+enc+"/index.html", false)
				}
				goRender("_default/rss.xml", termCtx, "tags/"+enc+"/index.xml", false)
			}
		}
	}
	for sec := range dirtyAPISections {
		sc := e.apiCache[sec]
		aggWG.Add(1)
		go func(sec string, sc *sectionAPICache) {
			defer aggWG.Done()
			rel := "api/" + sec + ".json"
			if err := e.writer.WriteBytesPath(rel, sc.marshalArray()); err != nil {
				writeMu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				writeMu.Unlock()
				return
			}
			recordWritten(rel)
		}(sec, sc)
	}
	if needSearch && e.homeCtx != nil {
		goRender("_default/index.searchindex.json", cloneCtx(e.homeCtx), "search.json", false)
	}

	aggWG.Wait()
	if firstErr != nil {
		return incErr(firstErr, nil, nil)
	}
	if len(written) > 0 && e.opts.PluginRegistry != nil {
		sort.Strings(written)
		delta := pkgplugin.OutputDelta{Changed: written}
		for _, h := range e.opts.PluginRegistry.All() {
			if ih, ok := h.(pkgplugin.IncrementalPostBuildHook); ok {
				if _, err := ih.ProcessOutput(context.Background(), e.opts.OutputDir, delta); err != nil {
					return incErr(err, written, affectedURLs)
				}
			}
		}
	}
	return true, IncrementalRebuildResult{Mode: "incremental", WrittenFiles: written, AffectedURLs: affectedURLs, Duration: time.Since(start)}, nil
}

func renderMarkdownFields(pg *content.Page, sc *shortcode.Registry, md *markdown.Renderer, site *content.Site) error {
	expanded, err := sc.Expand(pg.RawContent, pg, site)
	if err != nil {
		return err
	}
	html, err := md.Render(expanded)
	if err != nil {
		return err
	}
	plain := StripHTMLTagsForSummary(html)
	summary := html
	if idx := strings.Index(pg.RawContent, "<!--more-->"); idx != -1 {
		if sumHTML, err := md.Render(pg.RawContent[:idx]); err == nil {
			summary = sumHTML
		}
	} else {
		summary = TruncateHTMLToBlockBoundary(html, 120)
	}
	pg.Content, pg.Plain, pg.WordCount, pg.Summary = template.HTML(html), plain, CountWordsInPlain(plain), template.HTML(summary)
	return nil
}

func (e *IncrementalEngine) isStaticExcluded(rel string) bool {
	rel = filepath.ToSlash(rel)
	for _, ex := range e.opts.StaticExclude {
		if strings.HasPrefix(rel, strings.TrimPrefix(filepath.ToSlash(ex), "/")) {
			return true
		}
	}
	return false
}

func (e *IncrementalEngine) staticDestRel(rel string) (string, bool) {
	rel = filepath.ToSlash(rel)
	if e.opts.StaticRoot != "" {
		rootPrefix := strings.Trim(filepath.ToSlash(e.opts.StaticRoot), "/") + "/"
		if strings.HasPrefix(rel, rootPrefix) {
			dest := strings.TrimPrefix(rel, rootPrefix)
			return dest, dest != ""
		}
		if e.isStaticExcluded(rel) {
			return "", false
		}
		if fileStatOK(filepath.Join(e.staticAbs, filepath.FromSlash(e.opts.StaticRoot), filepath.FromSlash(rel))) {
			return "", false
		}
		return rel, true
	}
	if e.isStaticExcluded(rel) {
		return "", false
	}
	return rel, true
}

func metadataTopologyEqual(a, b *content.Page) bool {
	return a.Slug == b.Slug && a.Date == b.Date && a.Lastmod == b.Lastmod &&
		a.Weight == b.Weight && a.Draft == b.Draft &&
		a.PublishDate == b.PublishDate && a.ExpiryDate == b.ExpiryDate &&
		a.Hidden == b.Hidden && a.Build == b.Build &&
		a.Cascade == b.Cascade && a.Sitemap == b.Sitemap &&
		a.Author == b.Author && a.Image == b.Image &&
		a.FeaturedImage == b.FeaturedImage && a.Type == b.Type &&
		slices.Equal(a.Tags, b.Tags) && slices.Equal(a.Keywords, b.Keywords)
}

func (e *IncrementalEngine) updateSiteTaxonomyTitleLocked(pg *content.Page) {
	if e.siteCtx == nil {
		return
	}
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

func (e *IncrementalEngine) sortOrderStableOnTitleChange(oldPg *content.Page, newTitle string) bool {
	if newTitle == oldPg.Title {
		return true
	}
	coll := i18n.BuildCollator(e.cfg.LanguageCode)
	sameOrder := func(neighborTitle string) bool {
		before := coll.CompareString(oldPg.Title, neighborTitle)
		after := coll.CompareString(newTitle, neighborTitle)
		if before < 0 {
			return after < 0
		}
		if before > 0 {
			return after > 0
		}
		return after == 0
	}
	if oldPg.Parent != nil {
		if idx, ok := e.parentRegIdx[oldPg]; ok {
			peers := oldPg.Parent.RegularPages
			for _, ni := range []int{idx - 1, idx + 1} {
				if ni >= 0 && ni < len(peers) {
					nb := peers[ni]
					if nb.DateParsed.Equal(oldPg.DateParsed) && nb.Weight == oldPg.Weight && !sameOrder(nb.Title) {
						return false
					}
				}
			}
		}
	}
	if ctx := e.lookup[oldPg]; ctx != nil && e.siteCtx != nil {
		if idx, ok := e.siteRegIdx[ctx]; ok {
			peers := e.siteCtx.RegularPages
			for _, ni := range []int{idx - 1, idx + 1} {
				if ni >= 0 && ni < len(peers) {
					if nb := tmpl.AsCtx(peers[ni]); nb != nil {
						if nb.Date.Equal(oldPg.DateParsed) && nb.Weight == oldPg.Weight && !sameOrder(nb.Title) {
							return false
						}
					}
				}
			}
		}
	}
	return true
}

func analyzeTemplateDeps(root *template.Template) map[string]templateDepKind {
	if root == nil {
		return nil
	}
	direct := map[string]templateDepKind{}
	calls := map[string][]string{}
	dynPartial := map[string]bool{}
	var allPartials []string
	for _, t := range root.Templates() {
		if t == nil {
			continue
		}
		name := t.Name()
		if strings.HasPrefix(name, "partials/") {
			allPartials = append(allPartials, name)
		}
		if t.Tree == nil || t.Tree.Root == nil {
			continue
		}
		var dep templateDepKind
		var callees []string
		var dyn bool
		walkTemplateNode(t.Tree.Root, map[string]bool{}, false, &dep, &callees, &dyn)
		direct[name] = dep
		calls[name] = callees
		dynPartial[name] = dyn
	}
	resolved := make(map[string]templateDepKind, len(direct))
	for name, d := range direct {
		resolved[name] = d
	}
	for changed := true; changed; {
		changed = false
		for name := range resolved {
			cur := resolved[name]
			for _, callee := range calls[name] {
				if cd := resolved[callee]; cd > cur {
					cur = cd
				}
			}
			if dynPartial[name] {
				for _, pName := range allPartials {
					if pd := resolved[pName]; pd > cur {
						cur = pd
					}
				}
			}
			if cur > resolved[name] {
				resolved[name] = cur
				changed = true
			}
		}
	}
	return resolved
}

func depFromIdents(idents []string, fromSite bool) templateDepKind {
	dep := depNone
	sawSite := fromSite
	for _, id := range idents {
		switch id {
		case "GetPage", "Taxonomies":
			return depSitePages
		case "Site":
			sawSite = true
		case "Pages", "RegularPages", "RegularPagesRecursive":
			if sawSite {
				return depSitePages
			}
		case "Parent":
			if dep < depSectionSiblings {
				dep = depSectionSiblings
			}
		}
	}
	return dep
}

func isSiteRefExpr(n parse.Node, siteVars map[string]bool) bool {
	switch x := n.(type) {
	case *parse.IdentifierNode:
		return x.Ident == "site"
	case *parse.FieldNode:
		return len(x.Ident) > 0 && x.Ident[len(x.Ident)-1] == "Site"
	case *parse.VariableNode:
		if len(x.Ident) == 1 {
			return siteVars[x.Ident[0]]
		}
		return len(x.Ident) > 1 && x.Ident[len(x.Ident)-1] == "Site"
	}
	return false
}

func isSiteRefPipe(p *parse.PipeNode, siteVars map[string]bool) bool {
	return p != nil && len(p.Cmds) == 1 && len(p.Cmds[0].Args) == 1 && isSiteRefExpr(p.Cmds[0].Args[0], siteVars)
}

func walkTemplateNode(node parse.Node, siteVars map[string]bool, dotIsSite bool, dep *templateDepKind, calls *[]string, dynPartial *bool) {
	if node == nil {
		return
	}
	merge := func(d templateDepKind) {
		if d > *dep {
			*dep = d
		}
	}
	switch n := node.(type) {
	case *parse.ListNode:
		if n != nil {
			for _, child := range n.Nodes {
				walkTemplateNode(child, siteVars, dotIsSite, dep, calls, dynPartial)
			}
		}
	case *parse.ActionNode:
		walkTemplateNode(n.Pipe, siteVars, dotIsSite, dep, calls, dynPartial)
	case *parse.PipeNode:
		if n == nil {
			return
		}
		for _, cmd := range n.Cmds {
			walkTemplateNode(cmd, siteVars, dotIsSite, dep, calls, dynPartial)
		}
		if len(n.Decl) > 0 && isSiteRefPipe(n, siteVars) {
			if decl := n.Decl[len(n.Decl)-1]; len(decl.Ident) > 0 {
				siteVars[decl.Ident[0]] = true
			}
		}
	case *parse.CommandNode:
		if len(n.Args) >= 1 {
			if id, ok := n.Args[0].(*parse.IdentifierNode); ok && (id.Ident == "partial" || id.Ident == "partialCached") {
				if len(n.Args) >= 2 {
					if sn, ok := n.Args[1].(*parse.StringNode); ok {
						*calls = append(*calls, "partials/"+strings.TrimPrefix(sn.Text, "partials/"))
						if len(n.Args) >= 3 && isSiteRefExpr(n.Args[2], siteVars) {
							merge(depSitePages)
						}
					} else {
						*dynPartial = true
					}
				}
			}
		}
		for _, arg := range n.Args {
			walkTemplateNode(arg, siteVars, dotIsSite, dep, calls, dynPartial)
		}
	case *parse.TemplateNode:
		*calls = append(*calls, n.Name)
		walkTemplateNode(n.Pipe, siteVars, dotIsSite, dep, calls, dynPartial)
	case *parse.IfNode:
		walkTemplateNode(n.Pipe, siteVars, dotIsSite, dep, calls, dynPartial)
		walkTemplateNode(n.List, siteVars, dotIsSite, dep, calls, dynPartial)
		walkTemplateNode(n.ElseList, siteVars, dotIsSite, dep, calls, dynPartial)
	case *parse.RangeNode:
		walkTemplateNode(n.Pipe, siteVars, dotIsSite, dep, calls, dynPartial)
		walkTemplateNode(n.List, siteVars, false, dep, calls, dynPartial)
		walkTemplateNode(n.ElseList, siteVars, dotIsSite, dep, calls, dynPartial)
	case *parse.WithNode:
		walkTemplateNode(n.Pipe, siteVars, dotIsSite, dep, calls, dynPartial)
		walkTemplateNode(n.List, siteVars, isSiteRefPipe(n.Pipe, siteVars), dep, calls, dynPartial)
		walkTemplateNode(n.ElseList, siteVars, dotIsSite, dep, calls, dynPartial)
	case *parse.FieldNode:
		merge(depFromIdents(n.Ident, dotIsSite))
	case *parse.VariableNode:
		fromSite := len(n.Ident) > 0 && siteVars[n.Ident[0]]
		merge(depFromIdents(n.Ident, fromSite))
	case *parse.ChainNode:
		walkTemplateNode(n.Node, siteVars, dotIsSite, dep, calls, dynPartial)
		merge(depFromIdents(n.Field, isSiteRefExpr(n.Node, siteVars)))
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
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return rel, true
}

func buildSectionAPICaches(site *content.Site, cfg *config.Config, includeDrafts, includeFuture, includeExpired bool, now time.Time) map[string]*sectionAPICache {
	bySec := map[string][]*content.Page{}
	for _, p := range site.Pages {
		if p.Kind == "page" && pagePublishable(p, includeDrafts, includeFuture, includeExpired, now) {
			bySec[p.Section] = append(bySec[p.Section], p)
		}
	}
	out := make(map[string]*sectionAPICache, len(bySec))
	for sec, pages := range bySec {
		sort.Slice(pages, func(i, j int) bool { return pages[i].Date > pages[j].Date })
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
	var buf bytes.Buffer
	buf.WriteString("[\n")
	for i, b := range sc.itemJSON {
		if i > 0 {
			buf.WriteString(",\n")
		}
		buf.WriteString("  ")
		buf.Write(b)
	}
	buf.WriteString("\n]")
	return buf.Bytes()
}
