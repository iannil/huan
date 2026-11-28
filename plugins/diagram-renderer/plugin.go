package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/iannil/huan/pkg/plugin"
)

// DiagramRenderer renders diagram fenced code blocks to inline SVG via Kroki.
type DiagramRenderer struct {
	cfg   Config
	cache *Cache
	kroki *KrokiClient
	logf  func(string, ...any)
}

// New creates a DiagramRenderer from cfg.
func New(cfg *Config) *DiagramRenderer {
	if cfg == nil {
		cfg = DefaultConfig()
	}
	return &DiagramRenderer{
		cfg:   *cfg,
		cache: NewCache(cfg.CacheDir),
		kroki: NewKrokiClient(cfg.KrokiURL, time.Duration(cfg.TimeoutMs)*time.Millisecond),
		logf:  func(string, ...any) {},
	}
}

// SetLogf sets the logger function.
func (p *DiagramRenderer) SetLogf(fn func(string, ...any)) { p.logf = fn }

// Name returns the plugin's unique identifier.
func (p *DiagramRenderer) Name() string { return "diagram_renderer" }

// PluginMetadata returns human-readable metadata.
func (p *DiagramRenderer) PluginMetadata() plugin.PluginMeta {
	return plugin.PluginMeta{
		Version:    "0.1.0",
		Author:     "huan team",
		Tags:       []string{"diagram", "mermaid", "kroki", "svg"},
		IsOfficial: true,
	}
}

// ConfigSchema returns the plugin.Schema for config validation.
func (p *DiagramRenderer) ConfigSchema() plugin.Schema { return p.cfg.ConfigSchema() }

// collectHTMLFiles walks outputDir recursively for every .html file.
func collectHTMLFiles(outputDir string) ([]string, error) {
	var files []string
	err := filepath.WalkDir(outputDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && isHTMLName(d.Name()) {
			files = append(files, path)
		}
		return nil
	})
	return files, err
}

// isHTMLName is the eligibility filter shared by the full walk
// (collectHTMLFiles) and the incremental selection (changedHTMLFiles).
func isHTMLName(name string) bool {
	return strings.HasSuffix(strings.ToLower(name), ".html")
}

// changedHTMLFiles maps delta.Changed (slash paths relative to outputDir) to
// the absolute paths a full walk would also have returned. Paths that no
// longer exist or are directories are skipped; any other stat error keeps
// the path so processFile reports it.
func changedHTMLFiles(outputDir string, changed []string) []string {
	var files []string
	for _, rel := range changed {
		if !isHTMLName(path.Base(rel)) {
			continue
		}
		filePath := filepath.Join(outputDir, filepath.FromSlash(rel))
		info, err := os.Stat(filePath)
		if errors.Is(err, fs.ErrNotExist) || (err == nil && info.IsDir()) {
			continue
		}
		files = append(files, filePath)
	}
	return files
}

// relSlash returns filePath relative to outputDir as a slash path, the form
// OutputReport.Unsettled expects.
func relSlash(outputDir, filePath string) string {
	rel, err := filepath.Rel(outputDir, filePath)
	if err != nil {
		return filepath.ToSlash(filePath)
	}
	return filepath.ToSlash(rel)
}

// OnOutputWritten scans output HTML and renders diagram blocks to SVG.
func (p *DiagramRenderer) OnOutputWritten(ctx context.Context, outputDir string) error {
	_, _ = p.processAll(ctx, outputDir)
	return nil // collection-not-interruption: failures are logged only
}

// ProcessOutput implements plugin.IncrementalPostBuildHook. A full delta runs
// the same code as OnOutputWritten. An incremental delta processes only the
// changed HTML files: the result for one file depends only on its bytes, its
// path relative to outputDir, the config and the content-keyed SVG cache /
// Kroki, so unchanged files still hold the previous build's result. The
// plugin derives no files in outputDir, so delta.Removed needs no action.
// Pages with a diagram that fell back (Kroki unreachable or failing) and
// pages that could not be processed are reported as unsettled, so the next
// build renders them again.
func (p *DiagramRenderer) ProcessOutput(ctx context.Context, outputDir string, delta plugin.OutputDelta) (plugin.OutputReport, error) {
	if delta.Full {
		unsettled, err := p.processAll(ctx, outputDir)
		return plugin.OutputReport{Unsettled: unsettled}, err
	}
	if !p.active() {
		return plugin.OutputReport{}, nil
	}
	unsettled, err := p.processFiles(ctx, outputDir, changedHTMLFiles(outputDir, delta.Changed))
	return plugin.OutputReport{Unsettled: unsettled}, err
}

// active reports whether the plugin renders anything at all.
func (p *DiagramRenderer) active() bool {
	return p.cfg.Enabled && len(p.cfg.Languages) > 0
}

