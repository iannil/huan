package build

// pipeline.go holds the Pipeline type that orchestrates BuildSite stages.
// See build.go::BuildSite for the entry point and Result/Options types.

import (
	"context"
	"crypto/sha256"
	"fmt"
	"html/template"
	"os"
	"path/filepath"
	"runtime"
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
	"github.com/iannil/huan/internal/shortcode"
	"github.com/iannil/huan/internal/taxonomy"
	tmpl "github.com/iannil/huan/internal/template"
	"github.com/iannil/huan/internal/theme"
	pkgplugin "github.com/iannil/huan/pkg/plugin"
)

// pipeline holds the accumulated state across build stages. Each stage is a
// method on *pipeline that reads prior state and produces the next piece.
//
// Why a struct (not a chain of free functions): the stages share 6+
// long-lived values (cfg, site, siteCtx, lookup, writer, renderer) plus
// options/result. A struct keeps these out of every function signature and
// lets each stage read what it needs without ~10-arg plumbing.
type pipeline struct {
	inputs      *buildInputs
	timingScope string
	opts        Options
	logf        func(string, ...any)
	result      *Result

	// themeManager, if non-nil, is used to discover theme hooks
	// that participate in the build pipeline.
	themeManager *theme.Manager

	// Stage 1 (loadConfig)
	cfg *config.Config
	now time.Time

	// cleanupWg tracks background publish-dir deletion started in stage 4;
	// waitCleanup must run before the build returns.
	cleanupWg sync.WaitGroup

	// Stage 2 (loadContent)
	pages []*content.Page
	data  map[string]interface{}
	site  *content.Site

	// Stage 3 (setupRendering)
	scRegistry *shortcode.Registry
	md         *markdown.Renderer
	markupHash [sha256.Size]byte
	tmpls      *template.Template
	i18nBundle *i18n.Bundle
	renderer   *tmpl.Renderer
	writer     *output.Writer

	// assetRefs collects root-relative asset URLs seen in rendered pages so
	// the post-write asset gate can verify each one exists in this output.
	assetRefs *assetRefs

	// snap is this language's snapshot session; nil when opts.Snapshot is nil.
	// See pipeline_incremental.go.
	snap *snapshot.LangSession

	// Stage 4 (buildContext)
	siteCtx *tmpl.SiteContext
	lookup  map[*content.Page]*tmpl.Context

	// Stage 5 (renderPages) — renderedCount and errors accumulate into result.
}

// runOnContentLoaded invokes any registered build.Hook.OnContentLoaded plugins.
// Collection-not-interruption: failures log a warning but do not abort.
// workerCount returns the concurrent worker budget for this pipeline.
func (p *pipeline) workerCount() int {
	if p.opts.MaxWorkers > 0 {
		return p.opts.MaxWorkers
	}
	n := runtime.GOMAXPROCS(0)
	if n < 1 {
		return 1
	}
	return n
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
			continue
		}
		if modified != nil {
			p.pages = modified
			p.logf("  hook %s: OnContentLoaded modified pages (%d)\n", hook.Name(), len(modified))
		}
	}
}

// runOnPageRendered invokes any registered build.Hook.OnPageRendered plugins.
func (p *pipeline) runOnPageRendered(pg *content.Page) {
	if p.opts.PluginRegistry == nil {
		return
	}
	for _, h := range p.opts.PluginRegistry.All() {
		hook, ok := h.(Hook)
		if !ok {
			continue
		}
		if err := p.opts.Timings.Measure(p.timingScope, "pages render + write/hook "+hook.Name(), func() error { return hook.OnPageRendered(context.Background(), pg) }); err != nil {
			p.logf("  WARN: hook %s OnPageRendered %s: %v\n", hook.Name(), pg.RelPath, err)
		}
	}
}

// runOnOutputWritten invokes registered build.Hook and pkg/plugin.PostBuildHook
// plugins after output is written. build.Hook (compiled-in, rich pages) takes
// precedence; .so plugins reach the pipeline via PostBuildHook. Collection-not-
// interruption: failures log a warning but do not abort.
func (p *pipeline) runOnOutputWritten() {
	if p.opts.PluginRegistry == nil {
		return
	}
	for _, h := range p.opts.PluginRegistry.All() {
		// Incremental-capable hooks (build.Hook or .so) use ProcessOutput
		// instead of OnOutputWritten, in full builds too.
		if ih, ok := h.(pkgplugin.IncrementalPostBuildHook); ok {
			p.runProcessOutput(ih)
			continue
		}
		if hook, ok := h.(Hook); ok {
			if err := p.opts.Timings.Measure(p.timingScope, "static + finalize/hook "+hook.Name(), func() error { return hook.OnOutputWritten(context.Background(), p.opts.OutputDir) }); err != nil {
				p.logf("  WARN: hook %s OnOutputWritten: %v\n", hook.Name(), err)
				p.noteHookFailure()
			}
			continue
		}
		if pbh, ok := h.(pkgplugin.PostBuildHook); ok {
			if err := p.opts.Timings.Measure(p.timingScope, "static + finalize/hook "+pbh.Name(), func() error { return pbh.OnOutputWritten(context.Background(), p.opts.OutputDir) }); err != nil {
				p.logf("  WARN: hook %s OnOutputWritten: %v\n", pbh.Name(), err)
				p.noteHookFailure()
			}
		}
	}
}

