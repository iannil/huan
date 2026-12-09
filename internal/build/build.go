package build

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/iannil/huan/internal/build/snapshot"
	"github.com/iannil/huan/internal/config"
	"github.com/iannil/huan/internal/content"
	"github.com/iannil/huan/internal/output"
	"github.com/iannil/huan/internal/plugin"
	tmpl "github.com/iannil/huan/internal/template"
	"github.com/iannil/huan/internal/theme"
)

type (
	Hook interface {
		plugin.Plugin
		OnContentLoaded(ctx context.Context, pages []*content.Page) ([]*content.Page, error)
		OnPageRendered(ctx context.Context, page *content.Page) error
		OnOutputWritten(ctx context.Context, outputDir string) error
	}
	Options struct {
		Timings                                                                             *Timings
		MarkdownCache                                                                       *MarkdownCache
		ParseCache                                                                          *content.ParseCache
		SourceDir, OutputDir, LiveReloadURL, BaseURLOverride, StaticRoot, PersistentSnapDir string
		IncludeDrafts, IncludeFuture, IncludeExpired, InjectLiveReload                      bool
		CheckStaticParity, ParallelLanguages, DetachTrashCleanup, AllowInPlaceDiff          bool
		MinifyOverride                                                                      *bool
		Logf                                                                                func(format string, args ...any)
		CfgOverride                                                                         *config.Config
		PageFilter                                                                          func(*content.Page) bool
		AvailableTranslations                                                               map[string]map[string]bool
		AfterBuild                                                                          func(*Result, RenderPageFunc) error
		AfterBuildSite                                                                      func(*content.Site) error
		PluginRegistry                                                                      *plugin.Registry
		ThemeManager                                                                        *theme.Manager
		EnsurePlugins                                                                       func() (*plugin.Registry, *theme.Manager)
		StaticExclude                                                                       []string
		MaxWorkers                                                                          int
		Engine                                                                              *IncrementalEngine
		PersistentHeader                                                                    *snapshot.Header
		inPlacePrev                                                                         *output.InPlaceIndex
		inPlacePrefix                                                                       string
		inPlaceRecord, inPlaceSkip, inPlaceNoClean                                          bool
	}
	RenderPageFunc func(pg *content.Page) (string, error)
	Result         struct {
		PagesRendered, FilesWritten, Errors, MissingAssets, MissingStatic int
		BytesWritten                                                      int64
		Duration                                                          time.Duration
	}
	TimingEntry struct {
		Scope, Stage string
		Duration     time.Duration
		Failed       bool
	}
	Timings struct {
		mu      sync.Mutex
		entries []TimingEntry
	}
	BuildDirSwapper struct {
		workers sync.WaitGroup
		cleanup func(string)
	}
)

func (o *Options) logf() func(string, ...any) {
	if o.Logf == nil {
		return func(format string, args ...any) { fmt.Printf(format, args...) }
	}
	return o.Logf
}

func BuildSite(opts Options) (*Result, error) { return buildSiteWithInputs(opts, nil) }

func buildSiteWithInputs(opts Options, inputs *buildInputs) (*Result, error) {
	p, err := runBuildPipeline(opts, inputs)
	if p == nil {
		return nil, err
	}
	return p.result, err
}

