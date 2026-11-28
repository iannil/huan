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

	"github.com/iannil/huan/pkg/plugin"
)

// collectHTMLFiles walks outputDir recursively and returns every .html file at
// any depth (root level included). It replaces filepath.Glob("**/*.html"),
// which — because Go's Glob has no recursive ** — matched only files exactly
// one directory deep, silently skipping root and nested pages.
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

// Config is the HTML injector configuration from huan.yaml plugins.html_injector.*
type Config struct {
	Head         []string `yaml:"head"`
	BodyEnd      []string `yaml:"bodyEnd"`
	IncludeKinds []string `yaml:"includeKinds"`
	ExcludeKinds []string `yaml:"excludeKinds"`
}

// DefaultConfig returns a Config with sensible defaults (empty lists = no injection).
func DefaultConfig() *Config {
	return &Config{}
}

// ParseConfig parses raw yaml config into Config.
func ParseConfig(raw map[string]any) (*Config, error) {
	cfg := DefaultConfig()
	if raw == nil {
		return cfg, nil
	}
	if v, ok := raw["head"]; ok {
		items, err := toStringSlice(v)
		if err != nil {
			return nil, fmt.Errorf("head: %w", err)
		}
		cfg.Head = items
	}
	if v, ok := raw["bodyEnd"]; ok {
		items, err := toStringSlice(v)
		if err != nil {
			return nil, fmt.Errorf("bodyEnd: %w", err)
		}
		cfg.BodyEnd = items
	}
	if v, ok := raw["includeKinds"]; ok {
		items, err := toStringSlice(v)
		if err != nil {
			return nil, fmt.Errorf("includeKinds: %w", err)
		}
		cfg.IncludeKinds = items
	}
	if v, ok := raw["excludeKinds"]; ok {
		items, err := toStringSlice(v)
		if err != nil {
			return nil, fmt.Errorf("excludeKinds: %w", err)
		}
		cfg.ExcludeKinds = items
	}
	return cfg, nil
}

func toStringSlice(v any) ([]string, error) {
	switch val := v.(type) {
	case []string:
		return val, nil
	case []any:
		out := make([]string, 0, len(val))
		for _, item := range val {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("expected string, got %T", item)
			}
			out = append(out, s)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("expected array, got %T", v)
	}
}

// ConfigSchema returns the plugin.Schema for config validation.
func (c *Config) ConfigSchema() plugin.Schema {
	return plugin.Schema{Fields: []plugin.FieldSchema{
		{Key: "head", Type: "string_slice", Required: false, Description: "HTML fragments to inject before </head>"},
		{Key: "bodyEnd", Type: "string_slice", Required: false, Description: "HTML fragments to inject before </body>"},
		{Key: "includeKinds", Type: "string_slice", Required: false, Description: "only inject for these page kinds"},
		{Key: "excludeKinds", Type: "string_slice", Required: false, Description: "skip injection for these page kinds"},
	}}
}

// HTMLInjector is the build.Hook plugin that injects custom HTML fragments.
type HTMLInjector struct {
	cfg  Config
	logf func(string, ...any)
}

// New creates a new HTMLInjector plugin.
func New(cfg *Config) *HTMLInjector {
	if cfg == nil {
		cfg = DefaultConfig()
	}
	return &HTMLInjector{cfg: *cfg, logf: func(format string, args ...any) {}}
}

// SetLogf sets the logger function.
func (p *HTMLInjector) SetLogf(fn func(string, ...any)) {
	p.logf = fn
}

// Name returns the plugin name.
func (p *HTMLInjector) Name() string { return "html_injector" }

// PluginMetadata returns the plugin metadata.
func (p *HTMLInjector) PluginMetadata() plugin.PluginMeta {
	return plugin.PluginMeta{
		Version:    "0.1.0",
		Author:     "huan team",
		Tags:       []string{"html", "script", "css"},
		IsOfficial: true,
	}
}

// ConfigSchema returns the plugin.Schema for config validation.
func (p *HTMLInjector) ConfigSchema() plugin.Schema {
	return p.cfg.ConfigSchema()
}

// OnOutputWritten scans the output directory for HTML files and injects
// custom head/body HTML snippets.
func (p *HTMLInjector) OnOutputWritten(ctx context.Context, outputDir string) error {
	_, _ = p.processAll(ctx, outputDir)
	return nil // collection-not-interruption: failures are logged only
}

// ProcessOutput implements plugin.IncrementalPostBuildHook. A full delta runs
// the same code as OnOutputWritten. An incremental delta processes only the
// changed HTML files: the result for one file depends only on its bytes, its
// path relative to outputDir and the config, so unchanged files still hold
// the previous build's result. The plugin derives no files of its own, so
// delta.Removed needs no action. Files that could not be processed are
// reported as unsettled.
func (p *HTMLInjector) ProcessOutput(ctx context.Context, outputDir string, delta plugin.OutputDelta) (plugin.OutputReport, error) {
	if delta.Full {
		unsettled, err := p.processAll(ctx, outputDir)
		return plugin.OutputReport{Unsettled: unsettled}, err
	}
	if !p.hasSnippets() {
		return plugin.OutputReport{}, nil
	}
	unsettled, err := p.processFiles(ctx, outputDir, changedHTMLFiles(outputDir, delta.Changed))
	if err != nil {
		p.logf("html-injector: cancelled\n")
	}
	return plugin.OutputReport{Unsettled: unsettled}, err
}