// newPipeline initializes the struct with options + result. Stages mutate it.
func newPipeline(opts Options) *pipeline {
	scope := "site"
	if opts.CfgOverride != nil && opts.CfgOverride.LanguageCode != "" {
		scope = opts.CfgOverride.LanguageCode
	}
	return &pipeline{
		timingScope:  scope,
		opts:         opts,
		logf:         opts.logf(),
		result:       &Result{},
		now:          time.Now(),
		themeManager: opts.ThemeManager,
	}
}

// --- Stage 1: Load + apply config ---

// loadConfig resolves cfg from CfgOverride (per-language path) or disk,
// then applies serve-mode overrides (BaseURLOverride, MinifyOverride).
//
// All side effects on cfg are confined to this stage — later stages see a
// stable cfg that doesn't shift under them.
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

	// serve mode overrides cfg.BaseURL so all in-site absolute URLs point at
	// the dev server. Empty = use cfg.BaseURL as-is (production build).
	if p.opts.BaseURLOverride != "" {
		p.cfg.BaseURL = p.opts.BaseURLOverride
	}
	if p.opts.MinifyOverride != nil {
		p.cfg.Minify = *p.opts.MinifyOverride
	}

	// Per-language Params overrides are applied by BuildMultiSite when it
	// clones the master cfg (see applyLanguageParams in multisite.go); this
	// stage only logs which language the current build renders.
	if p.cfg.IsMultiLanguage() && !p.cfg.IsDefaultLanguageCurrent() {
		p.logf("  i18n: per-language params for %s\n", p.cfg.LanguageCode)
	}

	p.logf("Building site: %s\n", p.cfg.Title)
	p.logf("  Source:      %s\n", p.opts.SourceDir)
	p.logf("  Output:      %s\n", p.opts.OutputDir)
	p.logf("  BaseURL:     %s\n", p.cfg.BaseURL)
	return nil
}

// --- Stage 2: Load content + data files ---