func runBuildPipeline(opts Options, inputs *buildInputs) (*pipeline, error) {
	start, p := time.Now(), newPipeline(opts)
	p.inputs = inputs
	defer p.waitCleanup()
	if hooks := p.themeHooks(); hooks != nil {
		if err := opts.Timings.Measure(p.timingScope, "theme before render", func() error { return hooks.BeforeRender(context.Background()) }); err != nil {
			return nil, fmt.Errorf("theme before render: %w", err)
		}
	}
	if err := p.runPrepStages(true, ""); err != nil {
		return nil, err
	}
	p.measureVoid("contexts", p.buildContexts)
	var renderWg sync.WaitGroup
	var searchHomeCtx, pageHomeCtx *tmpl.Context
	if hc := FindHomeContext(p.lookup, p.site); hc != nil {
		cp1 := *hc
		cp1.Scratch = tmpl.NewScratch()
		searchHomeCtx = &cp1
		cp2 := *hc
		cp2.Scratch = tmpl.NewScratch()
		pageHomeCtx = &cp2
	}
	pagesDone := make(chan struct{})
	renderWg.Go(func() {
		defer close(pagesDone)
		p.measureVoid("pages render + write", p.renderPages)
	})
	renderWg.Go(func() {
		p.measureVoid("feeds + specials", func() { p.renderFeedsAndSpecialsWith(pageHomeCtx, searchHomeCtx, pagesDone) })
	})
	if p.staticCanOverlap() {
		p.staticCopied = true
		renderWg.Go(func() { p.measureVoid("static copy", p.copyStatic) })
	}
	renderWg.Wait()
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
	if opts.Engine != nil {
		opts.Engine.capturePipeline(p)
	}
	if opts.PersistentSnapDir != "" && opts.PersistentHeader != nil {
		_ = opts.Timings.Measure(p.timingScope, "save persistent state", func() error {
			return savePersistentState(p, opts.PersistentSnapDir, *opts.PersistentHeader)
		})
	}
	return p, nil
}

func (p *pipeline) themeHooks() theme.ThemeHooks {
	if p.themeManager != nil {
		hooks, _ := p.themeManager.Active().(theme.ThemeHooks)
		return hooks
	}
	return nil
}

func RenderPage(opts Options, pg *content.Page) (string, error) {
	p := newPipeline(opts)
	p.noClean = true
	defer p.waitCleanup()
	if err := p.runPrepStages(false, "RenderPage "); err != nil {
		return "", err
	}
	p.buildContexts()
	for _, cand := range p.site.Pages {
		if cand.RelPath == pg.RelPath {
			html, err := p.renderSinglePage(cand)
			if err != nil {
				return "", fmt.Errorf("RenderPage: %w", err)
			}
			return html, nil
		}
	}
	return "", fmt.Errorf("RenderPage: page not found: %s", pg.RelPath)
}

func ResolveSourceFromURL(pageURL string) string {
	u := strings.Trim(pageURL, "/")
	if u == "" {
		return "_index.md"
	}
	if !strings.Contains(u, "/") && u != "_index" {
		return u + "/_index.md"
	}
	return u + ".md"
}

func urlPart(wsURL, def string, get func(*url.URL) string) string {
	if u, err := url.Parse(wsURL); err == nil && get(u) != "" {
		return get(u)
	}
	return def
}
func portFromURL(wsURL string) string { return urlPart(wsURL, "1313", (*url.URL).Port) }
func hostFromURL(wsURL string) string { return urlPart(wsURL, "localhost", (*url.URL).Hostname) }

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

func maybeInjectLiveReload(html string, opts Options) string {
	if opts.InjectLiveReload && opts.LiveReloadURL != "" {
		return InjectLiveReload(html, opts.LiveReloadURL)
	}
	return html
}

func HasTemplateChanges(changedFiles []string, sourceDir string) bool {
	for _, f := range changedFiles {
		if rel, err := filepath.Rel(sourceDir, f); err == nil {
			rel = filepath.ToSlash(rel)
			if !strings.HasPrefix(rel, "../") && (rel == "huan.yaml" || strings.HasPrefix(rel, "layouts/") || strings.HasPrefix(rel, "i18n/") || strings.HasPrefix(rel, "themes/")) {
				return true
			}
		}
	}
	return false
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
	if c != nil {
		c.mu.Lock()
		c.entries = append(c.entries, TimingEntry{scope, stage, d, failed})
		c.mu.Unlock()
	}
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

func (s *BuildDirSwapper) Wait() { s.workers.Wait() }
func (s *BuildDirSwapper) Swap(liveDir, nextDir string) error {
	s.Wait()
	return swapBuildDir(liveDir, nextDir, func(oldDir string) {
		cleanup := s.cleanup
		if cleanup == nil {
			cleanup = func(path string) { _ = os.RemoveAll(path) }
		}
		s.workers.Go(func() { cleanup(oldDir) })
	})
}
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
