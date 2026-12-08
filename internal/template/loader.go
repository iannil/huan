package template

import (
	"fmt"
	"html/template"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/iannil/huan/internal/theme"
)

// Loader discovers and loads template files from a theme and local layouts.
type Loader struct {
	themeDir, layoutsDir string
	funcMap              template.FuncMap
	themeManager         *theme.Manager
}

var (
	loadMu  sync.Mutex
	tmplRef *template.Template
)

// SetActiveTemplate updates the fallback template reference used by partial calls.
func SetActiveTemplate(t *template.Template) { loadMu.Lock(); tmplRef = t; loadMu.Unlock() }

// NewLoader creates a template loader for a site directory and disk theme.
func NewLoader(sourceDir, themeName string, funcMap template.FuncMap) *Loader {
	return NewLoaderWithTheme(sourceDir, filepath.Join(sourceDir, "layouts"), funcMap, nil, themeName)
}

// NewLoaderWithTheme creates a template loader with optional theme plugin support.
func NewLoaderWithTheme(sourceDir, layoutsDir string, funcMap template.FuncMap, themeMgr *theme.Manager, themeName ...string) *Loader {
	name := ""
	if len(themeName) > 0 {
		name = themeName[0]
	}
	return &Loader{themeDir: filepath.Join(sourceDir, "themes", name, "layouts"), layoutsDir: layoutsDir, funcMap: funcMap, themeManager: themeMgr}
}

func makePartialFunc(lookup func(string) *template.Template) func(string, interface{}) (template.HTML, error) {
	return func(name string, ctx interface{}) (template.HTML, error) {
		t := lookup("partials/" + name)
		if t == nil {
			return "", fmt.Errorf("partial not found: %s", name)
		}
		var buf strings.Builder
		if err := t.Execute(&buf, ctx); err != nil {
			return "", err
		}
		return template.HTML(buf.String()), nil
	}
}

const defaultRSSTemplate = "{{- printf \"<?xml version=\\\"1.0\\\" encoding=\\\"utf-8\\\" standalone=\\\"yes\\\"?>\" | safeHTML }}\n" +
	"<rss version=\"2.0\" xmlns:atom=\"http://www.w3.org/2005/Atom\">\n  <channel>\n" +
	"    <title>{{ if eq .Title .Site.Title }}{{ .Site.Title }}{{ else }}{{ with .Title }}{{ . }} on {{ end }}{{ .Site.Title }}{{ end }}</title>\n" +
	"    <link>{{ .Permalink }}</link>\n" +
	"    <description>Recent content {{ if ne .Title .Site.Title }}{{ with .Title }}in {{ . }} {{ end }}{{ end }}on {{ .Site.Title }}</description>\n" +
	"    <generator>Hugo</generator>\n" +
	"    <language>{{ site.Language.LanguageCode }}</language>{{ with .Site.Copyright }}\n" +
	"    <copyright>{{ . }}</copyright>{{ end }}{{ if not .Date.IsZero }}\n" +
	"    <lastBuildDate>{{ rssLastBuildDate . | safeHTML }}</lastBuildDate>{{ end }}\n" +
	"    {{- with .OutputFormats.Get \"RSS\" }}\n    {{ printf \"<atom:link href=%q rel=\\\"self\\\" type=%q />\" .Permalink .MediaType.Type | safeHTML }}\n    {{- end }}\n" +
	"    {{- $limit := .Site.Config.Services.RSS.Limit -}}{{- $pages := .RegularPages -}}{{- if ge $limit 1 -}}{{- $pages = $pages | first $limit -}}{{- end -}}\n" +
	"    {{- range $pages }}\n    <item>\n      <title>{{ .Title }}</title>\n      <link>{{ .Permalink }}</link>\n" +
	"      <pubDate>{{ .PublishDate.Format \"Mon, 02 Jan 2006 15:04:05 -0700\" | safeHTML }}</pubDate>\n      <guid>{{ .Permalink }}</guid>\n" +
	"      <description>{{ .Summary | transform_XMLEscape | safeHTML }}</description>\n    </item>\n    {{- end }}\n  </channel>\n</rss>"

const defaultSitemapTemplate = "{{ printf \"<?xml version=\\\"1.0\\\" encoding=\\\"utf-8\\\" standalone=\\\"yes\\\"?>\" | safeHTML }}\n" +
	"<urlset xmlns=\"http://www.sitemaps.org/schemas/sitemap/0.9\"\n  xmlns:xhtml=\"http://www.w3.org/1999/xhtml\">\n" +
	"  {{ range where .Pages \"Sitemap.Disable\" \"ne\" true }}\n    {{- if .Permalink -}}\n  <url>\n" +
	"    <loc>{{ .Permalink }}</loc>{{ if not .Lastmod.IsZero }}\n    <lastmod>{{ safeHTML ( .Lastmod.Format \"2006-01-02T15:04:05-07:00\" ) }}</lastmod>{{ end }}{{ with .Sitemap.ChangeFreq }}\n" +
	"    <changefreq>{{ . }}</changefreq>{{ end }}{{ if ge .Sitemap.Priority 0.0 }}\n    <priority>{{ .Sitemap.Priority }}</priority>{{ end }}{{ range .TranslationLinks }}\n" +
	"    <xhtml:link rel=\"alternate\" hreflang=\"{{ .Lang }}\" href=\"{{ .URL }}\"/>{{ end }}\n  </url>\n    {{- end -}}\n  {{ end }}\n</urlset>"

