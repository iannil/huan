package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"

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

// Config is the SEO injector configuration from huan.yaml plugins.seo_injector.*
type Config struct {
	DescriptionMaxLength int    `yaml:"descriptionMaxLength"`
	DefaultOGImage       string `yaml:"defaultOGImage"`
	InjectOG             bool   `yaml:"injectOG"`
	InjectTwitter        bool   `yaml:"injectTwitter"`
}

// DefaultConfig returns a Config with sensible defaults.
func DefaultConfig() *Config {
	return &Config{
		DescriptionMaxLength: 160,
		InjectOG:             true,
		InjectTwitter:        true,
	}
}

// ParseConfig parses raw yaml config into Config.
func ParseConfig(raw map[string]any) (*Config, error) {
	cfg := DefaultConfig()
	if raw == nil {
		return cfg, nil
	}
	if v, ok := raw["descriptionMaxLength"]; ok {
		if f, ok := toFloat64(v); ok {
			cfg.DescriptionMaxLength = int(f)
		} else {
			return nil, fmt.Errorf("descriptionMaxLength: expected number, got %T", v)
		}
	}
	if v, ok := raw["defaultOGImage"]; ok {
		if s, ok := v.(string); ok {
			cfg.DefaultOGImage = s
		} else {
			return nil, fmt.Errorf("defaultOGImage: expected string, got %T", v)
		}
	}
	if v, ok := raw["injectOG"]; ok {
		if b, ok := v.(bool); ok {
			cfg.InjectOG = b
		} else {
			return nil, fmt.Errorf("injectOG: expected bool, got %T", v)
		}
	}
	if v, ok := raw["injectTwitter"]; ok {
		if b, ok := v.(bool); ok {
			cfg.InjectTwitter = b
		} else {
			return nil, fmt.Errorf("injectTwitter: expected bool, got %T", v)
		}
	}
	return cfg, nil
}

func toFloat64(v any) (float64, bool) {
	switch val := v.(type) {
	case float64:
		return val, true
	case int:
		return float64(val), true
	case int64:
		return float64(val), true
	default:
		return 0, false
	}
}

// ConfigSchema returns the plugin.Schema for config validation.
func (c *Config) ConfigSchema() plugin.Schema {
	return plugin.Schema{Fields: []plugin.FieldSchema{
		{Key: "descriptionMaxLength", Type: "int", Required: false, Default: 160, Description: "meta description 最大长度"},
		{Key: "defaultOGImage", Type: "string", Required: false, Description: "默认 OG image 路径"},
		{Key: "injectOG", Type: "bool", Required: false, Default: true, Description: "是否注入 OG 标签"},
		{Key: "injectTwitter", Type: "bool", Required: false, Default: true, Description: "是否注入 Twitter Card 标签"},
	}}
}

// SEOInjector is the build.Hook plugin that injects SEO meta tags.
type SEOInjector struct {
	cfg  Config
	logf func(string, ...any)
}

// New creates a new SEOInjector plugin.
func New(cfg *Config) *SEOInjector {
	if cfg == nil {
		cfg = DefaultConfig()
	}
	return &SEOInjector{cfg: *cfg, logf: func(format string, args ...any) {}}
}

// SetLogf sets the logger function.
func (p *SEOInjector) SetLogf(fn func(string, ...any)) {
	p.logf = fn
}

// Name returns the plugin name.
func (p *SEOInjector) Name() string { return "seo_injector" }

// PluginMetadata returns the plugin metadata.
func (p *SEOInjector) PluginMetadata() plugin.PluginMeta {
	return plugin.PluginMeta{
		Version:    "0.1.0",
		Author:     "huan team",
		Tags:       []string{"seo", "og", "twitter"},
		IsOfficial: true,
	}
}

// OnOutputWritten scans the output directory for HTML files and injects missing SEO meta tags.
func (p *SEOInjector) OnOutputWritten(ctx context.Context, outputDir string) error {
	_, _ = p.processAll(ctx, outputDir)
	return nil // collection-not-interruption: log warning, don't abort
}

