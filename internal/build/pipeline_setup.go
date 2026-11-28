package build

// pipeline_setup.go: stage 3 (templates + i18n + writer) and stage 4
// (siteCtx + per-page context + link relationships).

import (
	"fmt"
	"html/template"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/iannil/huan/internal/build/cache"
	"github.com/iannil/huan/internal/content"
	"github.com/iannil/huan/internal/i18n"
	"github.com/iannil/huan/internal/output"
	tmpl "github.com/iannil/huan/internal/template"
)

// sameDir reports whether two paths refer to the same directory. Used as a
// safety guard: the daemon builds with OutputDir == SourceDir, and wiping
// the source would be catastrophic.
func sameDir(a, b string) bool {
	absA, errA := filepath.Abs(a)
	absB, errB := filepath.Abs(b)
	if errA != nil || errB != nil {
		return false
	}
	return filepath.Clean(absA) == filepath.Clean(absB)
}

// setupTemplatesAndWriter loads templates + i18n bundle, configures the
// renderer with the cfg.BaseURL FuncMap, and constructs the writer with
// minify + canonify options matching cfg.
//
// Order matters: SetI18nBundle must happen BEFORE FuncMap is built (so
// i18nFunc reads the right bundle), and BEFORE any template that calls
// `i18n` is executed.
func (p *pipeline) setupTemplatesAndWriter() error {
	p.bindSnapshot()
	if p.cfg.ShouldCleanPublishDir() && !sameDir(p.opts.OutputDir, p.opts.SourceDir) && p.snapshotAllowsClean() {
		if err := p.opts.Timings.Measure(p.timingScope, "setup templates + writer/cleanup", func() error { return p.cleanPublishDir() }); err != nil {
			return fmt.Errorf("clean publish dir: %w", err)
		}
	}
	var tmpls *template.Template
	err := p.opts.Timings.Measure(p.timingScope, "templates", func() error {
		var err error
		tmpls, err = tmpl.LoadAllTemplates(p.opts.SourceDir, p.cfg.BaseURL, p.themeManager)
		return err
	})
	if err != nil {
		return err
	}
	p.tmpls = tmpls

	p.i18nBundle = p.loadI18nBundle()
	// Keep SetI18nBundle for callers that still rely on package state
	// (e.g. templates loaded before FuncMapWithI18n). New render FuncMaps
	// bind the bundle directly so parallel language builds do not race.
	tmpl.SetI18nBundle(p.i18nBundle)

	templateCount := 0
	for range tmpls.Templates() {
		templateCount++
	}
	p.logf("  Templates:    %d\n", templateCount)

	p.renderer = tmpl.NewRenderer(tmpls, tmpl.FuncMapWithI18n(p.cfg.BaseURL, p.i18nBundle))

	if p.cfg.Minify {
		p.writer = output.NewWriterWithMinify(p.opts.OutputDir)
	} else {
		p.writer = output.NewWriter(p.opts.OutputDir)
	}
	// Enable canonifyURLs to rewrite root-relative paths to absolute URLs.
	// The rewrite observer feeds the post-write asset gate: every root-relative
	// asset URL must resolve inside this language's own output, so a missing
	// stylesheet fails the build instead of shipping an unstyled page.
	p.assetRefs = newAssetRefs()
	p.writer.SetCanonify(output.CanonifyOptions{
		BaseURL:   p.cfg.BaseURL,
		OnRewrite: p.assetRefs.record,
	})
	p.attachSnapshot()
	return nil
}

// cleanPublishDir removes prior output without blocking the build: the
// publish dir is renamed aside (instant) and deleted by a background
// goroutine while rendering proceeds into a fresh directory. waitCleanup
// must run before the build returns so no trash survives process exit.
// Falls back to synchronous removal when the rename fails.
func (p *pipeline) cleanPublishDir() error {
	if _, err := os.Stat(p.opts.OutputDir); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	trash := fmt.Sprintf("%s.trash-%d",
		strings.TrimRight(p.opts.OutputDir, string(filepath.Separator)), time.Now().UnixNano())
	if err := os.Rename(p.opts.OutputDir, trash); err != nil {
		return output.CleanPublishDir(p.opts.OutputDir)
	}
	p.cleanupWg.Add(1)
	go func() {
		defer p.cleanupWg.Done()
		_ = os.RemoveAll(trash)
	}()
	return nil
}

// waitCleanup blocks until any background publish-dir deletion finishes.
func (p *pipeline) waitCleanup() {
	p.cleanupWg.Wait()
}

// loadI18nBundle loads translations for the current language. Multi-language
// builds load ONLY the current lang file from theme + project; single-lang
// builds load all files (backward compat).
//
// The two-mode branch (multi vs single) preserves the pre-existing behavior
// captured in build.go before the BuildSite refactor — see ADR 0007.
func (p *pipeline) loadI18nBundle() *i18n.Bundle {
	bundle := i18n.New()
	currentLang := p.cfg.LanguageCode
	if p.cfg.IsMultiLanguage() && currentLang != "" {
		// Multi-language: load only the current language file.
		themeFile := filepath.Join(p.opts.SourceDir, "themes", DetectThemeName(p.opts.SourceDir), "i18n", currentLang+".yaml")
		if _, err := os.Stat(themeFile); err == nil {
			_ = bundle.LoadFile(themeFile)
		}
		projectFile := filepath.Join(p.opts.SourceDir, "i18n", currentLang+".yaml")
		if _, err := os.Stat(projectFile); err == nil {
			_ = bundle.LoadFile(projectFile)
		}
		p.logf("  i18n bundle:  %s (%d keys)\n", currentLang, bundle.Keys())
	} else {
		// Single-language backward compat: load all files in i18n/ dirs.
		themeDir := filepath.Join(p.opts.SourceDir, "themes", DetectThemeName(p.opts.SourceDir), "i18n")
		if _, err := os.Stat(themeDir); err == nil {
			_ = bundle.LoadDir(themeDir)
		}
		projectDir := filepath.Join(p.opts.SourceDir, "i18n")
		if _, err := os.Stat(projectDir); err == nil {
			_ = bundle.LoadDir(projectDir)
		}
	}
	return bundle
}

// buildContexts constructs the site-wide SiteContext, one per-page Context
// per sitePage, and wires Page↔Page link relationships (Prev/Next/Parent).
// After this stage, every page has a fully populated Context ready for
// template rendering.
func (p *pipeline) buildContexts() {
	siteCtx := tmpl.NewSiteContext(p.site, p.cfg)
	siteCtx.AvailableTranslations = p.opts.AvailableTranslations

	lookup := map[*content.Page]*tmpl.Context{}

	// Resolve ContextCache from PipelineCache, if available.
	// Clear it at the start of each build to prevent stale *content.Page
	// pointers from accumulating across incremental builds. ContextCache
	// is scoped to a single build; it does not survive across builds.
	var ctxCache *cache.ContextCache
	if p.opts.PipelineCache != nil {
		ctxCache = p.opts.PipelineCache.ContextCache
		ctxCache.Clear()
	}

	for _, pg := range p.site.Pages {
		// Try cache hit (matching page version).
		if ctxCache != nil {
			if cached := ctxCache.Get(pg); cached != nil {
				lookup[pg] = cached
				continue
			}
		}
		// Cache miss: build new context and cache it.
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

	p.siteCtx = siteCtx
	p.lookup = lookup
}