// hasSnippets reports whether any fragment is configured; without one the
// plugin changes nothing.
func (p *HTMLInjector) hasSnippets() bool {
	return len(p.cfg.Head) > 0 || len(p.cfg.BodyEnd) > 0
}

// processAll is the full run shared by OnOutputWritten and a full
// ProcessOutput: walk outputDir and process every HTML file. It returns the
// files that could not be processed and a non-nil error when the scan failed
// or ctx was cancelled.
func (p *HTMLInjector) processAll(ctx context.Context, outputDir string) ([]string, error) {
	p.logf("html-injector: starting injection in %s\n", outputDir)
	p.logf("html-injector: head=%v bodyEnd=%v include=%v exclude=%v\n",
		p.cfg.Head, p.cfg.BodyEnd, p.cfg.IncludeKinds, p.cfg.ExcludeKinds)

	if !p.hasSnippets() {
		p.logf("html-injector: no snippets configured, skipping\n")
		return nil, nil
	}

	entries, err := collectHTMLFiles(outputDir)
	if err != nil {
		p.logf("html-injector: scan %s: %v\n", outputDir, err)
		return nil, fmt.Errorf("scan %s: %w", outputDir, err)
	}

	unsettled, err := p.processFiles(ctx, outputDir, entries)
	if err != nil {
		p.logf("html-injector: cancelled\n")
	}
	return unsettled, err
}

// processFiles runs processFile over files in order. It returns the files
// whose processing failed, as sorted slash paths relative to outputDir, and
// ctx.Err() when ctx was cancelled before all files were processed.
func (p *HTMLInjector) processFiles(ctx context.Context, outputDir string, files []string) ([]string, error) {
	var failed []string
	for _, filePath := range files {
		select {
		case <-ctx.Done():
			sort.Strings(failed)
			return failed, ctx.Err()
		default:
		}

		if err := p.processFile(filePath, outputDir); err != nil {
			p.logf("html-injector: %s: %v\n", filePath, err)
			failed = append(failed, relSlash(outputDir, filePath))
		}
	}
	sort.Strings(failed)
	return failed, nil
}

// processFile reads, injects, and writes a single HTML file.
func (p *HTMLInjector) processFile(filePath, outputDir string) error {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return fmt.Errorf("read: %w", err)
	}

	rel, err := filepath.Rel(outputDir, filePath)
	if err != nil {
		return fmt.Errorf("rel path: %w", err)
	}
	urlPath := "/" + strings.ReplaceAll(rel, string(filepath.Separator), "/")

	pageKind := p.guessKind(rel)

	result := injectHTML(string(data), &p.cfg, pageKind)
	if result == string(data) {
		return nil // no changes
	}

	p.logf("html-injector: injected into %s (kind=%s)\n", urlPath, pageKind)
	if err := os.WriteFile(filePath, []byte(result), 0644); err != nil {
		return fmt.Errorf("write: %w", err)
	}
	return nil
}

// guessKind tries to infer the page kind from the file path.
func (p *HTMLInjector) guessKind(relPath string) string {
	if relPath == "index.html" || relPath == "/index.html" {
		return "home"
	}
	if strings.HasSuffix(relPath, "/index.html") &&
		!strings.Contains(relPath, "/page/") {
		return "section"
	}
	return "page"
}

// injectHTML injects configured HTML fragments into the page content.
// Returns the modified HTML. If no injection is needed, returns the original.
func injectHTML(htmlSrc string, cfg *Config, pageKind string) string {
	if cfg == nil {
		return htmlSrc
	}

	// Check kind filters
	if len(cfg.IncludeKinds) > 0 {
		if !contains(cfg.IncludeKinds, pageKind) {
			return htmlSrc
		}
	}
	if len(cfg.ExcludeKinds) > 0 {
		if contains(cfg.ExcludeKinds, pageKind) {
			return htmlSrc
		}
	}

	// Inject Head fragments (before </head>)
	if len(cfg.Head) > 0 {
		headClose := strings.Index(htmlSrc, "</head>")
		if headClose >= 0 {
			injection := "\n" + strings.Join(cfg.Head, "\n") + "\n"
			htmlSrc = htmlSrc[:headClose] + injection + htmlSrc[headClose:]
		}
	}

	// Inject BodyEnd fragments (before </body>)
	if len(cfg.BodyEnd) > 0 {
		bodyClose := strings.Index(htmlSrc, "</body>")
		if bodyClose >= 0 {
			injection := "\n" + strings.Join(cfg.BodyEnd, "\n") + "\n"
			htmlSrc = htmlSrc[:bodyClose] + injection + htmlSrc[bodyClose:]
		}
	}

	return htmlSrc
}

func contains(slice []string, target string) bool {
	for _, s := range slice {
		if s == target {
			return true
		}
	}
	return false
}

// Ensure compile-time interface satisfaction.
var _ plugin.Plugin = (*HTMLInjector)(nil)
var _ plugin.SchemaProvider = (*HTMLInjector)(nil)
var _ plugin.IncrementalPostBuildHook = (*HTMLInjector)(nil)