// LoadAll loads all templates and returns a ready-to-clone factory template.
func (l *Loader) LoadAll() (*template.Template, error) {
	loadMu.Lock()
	defer loadMu.Unlock()
	templates := map[string]string{
		"_internal/disqus.html": `<!-- disqus disabled -->`, "_internal/google_analytics.html": ``,
		"_internal/google_analytics_async.html": ``, "_internal/opengraph.html": ``,
		"_internal/schema.html": ``, "_internal/twitter_cards.html": ``,
	}
	var activeTheme theme.ThemePlugin
	if l.themeManager != nil {
		activeTheme = l.themeManager.Active()
	}
	if activeTheme != nil {
		for _, entry := range activeTheme.Templates() {
			templates[entry["path"]] = entry["content"]
		}
	}
	for _, layer := range []struct{ dir, label string }{{l.themeDir, "theme"}, {l.layoutsDir, "layouts"}} {
		if err := l.walkDir(layer.dir, templates); err != nil {
			return nil, fmt.Errorf("load %s: %w", layer.label, err)
		}
	}
	tmpl := template.New("").Funcs(l.funcMap)
	if activeTheme != nil && len(activeTheme.FuncMap()) > 0 {
		tmpl.Funcs(activeTheme.FuncMap())
	}
	partialFn := makePartialFunc(func(name string) *template.Template { return tmplRef.Lookup(name) })
	tmpl.Funcs(template.FuncMap{"partial": partialFn, "partialCached": partialFn, "site": func() *SiteContext { return nil }})
	templates["_default/rss.xml"], templates["_default/sitemap.xml"] = defaultRSSTemplate, defaultSitemapTemplate
	for name, content := range templates {
		if _, err := tmpl.New(name).Parse(replaceDottedFuncs(content)); err != nil {
			return nil, fmt.Errorf("parse template %s: %w", name, err)
		}
	}
	tmplRef = tmpl
	return tmpl, nil
}
func (l *Loader) walkDir(dir string, templates map[string]string) error {
	if _, err := os.Stat(dir); err != nil {
		return nil
	}
	return filepath.Walk(dir, func(path string, info fs.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		if ext := filepath.Ext(path); ext != ".html" && ext != ".xml" && ext != ".json" {
			return nil
		}
		relPath, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("read %s: %w", path, err)
		}
		templates[filepath.ToSlash(relPath)] = string(data)
		return nil
	})
}

// Scratch provides template-scoped mutable storage; Map is a generic string-keyed map.
type (
	Scratch struct{ data map[string]interface{} }
	Map     map[string]interface{}
)

// NewScratch returns an empty Scratch store.
func NewScratch() *Scratch                                       { return &Scratch{data: map[string]interface{}{}} }
func (s *Scratch) Set(key string, value interface{}) interface{} { s.data[key] = value; return "" }
func (s *Scratch) Get(key string) interface{}                    { return s.data[key] }
func asAnySlice(v interface{}) ([]interface{}, bool) {
	if s, ok := v.([]interface{}); ok {
		return s, true
	}
	ps, ok := v.(PageSlice)
	return []interface{}(ps), ok
}

// Add appends to slices or sums matching int, float64, or string values.
func (s *Scratch) Add(key string, value interface{}) interface{} {
	existing, ok := s.data[key]
	if !ok {
		if sl, isSlice := asAnySlice(value); isSlice {
			s.data[key] = slices.Clone(sl)
		} else {
			s.data[key] = value
		}
		return ""
	}
	if ex, isSlice := asAnySlice(existing); isSlice {
		if sl, valSlice := asAnySlice(value); valSlice {
			s.data[key] = append(ex, sl...)
		} else {
			s.data[key] = append(ex, value)
		}
		return ""
	}
	switch v := value.(type) {
	case int:
		if e, ok := existing.(int); ok {
			s.data[key] = e + v
		}
	case float64:
		if e, ok := existing.(float64); ok {
			s.data[key] = e + v
		}
	case string:
		if e, ok := existing.(string); ok {
			s.data[key] = e + v
		}
	}
	return ""
}

// ToURLize converts s into a Hugo-compatible URL slug with uppercase percent-encoding.
func ToURLize(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case r == ' ':
			b.WriteByte('-')
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' || r == '/':
			b.WriteRune(r)
		default:
			appendPercentEncoded(&b, r)
		}
	}
	return b.String()
}
func appendPercentEncoded(b *strings.Builder, r rune) {
	for _, c := range []byte(string(r)) {
		b.WriteString(percentEncode(c))
	}
}
func percentEncode(b byte) string {
	const hex = "0123456789ABCDEF"
	return string([]byte{'%', hex[b>>4], hex[b&0xF]})
}

var dottedFuncReplacer = strings.NewReplacer(
	"crypto.MD5", "crypto_MD5", "strings.RuneCount", "strings_RuneCount", "strings.Repeat", "strings_Repeat",
	"strings.Split", "strings_Split", "strings.Contains", "strings_Contains", "strings.HasPrefix", "strings_HasPrefix",
	"strings.ToUpper", "strings_ToUpper", "strings.ToLower", "strings_ToLower", "strings.ReplaceRE", "strings_ReplaceRE",
	"strings.Replace", "strings_Replace", "strings.TrimSpace", "strings_TrimSpace", "path.Base", "path_Base",
	"path.Dir", "path_Dir", "reflect.IsMap", "reflect_IsMap", "reflect.IsSlice", "reflect_IsSlice",
	"transform.XMLEscape", "transform_XMLEscape", "lang.FormatNumberCustom", "lang_FormatNumberCustom", "os.Getenv", "os_Getenv",
)

func replaceDottedFuncs(content string) string { return dottedFuncReplacer.Replace(content) }