// ProcessOutput implements plugin.IncrementalPostBuildHook. A full delta runs
// the same code as OnOutputWritten. An incremental delta processes only the
// changed HTML files: the result for one file depends only on its bytes, its
// path relative to outputDir and the config, so unchanged files still hold
// the previous build's result. The plugin derives no files of its own, so
// delta.Removed needs no action. Files that could not be processed are
// reported as unsettled.
func (p *SEOInjector) ProcessOutput(ctx context.Context, outputDir string, delta plugin.OutputDelta) (plugin.OutputReport, error) {
	if delta.Full {
		unsettled, err := p.processAll(ctx, outputDir)
		return plugin.OutputReport{Unsettled: unsettled}, err
	}
	unsettled, err := p.processFiles(ctx, outputDir, changedHTMLFiles(outputDir, delta.Changed))
	return plugin.OutputReport{Unsettled: unsettled}, err
}

// processAll is the full run shared by OnOutputWritten and a full
// ProcessOutput: walk outputDir and process every HTML file. It returns the
// files that could not be processed and a non-nil error when the scan failed
// or ctx was cancelled.
func (p *SEOInjector) processAll(ctx context.Context, outputDir string) ([]string, error) {
	entries, err := collectHTMLFiles(outputDir)
	if err != nil {
		p.logf("seo-injector: scan %s: %v\n", outputDir, err)
		return nil, fmt.Errorf("scan %s: %w", outputDir, err)
	}
	return p.processFiles(ctx, outputDir, entries)
}

// processFiles runs processFile over files concurrently. It returns the
// files whose processing failed, as sorted slash paths relative to
// outputDir, and ctx.Err() when ctx was cancelled before all files were
// started.
func (p *SEOInjector) processFiles(ctx context.Context, outputDir string, files []string) ([]string, error) {
	// Files are independent read-modify-write units; cap concurrency to avoid APFS lock thrashing.
	maxWorkers := min(max(runtime.GOMAXPROCS(0), 1), 6)
	sem := make(chan struct{}, maxWorkers)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var failed []string

	for _, filePath := range files {
		select {
		case <-ctx.Done():
			p.logf("seo-injector: cancelled\n")
			wg.Wait()
			sort.Strings(failed)
			return failed, ctx.Err()
		default:
		}

		wg.Add(1)
		sem <- struct{}{}
		go func(filePath string) {
			defer wg.Done()
			defer func() { <-sem }()
			if err := p.processFile(filePath, outputDir); err != nil {
				p.logf("seo-injector: %s: %v\n", filePath, err)
				mu.Lock()
				failed = append(failed, relSlash(outputDir, filePath))
				mu.Unlock()
			}
		}(filePath)
	}
	wg.Wait()
	sort.Strings(failed)
	return failed, nil
}

// processFile reads, injects, and writes a single HTML file.
func (p *SEOInjector) processFile(filePath, outputDir string) error {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return fmt.Errorf("read: %w", err)
	}

	// Compute relative URL
	rel, err := filepath.Rel(outputDir, filePath)
	if err != nil {
		return fmt.Errorf("rel path: %w", err)
	}
	// Convert filesystem path to URL path. On Windows, use ToSlash.
	urlPath := "/" + strings.ReplaceAll(rel, string(filepath.Separator), "/")

	// Own one string for parsing and injection; converting twice copies the
	// whole document twice. Description text is extracted only when needed.
	src := string(data)
	analysis := analyzeHTML(src)

	opts := &InjectOptions{
		DescriptionMaxLength: p.cfg.DescriptionMaxLength,
		DefaultOGImage:       p.cfg.DefaultOGImage,
		InjectOG:             p.cfg.InjectOG,
		InjectTwitter:        p.cfg.InjectTwitter,
		PageURL:              urlPath, // relative to site root; caller should prepend baseURL if needed
		PageKind:             p.guessKind(rel),
		PageTitle:            analysis.title,
	}

	result, err := injectHTML(src, opts, analysis)
	if err != nil {
		return fmt.Errorf("inject: %w", err)
	}

	if result == src {
		return nil // no changes
	}

	if err := os.WriteFile(filePath, []byte(result), 0644); err != nil {
		return fmt.Errorf("write: %w", err)
	}
	return nil
}

// guessKind tries to infer the page kind from the file path.
func (p *SEOInjector) guessKind(relPath string) string {
	// Files in the root (index.html) are "home"
	if relPath == "index.html" || relPath == "/index.html" {
		return "home"
	}
	// Section index files — but exclude pagination paths like /page/2/index.html
	if strings.HasSuffix(relPath, "/index.html") &&
		!strings.Contains(relPath, "/page/") {
		return "section"
	}
	// Everything else is a page
	return "page"
}

// Ensure compile-time interface satisfaction.
var _ plugin.IncrementalPostBuildHook = (*SEOInjector)(nil)
