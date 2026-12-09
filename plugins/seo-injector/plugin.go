package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/iannil/huan/pkg/plugin"
)

var collectHTMLFiles = plugin.CollectHTMLFiles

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
	_, _ = p.ProcessOutput(ctx, outputDir, plugin.OutputDelta{Full: true})
	return nil // collection-not-interruption: log warning, don't abort
}

// ProcessOutput implements plugin.IncrementalPostBuildHook.
func (p *SEOInjector) ProcessOutput(ctx context.Context, outputDir string, delta plugin.OutputDelta) (plugin.OutputReport, error) {
	return plugin.RunIncrementalHTML(ctx, outputDir, delta, 0, p.logf, "seo-injector", func(_ context.Context, fp, out string) (bool, error) {
		return false, p.processFile(fp, out)
	})
}

// TransformHTML implements plugin.HTMLTransformHook, performing SEO meta tag
// injection in-memory right before Writer.Write persists the file.
func (p *SEOInjector) TransformHTML(relPath, src string) (string, error) {
	rel := filepath.ToSlash(strings.TrimPrefix(relPath, "/"))
	opts := &InjectOptions{
		DescriptionMaxLength: p.cfg.DescriptionMaxLength,
		DefaultOGImage:       p.cfg.DefaultOGImage,
		InjectOG:             p.cfg.InjectOG,
		InjectTwitter:        p.cfg.InjectTwitter,
		PageURL:              "/" + rel,
		PageKind:             p.guessKind(rel),
	}
	analysis, done := analyzeHTMLFast(src, opts)
	if done {
		return src, nil
	}
	opts.PageTitle = analysis.title
	return injectHTML(src, opts, analysis)
}

// processFile reads, injects, and writes a single HTML file.
func (p *SEOInjector) processFile(filePath, outputDir string) error {
	opts := &InjectOptions{
		DescriptionMaxLength: p.cfg.DescriptionMaxLength,
		DefaultOGImage:       p.cfg.DefaultOGImage,
		InjectOG:             p.cfg.InjectOG,
		InjectTwitter:        p.cfg.InjectTwitter,
	}
	// Fast path: peek only the first 8 KiB to check if </head> already contains
	// every required SEO meta tag, avoiding reading and copying 30–100 KiB bodies.
	if f, err := os.Open(filePath); err == nil {
		var peek [8192]byte
		n, rerr := f.Read(peek[:])
		_ = f.Close()
		if n > 0 && (rerr == nil || rerr.Error() == "EOF") {
			headChunk := string(peek[:n])
			headClose := strings.Index(headChunk, "</head>")
			if headClose < 0 {
				headClose = strings.Index(headChunk, "</HEAD>")
			}
			if headClose >= 0 && headHasAllMetaZeroParse(headChunk[:headClose], opts) {
				return nil
			}
		}
	}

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

	src := string(data)
	opts.PageURL = urlPath
	opts.PageKind = p.guessKind(rel)
	analysis, done := analyzeHTMLFast(src, opts)
	if done {
		return nil
	}
	opts.PageTitle = analysis.title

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
var (
	_ plugin.IncrementalPostBuildHook = (*SEOInjector)(nil)
	_ plugin.HTMLTransformHook        = (*SEOInjector)(nil)
)
