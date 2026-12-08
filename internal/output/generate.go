package output

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/tdewolff/minify/v2"
	"github.com/tdewolff/minify/v2/css"
	"github.com/tdewolff/minify/v2/html"
	"github.com/tdewolff/minify/v2/js"
	mjson "github.com/tdewolff/minify/v2/json"
	"github.com/tdewolff/minify/v2/svg"
	"github.com/tdewolff/minify/v2/xml"

	"github.com/iannil/huan/internal/config"
	"github.com/iannil/huan/internal/content"
)

// Minifier wraps tdewolff/minify with Hugo-compatible settings.
type Minifier struct{ m *minify.M }

// NewMinifier creates a minifier matching Hugo's tdewolff settings.
func NewMinifier() *Minifier {
	m := minify.New()
	m.Add("text/html", &html.Minifier{KeepDocumentTags: true, KeepEndTags: true, KeepSpecialComments: true, KeepDefaultAttrVals: true})
	m.Add("text/css", &css.Minifier{})
	m.Add("application/javascript", &js.Minifier{})
	m.Add("text/javascript", &js.Minifier{})
	m.Add("application/json", &mjson.Minifier{})
	m.Add("image/svg+xml", &svg.Minifier{})
	m.Add("application/xml", &xml.Minifier{})
	m.Add("text/xml", &xml.Minifier{})
	return &Minifier{m: m}
}

// Minify applies the media-type minifier for relPath, returning content unchanged on failure.
func (mi *Minifier) Minify(relPath, content string) string {
	if mi != nil {
		if mt := mediaTypeForExt(relPath); mt != "" {
			if out, err := mi.m.String(mt, content); err == nil {
				return out
			}
		}
	}
	return content
}

// MinifyBytes is the byte-slice variant of Minify.
func (mi *Minifier) MinifyBytes(relPath string, data []byte) []byte {
	if mi != nil {
		if mt := mediaTypeForExt(relPath); mt != "" {
			var buf bytes.Buffer
			if mi.m.Minify(mt, &buf, bytes.NewReader(data)) == nil {
				return buf.Bytes()
			}
		}
	}
	return data
}

func mediaTypeForExt(p string) string {
	switch strings.ToLower(filepath.Ext(p)) {
	case ".html", ".htm":
		return "text/html"
	case ".css":
		return "text/css"
	case ".js", ".mjs":
		return "application/javascript"
	case ".json":
		return "application/json"
	case ".svg":
		return "image/svg+xml"
	case ".xml":
		return "application/xml"
	}
	return ""
}

// WriteFileFunc writes data verbatim to a slash-separated relative output path.
type WriteFileFunc func(relPath string, data []byte) error

func dirWriteFunc(outputDir string) WriteFileFunc {
	return func(relPath string, data []byte) error {
		return os.WriteFile(filepath.Join(outputDir, filepath.FromSlash(relPath)), data, 0o644)
	}
}

// ContentItem is a single content entry in the API output.
type ContentItem struct {
	Title       string   `json:"title"`
	URL         string   `json:"url"`
	Date        string   `json:"date"`
	Description string   `json:"description,omitempty"`
	Summary     string   `json:"summary,omitempty"`
	Plain       string   `json:"plain,omitempty"`
	Tags        []string `json:"tags,omitempty"`
}

// GenerateContentAPI writes /api/{section}.json for each top-level section.
func GenerateContentAPI(outputDir string, site *content.Site, cfg *config.Config, includeDrafts, includeFuture, includeExpired bool, now time.Time) error {
	if err := os.MkdirAll(filepath.Join(outputDir, "api"), 0o755); err != nil {
		return fmt.Errorf("mkdir api: %w", err)
	}
	return GenerateContentAPIWith(dirWriteFunc(outputDir), site, cfg, includeDrafts, includeFuture, includeExpired, now)
}

// GenerateContentAPIWith writes each api/{section}.json through write.
func GenerateContentAPIWith(write WriteFileFunc, site *content.Site, cfg *config.Config, includeDrafts, includeFuture, includeExpired bool, now time.Time) error {
	sections := map[string][]ContentItem{}
	for _, p := range site.Pages {
		if p.Kind != "page" || (p.Draft && !includeDrafts) ||
			(!includeFuture && !p.PublishDateParsed.IsZero() && p.PublishDateParsed.After(now)) ||
			(!includeExpired && !p.ExpiryDateParsed.IsZero() && p.ExpiryDateParsed.Before(now)) {
			continue
		}
		sections[p.Section] = append(sections[p.Section], ContentItem{
			Title: p.Title, URL: cfg.BaseURL + strings.TrimPrefix(p.URL, "/"), Date: p.Date,
			Description: p.Description, Summary: string(p.Summary), Plain: p.Plain, Tags: p.Tags,
		})
	}
	for section, items := range sections {
		sort.Slice(items, func(i, j int) bool { return items[i].Date > items[j].Date })
		data, err := json.MarshalIndent(items, "", "  ")
		if err != nil {
			return fmt.Errorf("marshal %s: %w", section, err)
		}
		rel := "api/" + section + ".json"
		if err := write(rel, data); err != nil {
			return fmt.Errorf("write %s: %w", rel, err)
		}
	}
	return nil
}

// GenerateLlmsTxt writes /llms.txt from layouts/llms.txt or a config-derived default.
func GenerateLlmsTxt(outputDir, sourceDir string, cfg *config.Config) error {
	return GenerateLlmsTxtWith(dirWriteFunc(outputDir), sourceDir, cfg)
}

// GenerateLlmsTxtWith writes /llms.txt through write.
func GenerateLlmsTxtWith(write WriteFileFunc, sourceDir string, cfg *config.Config) error {
	if data, err := os.ReadFile(filepath.Join(sourceDir, "layouts", "llms.txt")); err == nil {
		return write("llms.txt", data)
	}
	var buf strings.Builder
	fmt.Fprintf(&buf, "# %s\n\n", cfg.Title)
	if cfg.Params.Description != "" {
		fmt.Fprintf(&buf, "> %s\n\n", cfg.Params.Description)
	}
	if cfg.Params.SubTitle != "" {
		fmt.Fprintf(&buf, "%s\n\n", cfg.Params.SubTitle)
	}
	if len(cfg.Params.MainSections) > 0 {
		buf.WriteString("## Content\n\n")
		for _, s := range cfg.Params.MainSections {
			fmt.Fprintf(&buf, "- [%s](%s%s/)\n", s, cfg.BaseURL, s)
		}
		buf.WriteString("\n")
	}
	fmt.Fprintf(&buf, "## Links\n\n- [Home](%s)\n", cfg.BaseURL)
	if cfg.Sitemap.Filename != "" {
		fmt.Fprintf(&buf, "- [Sitemap](%s%s)\n", cfg.BaseURL, cfg.Sitemap.Filename)
	}
	return write("llms.txt", []byte(buf.String()))
}