// loadContent scans content/, applies the optional PageFilter (per-language
// subsets), and loads data/*.yaml. The returned site has Taxonomies set up
// by buildContentTree; this stage only loads raw pages + data.
//
// When ContentCache is available (via opts.PipelineCache), it's used to
// skip re-loading unchanged files, speeding up incremental and JIT builds.
func (p *pipeline) loadContent() error {
	contentDir := filepath.Join(p.opts.SourceDir, "content")

	if err := p.checkStaleTranslations(contentDir); err != nil {
		return err
	}

	// Resolve content cache from PipelineCache, if available.
	var contentCache *cache.ContentCache
	if p.opts.PipelineCache != nil {
		contentCache = p.opts.PipelineCache.ContentCache
	}

	if p.inputs != nil {
		if err := p.opts.Timings.Measure(p.timingScope, "load content/language copy", func() error {
			p.pages = make([]*content.Page, len(p.inputs.pages))
			for i, pg := range p.inputs.pages {
				copied := cloneInputPage(pg)
				p.pages[i] = copied
			}
			p.data = cloneInputData(p.inputs.data).(map[string]interface{})
			return nil
		}); err != nil {
			return err
		}
	} else if contentCache != nil {
		pages, err := p.loadContentWithCache(contentDir, contentCache)
		if err != nil {
			return fmt.Errorf("load content: %w", err)
		}
		p.pages = pages
		// Populate ContentCache with freshly loaded pages so subsequent
		// calls (e.g. JITRenderFast) can benefit from cached content.
		for _, pg := range pages {
			relPath := pg.RelPath
			contentCache.GetOrLoad(relPath, func(path string) (*content.Page, time.Time, error) {
				fi, serr := os.Stat(pg.FilePath)
				if serr != nil {
					return nil, time.Time{}, serr
				}
				return pg, fi.ModTime(), nil
			})
		}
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
	// Sidecars share normalized RelPath keys. Store only retained language
	// copies so excluded variants cannot replace the JIT cache entries.
	if p.inputs != nil && contentCache != nil {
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

	// Invoke OnContentLoaded hooks
	p.runOnContentLoaded()

	return nil
}

// loadContentWithCache loads pages and populates the ContentCache for use
// by JITRenderFast. This always uses content.LoadDir to get fresh data,
// then writes each page into the cache using the efficient Store method.
// The cache is a write-through cache for JITRenderFast, not a read-through
// cache for full/incremental builds. This ensures correctness: full builds
// and incremental builds always see fresh content from disk, while
// JITRenderFast benefits from cached content.
func (p *pipeline) loadContentWithCache(contentDir string, contentCache *cache.ContentCache) ([]*content.Page, error) {
	allPages, err := content.LoadDirWithCache(contentDir, p.opts.ParseCache, nil)
	if err != nil {
		return nil, err
	}

	// Populate the cache with freshly loaded pages so JITRenderFast can
	// benefit from cached content. Uses Store for single-lock writes
	// instead of Invalidate+GetOrLoad (which does double-checked locking).
	loaded := make([]*content.Page, 0, len(allPages))
	for _, pg := range allPages {
		fi, serr := os.Stat(pg.FilePath)
		if serr != nil {
			return nil, serr
		}
		contentCache.Store(pg.RelPath, pg, fi.ModTime())
		loaded = append(loaded, pg)
	}

	return loaded, nil
}

// checkStaleTranslations surfaces stale .en.md sidecars (source_hash
// mismatch). In strict mode (CI), fails the build; locally, logs warnings.
func (p *pipeline) checkStaleTranslations(contentDir string) error {
	if !p.cfg.IsMultiLanguage() {
		return nil
	}
	if p.inputs != nil {
		return p.reportStaleTranslations(p.inputs.stale, p.inputs.staleErr)
	}
	report, err := checkStaleTranslations(contentDir)
	return p.reportStaleTranslations(report, err)
}

func (p *pipeline) reportStaleTranslations(report *I18nStaleReport, err error) error {
	if err != nil {
		p.logf("  WARN: i18n stale check error: %v\n", err)
		return nil
	}
	if report.Checked == 0 && report.Stale == 0 && report.Missing == 0 {
		return nil
	}
	p.logf("  i18n stale check: %d checked, %d stale, %d missing source_hash\n",
		report.Checked, report.Stale, report.Missing)
	if strictI18nEnabled() && (report.Stale > 0 || report.Missing > 0) {
		return fmt.Errorf("%s", report.Error())
	}
	if report.Stale > 0 || report.Missing > 0 {
		p.logf("  WARN: stale translations found:\n%s\n",
			report.Error())
	}
	return nil
}

// --- Stage 3: Render Markdown per page, build content tree, taxonomies ---

// renderMarkdownAndTree runs shortcode expansion + goldmark rendering on
// each page, computes Plain/WordCount/Summary, then builds the content tree
// (sections, hierarchy) and the tag/category taxonomies.
func (p *pipeline) renderMarkdownAndTree() error {
	p.scRegistry = shortcode.NewRegistry()
	p.md = markdown.NewRenderer(&p.cfg.Markup)
	if p.opts.MarkdownCache != nil {
		var err error
		p.markupHash, err = markdownConfigDigest(p.cfg.Markup)
		if err != nil {
			return fmt.Errorf("hash markup config: %w", err)
		}
	}

	// Register theme shortcodes if the active theme provides them.
	if p.themeManager != nil {
		if tp := p.themeManager.Active(); tp != nil {
			if sp, ok := tp.(theme.ShortcodeProvider); ok {
				for name, handler := range sp.Shortcodes() {
					// Convert pkgplugin.ShortcodeHandler to shortcode.Handler:
					// the plugin-layer handler receives a simpler context (Params + Inner).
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
		// Pages are independent: goldmark Convert is stateless per call, the
		// shortcode registry is read-only after setup, and each goroutine only
		// mutates its own page. Render concurrently with a bounded worker pool.
		maxWorkers := p.workerCount()
		sem := make(chan struct{}, maxWorkers)
		var wg sync.WaitGroup
		var errMu sync.Mutex
		var firstErr error

		for _, pg := range p.pages {
			if pg.RawContent == "" {
				continue
			}
			errMu.Lock()
			failed := firstErr != nil
			errMu.Unlock()
			if failed {
				break
			}
			wg.Add(1)
			sem <- struct{}{}
			go func(pg *content.Page) {
				defer wg.Done()
				defer func() { <-sem }()
				if err := p.renderPageMarkdown(pg); err != nil {
					errMu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					errMu.Unlock()
				}
			}(pg)
		}
		wg.Wait()
		if firstErr != nil {
			return firstErr
		}
		return nil
	}); err != nil {
		return err
	}
	return p.opts.Timings.Measure(p.timingScope, "tree + taxonomy", func() error {
		site, err := content.BuildTree(p.pages, p.cfg, p.opts.SourceDir)
		if err != nil {
			return fmt.Errorf("build tree: %w", err)
		}
		site.Data = p.data
		p.site = site
		p.buildTaxonomies()
		return nil
	})
}

// renderPageMarkdown expands shortcodes, renders Markdown to HTML, and
// computes Plain/WordCount/Summary. Pulled out so the loop body stays flat.
func (p *pipeline) renderPageMarkdown(pg *content.Page) error {
	expanded, err := p.scRegistry.Expand(pg.RawContent, pg, nil)
	if err != nil {
		return fmt.Errorf("shortcode %s: %w", pg.RelPath, err)
	}
	var key markdownKey
	if p.opts.MarkdownCache != nil {
		key = markdownContentKey(pg.RawContent, expanded, p.markupHash)
		if cached, ok := p.opts.MarkdownCache.get(key); ok {
			pg.Content = template.HTML(cached.HTML)
			pg.Plain = cached.Plain
			pg.Summary = template.HTML(cached.Summary)
			pg.WordCount = cached.WordCount
			return nil
		}
	}
	html, err := p.md.Render(expanded)
	if err != nil {
		return fmt.Errorf("render %s: %w", pg.RelPath, err)
	}
	pg.Content = template.HTML(html)

	// Plain + WordCount from rendered HTML (matches Hugo's word counting).
	plain := StripHTMLTagsForSummary(html)
	pg.Plain = plain
	pg.WordCount = CountWordsInPlain(plain)

	// Summary: content up to <!--more--> marker, else first ~120 words
	// truncated at the enclosing block boundary (Hugo's behavior).
	if idx := strings.Index(pg.RawContent, "<!--more-->"); idx >= 0 {
		before := pg.RawContent[:idx]
		if beforeHTML, err := p.md.Render(before); err == nil {
			pg.Summary = template.HTML(beforeHTML)
		} else {
			// Preserve the previous behavior: summary failures are ignored and
			// leave the page's summary untouched, but must never be cached.
			return nil
		}
	} else {
		pg.Summary = template.HTML(TruncateHTMLToBlockBoundary(string(pg.Content), 120))
	}
	p.opts.MarkdownCache.put(key, markdownValue{HTML: html, Plain: pg.Plain, Summary: string(pg.Summary), WordCount: pg.WordCount})
	return nil
}

// Most pages contain no shortcodes, so their raw and expanded bodies are equal.
// Reuse that digest without a second full-body byte allocation and hash.
func markdownContentKey(raw, expanded string, markup [sha256.Size]byte) markdownKey {
	rawHash := sha256.Sum256([]byte(raw))
	expandedHash := rawHash
	if expanded != raw {
		expandedHash = sha256.Sum256([]byte(expanded))
	}
	return markdownKey{Raw: rawHash, Expanded: expandedHash, Markup: markup}
}

// buildTaxonomies constructs the tag taxonomy from site.Pages (all non-draft
// pages including hidden/never-listed) and converts to content.Taxonomy.
// Also stores original-cased tag names so term-page titles render as Hugo
// does (e.g. "FANFAN on ...") while URL paths use the lowercased key.
func (p *pipeline) buildTaxonomies() {
	taxonomies, originalCases := taxonomy.BuildAllWithOriginalCase(p.site.Pages)
	taxCount := 0
	if tax, ok := taxonomies["tags"]; ok {
		taxCount = len(tax)
	}
	p.logf("  Tags:         %d unique\n", taxCount)
	converted := map[string]content.Taxonomy{}
	for name, tax := range taxonomies {
		entry := content.Taxonomy{}
		for term, pages := range tax {
			entry[term] = pages
		}
		converted[name] = entry
	}
	p.site.Taxonomies = converted
	p.site.TaxonomyOriginalCase = originalCases
}

// populateCache fills the PipelineCache with reusable rendering state
// after a successful full build. Called by BuildSite when opts.PipelineCache
// is non-nil.
func (p *pipeline) populateCache(cache *PipelineCache) {
	cache.Templates = p.tmpls
	cache.I18nBundle = p.i18nBundle
	cache.SCRegistry = p.scRegistry
	cache.MDRenderer = p.md
	cache.SiteCfg = p.cfg
	// A Writer with a snapshot recorder attached is bound to this build's
	// session; reusing it would record a later build into a finished one.
	if p.snap == nil {
		cache.Writer = p.writer
	}
	cache.Renderer = p.renderer
	cache.BuiltAt = time.Now()
}

// measureVoid records accumulated render failures without changing stage control flow.
func (p *pipeline) measureVoid(stage string, fn func()) {
	if p.opts.Timings == nil {
		fn()
		return
	}
	start := time.Now()
	before := p.result.Errors
	fn()
	p.opts.Timings.Record(p.timingScope, stage, time.Since(start), p.result.Errors > before)
}