// processAll is the full run shared by OnOutputWritten and a full
// ProcessOutput: walk outputDir and process every HTML file. It returns the
// unsettled files and a non-nil error when the scan failed or ctx was
// cancelled.
func (p *DiagramRenderer) processAll(ctx context.Context, outputDir string) ([]string, error) {
	if !p.active() {
		p.logf("diagram-renderer: disabled or no languages, skipping\n")
		return nil, nil
	}
	files, err := collectHTMLFiles(outputDir)
	if err != nil {
		p.logf("diagram-renderer: scan %s: %v\n", outputDir, err)
		return nil, fmt.Errorf("scan %s: %w", outputDir, err)
	}
	return p.processFiles(ctx, outputDir, files)
}

// processFiles runs processFile over files in order. It returns the
// unsettled files (processing failed, or a diagram fell back) as sorted
// slash paths relative to outputDir, and ctx.Err() when ctx was cancelled
// before all files were processed.
func (p *DiagramRenderer) processFiles(ctx context.Context, outputDir string, files []string) ([]string, error) {
	var unsettled []string
	for _, fp := range files {
		select {
		case <-ctx.Done():
			p.logf("diagram-renderer: cancelled\n")
			sort.Strings(unsettled)
			return unsettled, ctx.Err()
		default:
		}
		fellBack, err := p.processFile(ctx, fp, outputDir)
		if err != nil {
			p.logf("diagram-renderer: %s: %v\n", fp, err)
		}
		if err != nil || fellBack {
			unsettled = append(unsettled, relSlash(outputDir, fp))
		}
	}
	sort.Strings(unsettled)
	return unsettled, nil
}

// processFile renders every diagram block in one HTML file. fellBack reports
// whether at least one block used the fallback because Kroki failed.
func (p *DiagramRenderer) processFile(ctx context.Context, filePath, outputDir string) (fellBack bool, err error) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return false, fmt.Errorf("read: %w", err)
	}
	rel, err := filepath.Rel(outputDir, filePath)
	if err != nil {
		return false, fmt.Errorf("rel: %w", err)
	}
	if !p.kindAllowed(p.guessKind(rel)) {
		return false, nil
	}

	src := string(data)
	blocks := findDiagramBlocks(src, p.cfg.Languages)
	if len(blocks) == 0 {
		return false, nil
	}

	needMermaidJS := false
	for _, b := range blocks {
		replacement, injectJS, blockFellBack := p.renderBlock(ctx, b)
		src = strings.Replace(src, b.Full, replacement, 1)
		if injectJS {
			needMermaidJS = true
		}
		if blockFellBack {
			fellBack = true
		}
	}
	if needMermaidJS {
		src = injectMermaidJS(src, p.cfg.MermaidJS)
	}

	if src == string(data) {
		return fellBack, nil
	}
	if err := os.WriteFile(filePath, []byte(src), 0644); err != nil {
		return fellBack, fmt.Errorf("write: %w", err)
	}
	return fellBack, nil
}

// renderBlock returns the replacement HTML for one diagram block, whether the
// page needs mermaid.js injected, and whether the fallback was used because
// Kroki failed. It tries cache, then Kroki, then fallback.
func (p *DiagramRenderer) renderBlock(ctx context.Context, b diagramBlock) (replacement string, injectJS, fellBack bool) {
	key := p.cache.Key(b.Lang, b.Source)
	if svg, ok := p.cache.Get(key); ok {
		p.logf("diagram-renderer: cache hit lang=%s hash=%s\n", b.Lang, key)
		return wrapSVG(svg, b.Lang, p.cfg.FigureClass), false, false
	}
	svg, err := p.kroki.Render(ctx, b.Lang, b.Source)
	if err != nil {
		p.logf("diagram-renderer: WARN kroki failed lang=%s: %v; falling back\n", b.Lang, err)
		replacement, injectJS = fallbackReplacement(b, &p.cfg)
		return replacement, injectJS, true
	}
	if putErr := p.cache.Put(key, svg); putErr != nil {
		p.logf("diagram-renderer: cache put lang=%s: %v\n", b.Lang, putErr)
	}
	p.logf("diagram-renderer: rendered lang=%s hash=%s\n", b.Lang, key)
	return wrapSVG(svg, b.Lang, p.cfg.FigureClass), false, false
}

// kindAllowed applies include/exclude kind filters.
func (p *DiagramRenderer) kindAllowed(kind string) bool {
	if len(p.cfg.IncludeKinds) > 0 && !contains(p.cfg.IncludeKinds, kind) {
		return false
	}
	if len(p.cfg.ExcludeKinds) > 0 && contains(p.cfg.ExcludeKinds, kind) {
		return false
	}
	return true
}

// guessKind infers a page kind from its relative path (matches html-injector).
func (p *DiagramRenderer) guessKind(relPath string) string {
	if relPath == "index.html" || relPath == "/index.html" {
		return "home"
	}
	if strings.HasSuffix(relPath, "/index.html") && !strings.Contains(relPath, "/page/") {
		return "section"
	}
	return "page"
}

func contains(slice []string, target string) bool {
	for _, s := range slice {
		if s == target {
			return true
		}
	}
	return false
}

// Compile-time interface assertions.
var _ plugin.PostBuildHook = (*DiagramRenderer)(nil)
var _ plugin.IncrementalPostBuildHook = (*DiagramRenderer)(nil)
var _ plugin.SchemaProvider = (*DiagramRenderer)(nil)
