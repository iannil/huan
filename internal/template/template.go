package template

import (
	"bytes"
	"cmp"
	"crypto/md5"
	"encoding/json"
	"fmt"
	"html/template"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	texttmpl "text/template"
	"text/template/parse"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/alecthomas/chroma/v2"
	chromahtml "github.com/alecthomas/chroma/v2/formatters/html"
	"github.com/alecthomas/chroma/v2/lexers"
	"github.com/alecthomas/chroma/v2/styles"
	"github.com/iannil/huan/internal/config"
	"github.com/iannil/huan/internal/content"
	"github.com/iannil/huan/internal/i18n"
	"github.com/iannil/huan/internal/markdown"
	"github.com/iannil/huan/internal/theme"
	cjkfriendly "github.com/tats-u/goldmark-cjk-friendly/v2"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
	goldmarkhtml "github.com/yuin/goldmark/renderer/html"
	"gopkg.in/yaml.v3"
)

type (
	Context struct {
		Title, Type, Slug, Description, Author, Image, FeaturedImage, Section, Kind string
		Plain, RawContent, RelPermalink, Permalink                                  string
		PageLanguage, LanguagePrefix, DataPlural                                    string
		Date, Lastmod                                                               time.Time
		Draft, Hidden, Paginated, IsDefaultLanguage                                 bool
		Tags, Keywords                                                              []string
		Weight, WordCount, ReadingTime                                              int
		Content, Summary                                                            template.HTML
		Params                                                                      map[string]interface{}
		Build                                                                       config.BuildConfig
		Cascade                                                                     config.CascadeConfig
		Sitemap                                                                     config.SitemapPageConfig
		File                                                                        *FileInfo
		Site                                                                        *SiteContext
		Pages, RegularPages, RegularPagesRecursive                                  PageSlice
		Parent                                                                      *Context
		paginatorCache                                                              *PaginatorContext
		pagBox                                                                      *atomic.Pointer[PaginatorContext]
		OutputFormats                                                               *PageOutputFormats
		Data                                                                        interface{}
		Scratch                                                                     *Scratch
		DataTerms                                                                   []TermSummaryExternal
		Data_                                                                       *TaxonomyDataContext
		TranslationLinks                                                            []TranslationLink
	}
	SiteContext struct {
		Title, BaseURL, LanguageCode, Copyright string
		Language                                *LanguageContext
		Params, Data                            map[string]interface{}
		Menus                                   map[string][]config.MenuItem
		Pages, RegularPages                     PageSlice
		Taxonomies                              map[string]TaxonomyContext
		Config                                  *config.Config
		Author                                  *AuthorContext
		OutputFormats                           *OutputFormatsContext
		AvailableTranslations                   map[string]map[string]bool
	}
	TranslationLink struct {
		Lang, LanguageName, URL, RelPermalink string
		IsCurrent                             bool
	}
	FileInfo             struct{ Path, Dir, BaseFileName string }
	LanguageContext      struct{ LanguageCode, LanguageName, LanguageDirection string }
	AuthorContext        struct{ Name string }
	MediaType            struct{ Type string }
	OutputFormat         struct{ Name, MediaType, BaseName, Rel string }
	OutputFormatsContext struct{ Formats []OutputFormat }
	PageOutputFormats    struct{ formats []PageOutputFormat }
	PageOutputFormat     struct {
		Name, Rel, Permalink, RelPermalink string
		MediaType                          MediaType
	}
	TermSummaryExternal struct {
		Name  string
		Pages PageSlice
		Count int
	}
	TermsList    []TermSummaryExternal
	DataAccessor struct {
		Terms  TermsList
		Plural string
		Pages  PageSlice
	}
	TaxonomyContext     map[string][]*Context
	TaxonomyDataContext struct{ Terms TaxonomyTerms }
	TaxonomyTerms       []TermCount
	TermCount           struct {
		Term  string
		Pages []*Context
		Count int
	}
	PaginatorContext struct {
		PageNumber, PagerSize, TotalPages int
		URL                               string
		Pages                             PageSlice
		HasPrev, HasNext                  bool
		Prev, Next, First, Last           *PaginatorContext
	}
	PageSlice   []interface{}
	CompareFunc func(a, b string) int
	DateGroup   struct {
		Key   string
		Pages PageSlice
	}
	Renderer struct {
		tmpl                  *template.Template
		textTmpl              *texttmpl.Template
		funcMap               template.FuncMap
		workers               sync.Pool
		partialBufs           sync.Pool
		partialCache          sync.Map
		purePartials          map[string]bool
		siteInvariantPartials map[string]bool
	}
	renderWorker struct {
		tmpl     *template.Template
		textTmpl *texttmpl.Template
		site     *SiteContext
		buf      bytes.Buffer
	}
	Loader struct {
		themeDir, layoutsDir string
		funcMap              template.FuncMap
		themeManager         *theme.Manager
	}
	Scratch    struct{ data map[string]interface{} }
	Map        map[string]interface{}
	I18nBundle interface {
		Translate(key string, args ...interface{}) string
	}
	TimeResult struct{ value time.Time }
)

const (
	hugoNewLinePlaceholder = "\x00\x1f__huan_nl__\x1f\x00"
	defaultRSSTemplate     = "{{- printf \"<?xml version=\\\"1.0\\\" encoding=\\\"utf-8\\\" standalone=\\\"yes\\\"?>\" | safeHTML }}\n<rss version=\"2.0\" xmlns:atom=\"http://www.w3.org/2005/Atom\">\n  <channel>\n    <title>{{ if eq .Title .Site.Title }}{{ .Site.Title }}{{ else }}{{ with .Title }}{{ . }} on {{ end }}{{ .Site.Title }}{{ end }}</title>\n    <link>{{ .Permalink }}</link>\n    <description>Recent content {{ if ne .Title .Site.Title }}{{ with .Title }}in {{ . }} {{ end }}{{ end }}on {{ .Site.Title }}</description>\n    <generator>Hugo</generator>\n    <language>{{ site.Language.LanguageCode }}</language>{{ with .Site.Copyright }}\n    <copyright>{{ . }}</copyright>{{ end }}{{ if not .Date.IsZero }}\n    <lastBuildDate>{{ rssLastBuildDate . | safeHTML }}</lastBuildDate>{{ end }}\n    {{- with .OutputFormats.Get \"RSS\" }}\n    {{ printf \"<atom:link href=%q rel=\\\"self\\\" type=%q />\" .Permalink .MediaType.Type | safeHTML }}\n    {{- end }}\n    {{- $limit := .Site.Config.Services.RSS.Limit -}}{{- $pages := .RegularPages -}}{{- if ge $limit 1 -}}{{- $pages = $pages | first $limit -}}{{- end -}}\n    {{- range $pages }}\n    <item>\n      <title>{{ .Title }}</title>\n      <link>{{ .Permalink }}</link>\n      <pubDate>{{ .PublishDate.Format \"Mon, 02 Jan 2006 15:04:05 -0700\" | safeHTML }}</pubDate>\n      <guid>{{ .Permalink }}</guid>\n      <description>{{ .Summary | transform_XMLEscape | safeHTML }}</description>\n    </item>\n    {{- end }}\n  </channel>\n</rss>"
	defaultSitemapTemplate = "{{ printf \"<?xml version=\\\"1.0\\\" encoding=\\\"utf-8\\\" standalone=\\\"yes\\\"?>\" | safeHTML }}\n<urlset xmlns=\"http://www.sitemaps.org/schemas/sitemap/0.9\"\n  xmlns:xhtml=\"http://www.w3.org/1999/xhtml\">\n  {{ range where .Pages \"Sitemap.Disable\" \"ne\" true }}\n    {{- if .Permalink -}}\n  <url>\n    <loc>{{ .Permalink }}</loc>{{ if not .Lastmod.IsZero }}\n    <lastmod>{{ safeHTML ( .Lastmod.Format \"2006-01-02T15:04:05-07:00\" ) }}</lastmod>{{ end }}{{ with .Sitemap.ChangeFreq }}\n    <changefreq>{{ . }}</changefreq>{{ end }}{{ if ge .Sitemap.Priority 0.0 }}\n    <priority>{{ .Sitemap.Priority }}</priority>{{ end }}{{ range .TranslationLinks }}\n    <xhtml:link rel=\"alternate\" hreflang=\"{{ .Lang }}\" href=\"{{ .URL }}\"/>{{ end }}\n  </url>\n    {{- end -}}\n  {{ end }}\n</urlset>"
)

var (
	loadMu               sync.Mutex
	tmplRef              *template.Template
	i18nBundle           I18nBundle
	i18nBundleMu         sync.RWMutex
	regexpCache          sync.Map
	regexpCacheCount     atomic.Int64
	xmlEscaper           = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&#34;", "'", "&#39;")
	htmlUnescaper        = strings.NewReplacer("&amp;", "&", "&lt;", "<", "&gt;", ">", "&#34;", `"`, "&#39;", "'")
	stripHTMLReplacerPre = strings.NewReplacer("\n", " ", "</p>", hugoNewLinePlaceholder, "<br>", hugoNewLinePlaceholder, "<br />", hugoNewLinePlaceholder)
	markdownifyMD        = goldmark.New(goldmark.WithExtensions(cjkfriendly.CJKFriendlyEmphasis, extension.Footnote, markdown.Math), goldmark.WithRendererOptions(goldmarkhtml.WithUnsafe()))
	dottedFuncReplacer   = strings.NewReplacer(
		"crypto.MD5", "crypto_MD5", "strings.RuneCount", "strings_RuneCount", "strings.Repeat", "strings_Repeat",
		"strings.Split", "strings_Split", "strings.Contains", "strings_Contains", "strings.HasPrefix", "strings_HasPrefix",
		"strings.ToUpper", "strings_ToUpper", "strings.ToLower", "strings_ToLower", "strings.ReplaceRE", "strings_ReplaceRE",
		"strings.Replace", "strings_Replace", "strings.TrimSpace", "strings_TrimSpace", "path.Base", "path_Base",
		"path.Dir", "path_Dir", "reflect.IsMap", "reflect_IsMap", "reflect.IsSlice", "reflect_IsSlice",
		"transform.XMLEscape", "transform_XMLEscape", "lang.FormatNumberCustom", "lang_FormatNumberCustom", "os.Getenv", "os_Getenv",
	)
	cmpOps = map[string]func(int) bool{
		"eq": func(c int) bool { return c == 0 }, "ne": func(c int) bool { return c != 0 },
		"gt": func(c int) bool { return c > 0 }, ">": func(c int) bool { return c > 0 },
		"lt": func(c int) bool { return c < 0 }, "<": func(c int) bool { return c < 0 },
		"ge": func(c int) bool { return c >= 0 }, ">=": func(c int) bool { return c >= 0 },
		"le": func(c int) bool { return c <= 0 }, "<=": func(c int) bool { return c <= 0 },
	}
)

func pick[T any](cond bool, a, b T) T {
	if cond {
		return a
	}
	return b
}
func withCtx[T any](v interface{}, fn func(*Context) T) (zero T) {
	if c := AsCtx(v); c != nil {
		return fn(c)
	}
	return zero
}
func cloneSort[S ~[]E, E any](s S, less func(E, E) bool) S {
	out := slices.Clone(s)
	sort.SliceStable(out, func(i, j int) bool { return less(out[i], out[j]) })
	return out
}
func (m MediaType) String() string                { return m.Type }
func AsCtx(v interface{}) *Context                { c, _ := v.(*Context); return c }
func (t *TimeResult) Format(layout string) string { return t.value.Format(layout) }
func (t *TimeResult) Unix() int64                 { return t.value.Unix() }
func (p PageSlice) ByDate() PageSlice {
	return p.sortByTime(func(c *Context) time.Time { return c.Date })
}
func (p PageSlice) ByLastmod() PageSlice {
	return p.sortByTime(func(c *Context) time.Time { return c.Lastmod })
}
func (p PageSlice) ByPublishDate() PageSlice { return p.ByDate() }
func (p PageSlice) Reverse() PageSlice       { out := slices.Clone(p); slices.Reverse(out); return out }
func (p PageSlice) Len() int                 { return len(p) }
func (t TermsList) ByCount() TermsList {
	return cloneSort(t, func(a, b TermSummaryExternal) bool { return a.Count > b.Count })
}
func (d *DataAccessor) GroupByDate(l string) []DateGroup { return d.Pages.GroupByDate(l) }
func (c *Context) TermsData() *DataAccessor {
	return &DataAccessor{Terms: TermsList(c.DataTerms), Plural: c.DataPlural}
}
func (t TaxonomyTerms) ByCount() TaxonomyTerms {
	return cloneSort(t, func(a, b TermCount) bool { return a.Count > b.Count })
}
func (t TaxonomyTerms) Alphabetical() TaxonomyTerms {
	return cloneSort(t, func(a, b TermCount) bool { return a.Term < b.Term })
}
func (c *Context) IsHome() bool                           { return c.Kind == "home" }
func (c *Context) IsPage() bool                           { return c.Kind == "page" }
func (c *Context) IsSection() bool                        { return c.Kind == "section" }
func (c *Context) PublishDate() time.Time                 { return c.Date }
func (c *Context) Translations() PageSlice                { return PageSlice{} }
func (c *Context) AllTranslationLinks() []TranslationLink { return c.TranslationLinks }
func (c *Context) Format(layout string) string            { return FormatDate(layout, c.Date) }
func (c *Context) IsTranslated() bool {
	return slices.ContainsFunc(c.TranslationLinks, func(l TranslationLink) bool { return !l.IsCurrent })
}
func SetPaginator(c *Context, p *PaginatorContext) { c.paginatorCache, c.pagBox = p, nil }
func SetActiveTemplate(t *template.Template)       { loadMu.Lock(); tmplRef = t; loadMu.Unlock() }
func SetI18nBundle(b I18nBundle)                   { i18nBundleMu.Lock(); i18nBundle = b; i18nBundleMu.Unlock() }
func currentI18nBundle() I18nBundle {
	i18nBundleMu.RLock()
	defer i18nBundleMu.RUnlock()
	return i18nBundle
}
func FuncMap(baseURL string) template.FuncMap { return FuncMapWithI18n(baseURL, nil) }
func NewRenderer(t *template.Template, fm template.FuncMap) *Renderer {
	r := &Renderer{tmpl: t, textTmpl: buildTextTemplates(t, fm), funcMap: fm}
	r.purePartials, r.siteInvariantPartials = analyzePartials(t)
	return r
}

// buildTextTemplates builds a text/template set mirroring t's unescaped parse
// trees whenever t contains any .json template. Plain-text formats like JSON
// must not pass through html/template auto-escaping (which turns `"` into `&#34;`).
func buildTextTemplates(root *template.Template, fm template.FuncMap) *texttmpl.Template {
	if root == nil {
		return nil
	}
	subs := root.Templates()
	if !slices.ContainsFunc(subs, func(t *template.Template) bool {
		return strings.HasSuffix(t.Name(), ".json") && t.Tree != nil
	}) {
		return nil
	}
	tfm := texttmpl.FuncMap(FuncMap(""))
	for k, v := range fm {
		tfm[k] = v
	}
	tt := texttmpl.New("").Funcs(tfm)
	for _, sub := range subs {
		if sub.Tree != nil {
			_, _ = tt.AddParseTree(sub.Name(), sub.Tree.Copy())
		}
	}
	return tt
}

func analyzePartials(root *template.Template) (pure, siteInvariant map[string]bool) {
	if root == nil {
		return nil, nil
	}
	pure = make(map[string]bool)
	siteInvariant = make(map[string]bool)
	for _, t := range root.Templates() {
		name, ok := strings.CutPrefix(t.Name(), "partials/")
		if !ok || t.Tree == nil || t.Tree.Root == nil {
			continue
		}
		isPure, isSiteOnly := true, true
		var walk func(n parse.Node, dotDepth int)
		walk = func(n parse.Node, dotDepth int) {
			if n == nil || (!isPure && !isSiteOnly) {
				return
			}
			switch nd := n.(type) {
			case *parse.ListNode:
				if nd != nil {
					for _, c := range nd.Nodes {
						walk(c, dotDepth)
					}
				}
			case *parse.ActionNode:
				walk(nd.Pipe, dotDepth)
			case *parse.PipeNode:
				if nd != nil {
					for _, cmd := range nd.Cmds {
						walk(cmd, dotDepth)
					}
				}
			case *parse.CommandNode:
				for _, arg := range nd.Args {
					walk(arg, dotDepth)
				}
			case *parse.IdentifierNode:
				switch nd.Ident {
				case "now", "partial", "partialCached", "getenv":
					isPure, isSiteOnly = false, false
				}
			case *parse.DotNode:
				if dotDepth == 0 {
					isSiteOnly = false
				}
			case *parse.FieldNode:
				if dotDepth == 0 && (len(nd.Ident) == 0 || nd.Ident[0] != "Site") {
					isSiteOnly = false
				}
			case *parse.ChainNode:
				walk(nd.Node, dotDepth)
			case *parse.IfNode:
				walk(nd.Pipe, dotDepth)
				walk(nd.List, dotDepth)
				walk(nd.ElseList, dotDepth)
			case *parse.WithNode:
				walk(nd.Pipe, dotDepth)
				walk(nd.List, dotDepth+1)
				walk(nd.ElseList, dotDepth)
			case *parse.RangeNode:
				walk(nd.Pipe, dotDepth)
				walk(nd.List, dotDepth+1)
				walk(nd.ElseList, dotDepth)
			case *parse.TemplateNode:
				isPure, isSiteOnly = false, false
			}
		}
		walk(t.Tree.Root, 0)
		if isPure {
			pure[name] = true
		}
		if isSiteOnly {
			siteInvariant[name] = true
		}
	}
	return pure, siteInvariant
}

func scalarPartialKey(name string, ctx interface{}) (string, bool) {
	switch v := ctx.(type) {
	case nil:
		return "p\x00" + name + "\x00nil", true
	case string:
		return "p\x00" + name + "\x00s:" + v, true
	case int:
		return "p\x00" + name + "\x00i:" + strconv.Itoa(v), true
	case bool:
		return "p\x00" + name + "\x00b:" + strconv.FormatBool(v), true
	case map[string]interface{}:
		if len(v) > 4 {
			return "", false
		}
		if len(v) == 1 {
			for k, val := range v {
				if s, ok := val.(string); ok {
					return "p\x00" + name + "\x00m:" + k + "=" + s, true
				}
			}
		}
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var b strings.Builder
		b.WriteString("p\x00")
		b.WriteString(name)
		for _, k := range keys {
			b.WriteByte('\x00')
			b.WriteString(k)
			b.WriteByte('=')
			switch sv := v[k].(type) {
			case string:
				b.WriteString("s:")
				b.WriteString(sv)
			case int:
				b.WriteString("i:")
				b.WriteString(strconv.Itoa(sv))
			case bool:
				b.WriteString("b:")
				b.WriteString(strconv.FormatBool(sv))
			default:
				return "", false
			}
		}
		return b.String(), true
	}
	return "", false
}
func NewLoader(src, theme string, fm template.FuncMap) *Loader {
	return NewLoaderWithTheme(src, filepath.Join(src, "layouts"), fm, nil, theme)
}
func NewScratch() *Scratch                                       { return &Scratch{data: map[string]interface{}{}} }
func (s *Scratch) Set(key string, value interface{}) interface{} { s.data[key] = value; return "" }
func (s *Scratch) Get(key string) interface{}                    { return s.data[key] }
func sliceFunc(args ...interface{}) PageSlice                    { return PageSlice(args) }
func issetFunc(m interface{}, key string) bool                   { _, ok := mapLookup(m, key); return ok }
func FormatDate(layout string, t time.Time) string               { return pick(t.IsZero(), "", t.Format(layout)) }
func safeCast[T ~string](v interface{}) T                        { return T(toString(v)) }
func pageType(p *content.Page) string                            { return pick(p.Type != "", p.Type, p.Section) }
func langPrefixFunc(ctx interface{}) string {
	return withCtx(ctx, func(c *Context) string { return c.LanguagePrefix })
}
func translationLinksFunc(ctx interface{}) []TranslationLink {
	return withCtx(ctx, func(c *Context) []TranslationLink { return c.TranslationLinks })
}
func sectionExcludedFunc(ctx interface{}, rawURL string) bool {
	return withCtx(ctx, func(c *Context) bool {
		return c.Site != nil && c.Site.Config != nil && rawURL != "" && c.Site.Config.IsSectionExcludedForLang(c.Site.LanguageCode, rawURL)
	})
}
func RssLastBuildDate(ctx interface{}) string {
	return withCtx(ctx, func(c *Context) string {
		if l := c.RegularPages.latest(); l != nil && !l.Lastmod.IsZero() {
			return l.Lastmod.Format("Mon, 02 Jan 2006 15:04:05 -0700")
		}
		return ""
	})
}
func replaceREFunc(pattern, repl, src interface{}) string {
	return cachedRegexp(toString(pattern)).ReplaceAllString(toString(src), toString(repl))
}
func reverseFunc(slice interface{}) []interface{} {
	out := slices.Clone(toSlice(slice))
	slices.Reverse(out)
	return out
}
func isWideRune(r rune) bool {
	return (r >= 0x4E00 && r <= 0x9FFF) || (r >= 0x3000 && r <= 0x303F) || (r >= 0xFF00 && r <= 0xFFEF) || r == 0x2014 || r == 0x2026
}
func runeWidth(r rune, fs int) float64 { return pick(isWideRune(r), float64(fs), float64(fs)*0.55) }
func percentEncode(b byte) string {
	const h = "0123456789ABCDEF"
	return string([]byte{'%', h[b>>4], h[b&0xF]})
}
func appendPercent(b *strings.Builder, r rune) {
	for _, c := range []byte(string(r)) {
		b.WriteString(percentEncode(c))
	}
}
func (p PageSlice) sortByTime(get func(*Context) time.Time) PageSlice {
	return cloneSort(p, func(ai, bi interface{}) bool {
		a, b := AsCtx(ai), AsCtx(bi)
		return a != nil && b != nil && get(a).Before(get(b))
	})
}
func (p PageSlice) First() *Context {
	if len(p) > 0 {
		return AsCtx(p[0])
	}
	return &Context{}
}
func (p PageSlice) latest() (best *Context) {
	for _, v := range p {
		if c := AsCtx(v); c != nil && (best == nil || c.Lastmod.After(best.Lastmod)) {
			best = c
		}
	}
	return best
}
func (p PageSlice) SortDefault(coll CompareFunc) {
	if coll == nil {
		coll = strings.Compare
	}
	sort.SliceStable(p, func(i, j int) bool {
		a, b := AsCtx(p[i]), AsCtx(p[j])
		switch {
		case a == nil || b == nil:
			return false
		case a.Weight != b.Weight:
			return b.Weight == 0 || (a.Weight != 0 && a.Weight < b.Weight)
		case !a.Date.Equal(b.Date):
			return a.Date.After(b.Date)
		case coll(a.Title, b.Title) != 0:
			return coll(a.Title, b.Title) < 0
		default:
			return a.RelPermalink < b.RelPermalink
		}
	})
}
func (p PageSlice) GroupByDate(layout string) []DateGroup {
	groups, maxDate, langCode := map[string]PageSlice{}, map[string]time.Time{}, ""
	var keys []string
	for _, v := range p {
		c := AsCtx(v)
		if c == nil {
			continue
		}
		if langCode == "" && c.Site != nil && c.Site.LanguageCode != "" {
			langCode = c.Site.LanguageCode
		}
		if c.Date.IsZero() {
			continue
		}
		key := c.Date.Format(layout)
		if _, ok := groups[key]; !ok {
			keys = append(keys, key)
		}
		if c.Date.After(maxDate[key]) {
			maxDate[key] = c.Date
		}
		groups[key] = append(groups[key], c)
	}
	coll := i18n.BuildCollator(langCode)
	sort.SliceStable(keys, func(i, j int) bool {
		di, dj := maxDate[keys[i]], maxDate[keys[j]]
		return pick(!di.Equal(dj), di.After(dj), keys[i] > keys[j])
	})
	result := make([]DateGroup, len(keys))
	filePath := func(c *Context) string {
		return pick(c.File != nil, func() string {
			if c.File != nil {
				return c.File.Path
			}
			return ""
		}(), "")
	}
	for idx, k := range keys {
		pages := groups[k]
		sort.SliceStable(pages, func(i, j int) bool {
			a, b := AsCtx(pages[i]), AsCtx(pages[j])
			switch {
			case a == nil || b == nil:
				return false
			case !a.Date.Equal(b.Date):
				return a.Date.After(b.Date)
			case coll.CompareString(a.Title, b.Title) != 0:
				return coll.CompareString(a.Title, b.Title) > 0
			default:
				return filePath(a) > filePath(b)
			}
		})
		result[idx] = DateGroup{Key: k, Pages: pages}
	}
	return result
}
func (s *SiteContext) GetPage(args ...string) *Context {
	if len(args) > 0 {
		ref := strings.Trim(args[len(args)-1], "/")
		for _, item := range s.Pages {
			if p := AsCtx(item); p != nil && strings.Trim(p.RelPermalink, "/") == ref {
				return p
			}
		}
	}
	return &Context{}
}
func (p *PageOutputFormats) Get(name string) *PageOutputFormat {
	for i := range p.formats {
		if strings.EqualFold(p.formats[i].Name, name) {
			return &p.formats[i]
		}
	}
	return nil
}
func HTMLOnlyOutputFormats(permalink, relPermalink string) *PageOutputFormats {
	return &PageOutputFormats{formats: []PageOutputFormat{{Name: "HTML", Rel: "alternate", MediaType: MediaType{Type: "text/html"}, Permalink: permalink, RelPermalink: relPermalink}}}
}
func DefaultPageOutputFormats(permalink, relPermalink string) *PageOutputFormats {
	out := HTMLOnlyOutputFormats(permalink, relPermalink)
	out.formats = append(out.formats, PageOutputFormat{Name: "RSS", Rel: "alternate", MediaType: MediaType{Type: "application/rss+xml"}, Permalink: permalink + "index.xml", RelPermalink: relPermalink + "index.xml"})
	return out
}
func NewContext(p *content.Page, siteCtx *SiteContext, cfg *config.Config) *Context {
	lang, rt := pick(cfg.LanguageCode != "", cfg.LanguageCode, cfg.DefaultLanguageCode()), p.ReadingTime
	if rt == 0 && p.WordCount > 0 {
		rt = max((p.WordCount+199)/200, 1)
	}
	ctx := &Context{
		Title: p.Title, Type: pageType(p), Slug: p.Slug, Description: p.Description, Author: p.Author, Image: p.Image, FeaturedImage: p.FeaturedImage,
		Section: p.Section, Kind: p.Kind, Date: p.DateParsed, Lastmod: p.LastmodParsed, Draft: p.Draft, Hidden: p.Hidden,
		Tags: p.Tags, Keywords: p.Keywords, Weight: p.Weight, WordCount: p.WordCount, ReadingTime: rt,
		Content: p.Content, Summary: p.Summary, Plain: p.Plain, RawContent: p.RawContent,
		RelPermalink: permalinkEncode(p.URL), Permalink: permalinkEncode(cfg.BaseURL + strings.TrimPrefix(p.URL, "/")),
		Params: pageParams(p), Build: p.Build, Cascade: p.Cascade, Sitemap: mergeSitemap(cfg.Sitemap, p.Sitemap),
		Data: siteCtx.Data, Site: siteCtx, Scratch: NewScratch(), pagBox: new(atomic.Pointer[PaginatorContext]),
		PageLanguage: lang, IsDefaultLanguage: lang == cfg.DefaultLanguageCode(), LanguagePrefix: cfg.LanguageBaseURL(lang),
		TranslationLinks: buildTranslationLinks(p, cfg, lang, siteCtx.AvailableTranslations),
	}
	if p.FilePath != "" {
		ctx.File = &FileInfo{Path: p.RelPath, Dir: filepath.Dir(p.RelPath) + "/", BaseFileName: strings.TrimSuffix(filepath.Base(p.RelPath), ".md")}
	}
	ctx.OutputFormats = pick(slices.Contains([]string{"home", "section", "taxonomy", "term"}, p.Kind), DefaultPageOutputFormats, HTMLOnlyOutputFormats)(ctx.Permalink, ctx.RelPermalink)
	return ctx
}
func buildTranslationLinks(p *content.Page, cfg *config.Config, currentLang string, available map[string]map[string]bool) (out []TranslationLink) {
	if !cfg.IsMultiLanguage() {
		return nil
	}
	masterBase := strings.TrimRight(cfg.BaseURL, "/")
	if suffix := strings.Trim(cfg.LanguageBaseURL(currentLang), "/"); suffix != "" && strings.HasSuffix(masterBase, suffix) {
		masterBase = strings.TrimRight(masterBase[:len(masterBase)-len(suffix)], "/")
	}
	for _, entry := range cfg.SortedLanguages() {
		if langs, ok := available[p.RelPath]; ok && !langs[entry.Code] {
			continue
		}
		relURL := collapseDoubleSlashes(pick(entry.Lang.BaseURL != "", "/"+strings.Trim(entry.Lang.BaseURL, "/"), "") + p.URL)
		absURL := collapseDoubleSlashes(masterBase + relURL)
		if !strings.HasSuffix(relURL, "/") {
			relURL += "/"
		}
		if !strings.HasSuffix(absURL, "/") && (!strings.HasPrefix(absURL, masterBase+"/") || absURL != masterBase) {
			absURL += "/"
		}
		out = append(out, TranslationLink{Lang: entry.Code, LanguageName: cfg.LanguageName(entry.Code), URL: absURL, RelPermalink: relURL, IsCurrent: entry.Code == currentLang})
	}
	return out
}
func collapseDoubleSlashes(s string) string {
	const sentinel = "__SCHEME_SENTINEL__"
	return strings.ReplaceAll(strings.ReplaceAll(strings.ReplaceAll(s, "://", sentinel), "//", "/"), sentinel, "://")
}
func NewSiteContext(site *content.Site, cfg *config.Config) *SiteContext {
	return &SiteContext{
		Title: site.Title, BaseURL: site.BaseURL, LanguageCode: cfg.LanguageCode, Language: &LanguageContext{LanguageCode: cfg.LanguageCode},
		Params: site.Params, Menus: site.Menus, Data: site.Data, Config: cfg, Author: &AuthorContext{Name: cfg.Author.Name},
		Taxonomies: buildTaxonomyContexts(site.Taxonomies), OutputFormats: &OutputFormatsContext{},
	}
}
func mergeSitemap(siteDefault config.SitemapConfig, page config.SitemapPageConfig) config.SitemapPageConfig {
	return config.SitemapPageConfig{Disable: page.Disable, ChangeFreq: cmp.Or(page.ChangeFreq, siteDefault.ChangeFreq), Priority: pick(page.Priority > 0, page.Priority, siteDefault.Priority)}
}
func filterContexts(pages []*content.Page, lookup map[*content.Page]*Context, includeDrafts bool) (out PageSlice) {
	for _, p := range pages {
		if includeDrafts || !p.Draft {
			if c, ok := lookup[p]; ok {
				out = append(out, c)
			}
		}
	}
	return out
}
func PopulateSitePages(siteCtx *SiteContext, site *content.Site, lookup map[*content.Page]*Context, includeDrafts bool) {
	siteCtx.RegularPages = append(siteCtx.RegularPages, filterContexts(site.RegularPages, lookup, includeDrafts)...)
	siteCtx.Pages = append(siteCtx.Pages, filterContexts(site.Pages, lookup, includeDrafts)...)
}
func LinkPageRelationships(ctx *Context, p *content.Page, lookup map[*content.Page]*Context, includeDrafts bool) {
	ctx.Pages = append(ctx.Pages, filterContexts(p.Pages, lookup, includeDrafts)...)
	ctx.RegularPages = append(ctx.RegularPages, filterContexts(p.RegularPages, lookup, includeDrafts)...)
	ctx.RegularPagesRecursive = append(ctx.RegularPagesRecursive, filterContexts(p.RegularPagesRecursive, lookup, includeDrafts)...)
	ctx.Parent = lookup[p.Parent]
	if (p.Kind == "section" || p.Kind == "home") && ctx.Date.IsZero() {
		for _, item := range ctx.RegularPagesRecursive {
			if c := AsCtx(item); c != nil {
				for _, t := range []time.Time{c.Lastmod, c.Date} {
					if t.After(ctx.Date) {
						ctx.Date = t
					}
				}
			}
		}
	}
}
func (c *Context) cachedPaginator() *PaginatorContext {
	if c.paginatorCache != nil {
		return c.paginatorCache
	}
	if c.pagBox != nil {
		return c.pagBox.Load()
	}
	return nil
}
func (c *Context) Paginator() *PaginatorContext {
	if p := c.cachedPaginator(); p != nil {
		return p
	}
	p := c.Paginate(c.RegularPages)
	if c.pagBox != nil {
		c.pagBox.CompareAndSwap(nil, p)
		return c.pagBox.Load()
	}
	c.paginatorCache = p
	return p
}
func (c *Context) Paginate(args ...interface{}) *PaginatorContext {
	if p := c.cachedPaginator(); p != nil {
		return p
	}
	size, pages := 10, c.RegularPages
	if c.Site != nil && c.Site.Config != nil && c.Site.Config.Paginate > 0 {
		size = c.Site.Config.Paginate
	}
	if len(args) > 0 {
		if ps, ok := args[0].(PageSlice); ok {
			pages = ps
		} else if sl := toSlice(args[0]); sl != nil {
			pages = make(PageSlice, 0, len(sl))
			for _, m := range sl {
				if ctx := AsCtx(m); ctx != nil {
					pages = append(pages, ctx)
				}
			}
		}
		if len(args) >= 2 {
			if n, ok := args[1].(int); ok && n > 0 {
				size = n
			}
		}
	}
	total, base := max((len(pages)+size-1)/size, 1), strings.TrimRight(c.RelPermalink, "/")
	pagers := make([]*PaginatorContext, total)
	for i := range pagers {
		pagers[i] = &PaginatorContext{PageNumber: i + 1, URL: pick(i > 0, fmt.Sprintf("%s/page/%d/", base, i+1), c.RelPermalink), Pages: pages[i*size : min((i+1)*size, len(pages))], TotalPages: total, PagerSize: size}
	}
	for i, p := range pagers {
		p.HasPrev, p.HasNext, p.First, p.Last = i > 0, i < total-1, pagers[0], pagers[total-1]
		if i > 0 {
			p.Prev = pagers[i-1]
		}
		if i < total-1 {
			p.Next = pagers[i+1]
		}
	}
	return pagers[0]
}
func permalinkEncode(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r < 128 {
			b.WriteRune(r)
		} else {
			appendPercent(&b, r)
		}
	}
	return b.String()
}
func pageParams(p *content.Page) map[string]interface{} {
	m := map[string]interface{}{"title": p.Title, "date": p.Date, "draft": p.Draft, "hidden": p.Hidden, "tags": p.Tags, "keywords": p.Keywords, "description": p.Description, "slug": p.Slug, "type": p.Type, "image": p.Image, "featured_image": p.FeaturedImage}
	if p.Author != "" {
		m["author"] = p.Author
	}
	return m
}
func buildTaxonomyContexts(taxonomies map[string]content.Taxonomy) map[string]TaxonomyContext {
	result := make(map[string]TaxonomyContext, len(taxonomies))
	for name, tax := range taxonomies {
		ctx := make(TaxonomyContext, len(tax))
		for term, pages := range tax {
			contexts := make([]*Context, len(pages))
			for i, p := range pages {
				contexts[i] = &Context{Title: p.Title, RelPermalink: p.URL}
			}
			ctx[term] = contexts
		}
		result[name] = ctx
	}
	return result
}
func (r *Renderer) Render(templateName string, ctx *Context) (string, error) {
	if r.tmpl.Lookup(templateName) == nil {
		return "", fmt.Errorf("template not found: %s", templateName)
	}
	worker, ok := r.workers.Get().(*renderWorker)
	if !ok {
		var err error
		if worker, err = r.newWorker(); err != nil {
			return "", err
		}
	}
	worker.site = ctx.Site
	worker.buf.Reset()
	defer func() {
		worker.site = nil
		if worker.buf.Cap() > 256<<10 {
			worker.buf = bytes.Buffer{}
		}
		r.workers.Put(worker)
	}()
	if worker.textTmpl != nil && strings.HasSuffix(templateName, ".json") && worker.textTmpl.Lookup(templateName) != nil {
		if err := worker.textTmpl.ExecuteTemplate(&worker.buf, templateName, ctx); err != nil {
			return "", fmt.Errorf("execute %s: %w", templateName, err)
		}
		return worker.buf.String(), nil
	}
	if err := worker.tmpl.ExecuteTemplate(&worker.buf, templateName, ctx); err != nil {
		return "", fmt.Errorf("execute %s: %w", templateName, err)
	}
	return worker.buf.String(), nil
}
func (r *Renderer) newWorker() (*renderWorker, error) {
	cloned, err := r.tmpl.Clone()
	if err != nil {
		return nil, fmt.Errorf("clone template: %w", err)
	}
	worker := &renderWorker{tmpl: cloned}
	execPartial := func(name string, ctx interface{}) (template.HTML, error) {
		t := cloned.Lookup("partials/" + name)
		if t == nil {
			return "", fmt.Errorf("partial not found: %s", name)
		}
		buf, _ := r.partialBufs.Get().(*bytes.Buffer)
		if buf == nil {
			buf = bytes.NewBuffer(make([]byte, 0, 1024))
		} else {
			buf.Reset()
		}
		err := t.Execute(buf, ctx)
		out := template.HTML(buf.String())
		if buf.Cap() <= 64<<10 {
			r.partialBufs.Put(buf)
		}
		return out, err
	}
	partialFn := func(name string, ctx interface{}) (template.HTML, error) {
		if r.siteInvariantPartials[name] {
			if _, isCtx := ctx.(*Context); isCtx {
				key := "s\x00" + name
				if v, ok := r.partialCache.Load(key); ok {
					return v.(template.HTML), nil
				}
				out, err := execPartial(name, ctx)
				if err == nil {
					r.partialCache.Store(key, out)
				}
				return out, err
			}
		}
		if r.purePartials[name] {
			if key, ok := scalarPartialKey(name, ctx); ok {
				if v, hit := r.partialCache.Load(key); hit {
					return v.(template.HTML), nil
				}
				out, err := execPartial(name, ctx)
				if err == nil {
					r.partialCache.Store(key, out)
				}
				return out, err
			}
		}
		return execPartial(name, ctx)
	}
	partialCachedFn := func(name string, ctx interface{}, variants ...interface{}) (template.HTML, error) {
		var kb strings.Builder
		kb.WriteString("c\x00")
		kb.WriteString(name)
		for _, v := range variants {
			kb.WriteByte('\x00')
			kb.WriteString(fmt.Sprint(v))
		}
		key := kb.String()
		if v, ok := r.partialCache.Load(key); ok {
			return v.(template.HTML), nil
		}
		out, err := execPartial(name, ctx)
		if err == nil {
			r.partialCache.Store(key, out)
		}
		return out, err
	}
	perBuild := template.FuncMap{"partial": partialFn, "partialCached": partialCachedFn, "site": func() *SiteContext { return worker.site }}
	for _, k := range []string{"i18n", "T", "absURL", "relURL", "absLangURL", "relLangURL"} {
		if fn, ok := r.funcMap[k]; ok {
			perBuild[k] = fn
		}
	}
	cloned.Funcs(perBuild)
	if r.textTmpl != nil {
		textCloned, err := r.textTmpl.Clone()
		if err != nil {
			return nil, fmt.Errorf("clone text template: %w", err)
		}
		textCloned.Funcs(texttmpl.FuncMap(perBuild))
		worker.textTmpl = textCloned
	}
	return worker, nil
}
func LoadAllTemplates(sourceDir, baseURL string, themeMgr ...*theme.Manager) (*template.Template, error) {
	themeName := ""
	if entries, err := os.ReadDir(filepath.Join(sourceDir, "themes")); err == nil {
		if i := slices.IndexFunc(entries, os.DirEntry.IsDir); i >= 0 {
			themeName = entries[i].Name()
		}
	}
	var mgr *theme.Manager
	if len(themeMgr) > 0 {
		mgr = themeMgr[0]
	}
	return NewLoaderWithTheme(sourceDir, filepath.Join(sourceDir, "layouts"), FuncMap(baseURL), mgr, themeName).LoadAll()
}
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
		err := t.Execute(&buf, ctx)
		return template.HTML(buf.String()), err
	}
}
func (l *Loader) LoadAll() (*template.Template, error) {
	loadMu.Lock()
	defer loadMu.Unlock()
	templates := map[string]string{
		"_internal/disqus.html": `<!-- disqus disabled -->`, "_internal/google_analytics.html": ``,
		"_internal/google_analytics_async.html": ``, "_internal/opengraph.html": ``, "_internal/schema.html": ``, "_internal/twitter_cards.html": ``,
		"_default/rss.xml": defaultRSSTemplate, "_default/sitemap.xml": defaultSitemapTemplate,
	}
	var activeTheme theme.ThemePlugin
	if l.themeManager != nil {
		if activeTheme = l.themeManager.Active(); activeTheme != nil {
			for _, e := range activeTheme.Templates() {
				templates[e["path"]] = e["content"]
			}
		}
	}
	for _, layer := range []struct{ dir, label string }{{l.themeDir, "theme"}, {l.layoutsDir, "layouts"}} {
		if _, err := os.Stat(layer.dir); err != nil {
			continue
		}
		if err := filepath.Walk(layer.dir, func(path string, info fs.FileInfo, err error) error {
			if err != nil || info.IsDir() || !slices.Contains([]string{".html", ".xml", ".json"}, filepath.Ext(path)) {
				return err
			}
			rel, err := filepath.Rel(layer.dir, path)
			if err != nil {
				return err
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return fmt.Errorf("read %s: %w", path, err)
			}
			templates[filepath.ToSlash(rel)] = string(data)
			return nil
		}); err != nil {
			return nil, fmt.Errorf("load %s: %w", layer.label, err)
		}
	}
	tmpl := template.New("").Funcs(l.funcMap)
	if activeTheme != nil && len(activeTheme.FuncMap()) > 0 {
		tmpl.Funcs(activeTheme.FuncMap())
	}
	partialFn := makePartialFunc(func(name string) *template.Template { return tmplRef.Lookup(name) })
	partialCachedStub := func(name string, ctx interface{}, _ ...interface{}) (template.HTML, error) { return partialFn(name, ctx) }
	tmpl.Funcs(template.FuncMap{"partial": partialFn, "partialCached": partialCachedStub, "site": func() *SiteContext { return nil }})
	for name, content := range templates {
		if _, err := tmpl.New(name).Parse(replaceDottedFuncs(content)); err != nil {
			return nil, fmt.Errorf("parse template %s: %w", name, err)
		}
	}
	tmplRef = tmpl
	return tmpl, nil
}
func asAnySlice(v interface{}) ([]interface{}, bool) {
	if s, ok := v.([]interface{}); ok {
		return s, true
	}
	ps, ok := v.(PageSlice)
	return []interface{}(ps), ok
}
func (s *Scratch) Add(key string, value interface{}) interface{} {
	existing, ok := s.data[key]
	if !ok {
		if sl, isSlice := asAnySlice(value); isSlice {
			s.data[key] = slices.Clone(sl)
		} else {
			s.data[key] = value
		}
	} else if ex, isSlice := asAnySlice(existing); isSlice {
		if sl, valSlice := asAnySlice(value); valSlice {
			s.data[key] = append(ex, sl...)
		} else {
			s.data[key] = append(ex, value)
		}
	} else {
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
	}
	return ""
}
func ToURLize(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if r == ' ' {
			b.WriteByte('-')
		} else if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' || r == '/' {
			b.WriteRune(r)
		} else {
			appendPercent(&b, r)
		}
	}
	return b.String()
}
func replaceDottedFuncs(content string) string {
	if !strings.Contains(content, "{{") {
		return content
	}
	var out strings.Builder
	out.Grow(len(content))
	for i := 0; i < len(content); {
		open := strings.Index(content[i:], "{{")
		if open < 0 {
			out.WriteString(content[i:])
			break
		}
		out.WriteString(content[i : i+open])
		i += open
		// Scan action respecting double-quoted and backtick string literals.
		segStart := i
		j := i + 2
		foundClose := false
		for j < len(content) {
			ch := content[j]
			if ch == '"' || ch == '`' {
				out.WriteString(dottedFuncReplacer.Replace(content[segStart:j]))
				litStart := j
				j++
				if ch == '"' {
					for j < len(content) {
						if content[j] == '\\' && j+1 < len(content) {
							j += 2
							continue
						}
						if content[j] == '"' {
							j++
							break
						}
						j++
					}
				} else {
					for j < len(content) && content[j] != '`' {
						j++
					}
					if j < len(content) {
						j++
					}
				}
				out.WriteString(content[litStart:j])
				segStart = j
				continue
			}
			if ch == '}' && j+1 < len(content) && content[j+1] == '}' {
				out.WriteString(dottedFuncReplacer.Replace(content[segStart : j+2]))
				i = j + 2
				foundClose = true
				break
			}
			j++
		}
		if !foundClose {
			out.WriteString(content[segStart:])
			break
		}
	}
	return out.String()
}

func FuncMapWithI18n(baseURL string, bundle I18nBundle) template.FuncMap {
	i18nFn := func(key string, args ...interface{}) string {
		if b := pick(bundle != nil, bundle, currentI18nBundle()); b != nil {
			return b.Translate(key, args...)
		}
		return key
	}
	absURL, relPrefix := func(s string) string { return baseURL + strings.TrimPrefix(s, "/") }, ""
	if u, err := url.Parse(baseURL); err == nil {
		relPrefix = strings.TrimRight(u.Path, "/")
	}
	relURL := func(s string) string { return relPrefix + "/" + strings.TrimPrefix(s, "/") }
	isKind := func(k reflect.Kind) func(interface{}) bool {
		return func(v interface{}) bool { return v != nil && reflect.ValueOf(v).Kind() == k }
	}
	mathOp := func(fn func(a, b float64) float64) func(a, b interface{}) interface{} {
		return func(a, b interface{}) interface{} { af, _ := toFloat64(a); bf, _ := toFloat64(b); return fn(af, bf) }
	}
	notImpl := func(name string) interface{} {
		return func(args ...interface{}) interface{} {
			panic(fmt.Sprintf("huan: template function %q is not implemented; if you need it, open an issue at https://github.com/iannil/huan/issues (called with %d args)", name, len(args)))
		}
	}
	fm := template.FuncMap{
		"absURL": absURL, "absLangURL": absURL, "relURL": relURL, "relLangURL": relURL, "urlize": ToURLize,
		"safeHTML": safeCast[template.HTML], "safeJS": safeCast[template.JS], "safeURL": safeCast[template.URL], "safeCSS": safeCast[template.CSS], "safeHTMLAttr": safeCast[template.HTMLAttr],
		"parseYAML": func(src string) (d any, err error) { err = yaml.Unmarshal([]byte(src), &d); return },
		"errorf":    func(f string, a ...any) (string, error) { return "", fmt.Errorf(f, a...) },
		"textWidth": textWidth, "textWrap": textWrap, "textTruncate": textTruncate,
		"plainify": plainify, "searchExcerpt": searchExcerpt, "markdownify": markdownifyFunc, "rssLastBuildDate": RssLastBuildDate,
		"jsonify": func(v interface{}) (string, error) { b, err := json.Marshal(v); return string(b), err },
		"printf":  fmt.Sprintf, "print": fmt.Sprint, "println": fmt.Sprintln,
		"substr": func(s string, start, end int) string {
			r := []rune(s)
			start, end = max(start, 0), min(end, len(r))
			return pick(start < end, string(r[min(start, end):end]), "")
		},
		"default":           func(def, val interface{}) interface{} { return pick(val == nil || val == "" || val == false, def, val) },
		"cond":              func(cond bool, a, b interface{}) interface{} { return pick(cond, a, b) },
		"strings_RuneCount": utf8.RuneCountInString, "strings_Repeat": strings.Repeat, "strings_Split": strings.Split, "split": strings.Split,
		"strings_Contains": strings.Contains, "strings_HasPrefix": strings.HasPrefix, "hasPrefix": strings.HasPrefix,
		"strings_ToUpper": strings.ToUpper, "upper": strings.ToUpper, "strings_ToLower": strings.ToLower, "lower": strings.ToLower,
		"strings_Replace": strings.ReplaceAll, "replace": strings.ReplaceAll, "strings_ReplaceRE": replaceREFunc, "replaceRE": replaceREFunc,
		"strings_TrimSpace": strings.TrimSpace, "trimSpace": strings.TrimSpace, "trim": strings.TrimSpace, "title": strings.Title,
		"findRE":     func(pattern, src string) []string { return cachedRegexp(pattern).FindAllString(src, -1) },
		"trimPrefix": func(prefix, s string) string { return strings.TrimPrefix(s, prefix) },
		"trimSuffix": func(suffix, s string) string { return strings.TrimSuffix(s, suffix) },
		"underscore": func(s string) string { return strings.ReplaceAll(s, " ", "_") },
		"crypto_MD5": func(s string) string { return fmt.Sprintf("%x", md5.Sum([]byte(s))) },
		"path_Base":  filepath.Base, "path_Dir": filepath.Dir,
		"add": mathOp(func(a, b float64) float64 { return a + b }), "sub": mathOp(func(a, b float64) float64 { return a - b }),
		"mul": mathOp(func(a, b float64) float64 { return a * b }), "div": mathOp(func(a, b float64) float64 { return pick(b == 0, 0.0, a/b) }),
		"mod": func(a, b int) int {
			if b == 0 {
				return 0
			}
			return a % b
		},
		"slice": sliceFunc, "append": appendSliceFunc, "first": firstFunc, "last": lastFunc, "where": whereFunc, "sort": sortFunc,
		"index": indexFunc, "isset": issetFunc, "in": inFunc, "delimit": delimitFunc, "len": lenFunc, "reverse": reverseFunc,
		"union": func(slicesArg ...interface{}) (res []interface{}) {
			for _, s := range slicesArg {
				res = append(res, toSlice(s)...)
			}
			return res
		},
		"uniq": uniqFunc, "newScratch": NewScratch, "dateFormat": dateFormatFunc, "time": timeParseFunc,
		"now":    func() string { return time.Now().Format(time.RFC3339) },
		"string": func(v interface{}) string { return fmt.Sprintf("%v", v) }, "int": func(v interface{}) int { i, _ := toIntOK(v); return i },
		"echoParam": func(m interface{}, key string) interface{} {
			v, ok := mapLookup(m, key)
			return pick(ok, v, interface{}(""))
		},
		"truncate": truncateFunc, "dict": dictFunc, "merge": mergeFunc, "highlight": highlightFunc,
		"humanize": func(s string) string {
			r, sz := utf8.DecodeRuneInString(s)
			return pick(r >= 'a' && r <= 'z', string(r-32)+s[sz:], s)
		},
		"htmlEscape": xmlEscaper.Replace, "htmlUnescape": htmlUnescaper.Replace, "querify": querifyFunc, "getenv": os.Getenv, "os_Getenv": os.Getenv,
		"emojify": notImpl("emojify"), "pluralize": notImpl("pluralize"), "singularize": notImpl("singularize"), "apply": notImpl("apply"),
		"reflect_IsMap": isKind(reflect.Map), "reflect_IsSlice": isKind(reflect.Slice),
		"lang_FormatNumberCustom": func(d int, num interface{}) string {
			f, ok := toFloat64(num)
			return pick(ok, fmt.Sprintf("%.*f", d, f), "")
		},
		"transform_XMLEscape": func(v interface{}) string { return xmlEscaper.Replace(toString(v)) },
		"i18n":                i18nFn, "T": i18nFn, "hreflang": hreflangFunc, "langPrefix": langPrefixFunc,
		"translationLinks": translationLinksFunc, "sectionExcluded": sectionExcludedFunc, "fileExists": fileExists, "readFile": readFile,
	}
	for _, op := range []string{"eq", "ne", "gt", "lt", "ge", "le"} {
		pred := cmpOps[op]
		fm[op] = func(a, b interface{}) bool { return pred(compare(a, b)) }
	}
	return fm
}
func resolveSitePath(p string) (string, error) {
	if clean := filepath.Clean(p); p != "" && !filepath.IsAbs(p) && !strings.Contains(p, "\\") && clean != ".." && !strings.HasPrefix(clean, ".."+string(filepath.Separator)) && !filepath.IsAbs(clean) {
		return clean, nil
	}
	return "", fmt.Errorf("invalid site-relative path %q", p)
}
func fileExists(p string) bool {
	clean, err := resolveSitePath(p)
	if err == nil {
		_, err = os.Stat(clean)
	}
	return err == nil
}
func readFile(p string) (string, error) {
	clean, err := resolveSitePath(p)
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(clean)
	return string(data), err
}
func textWidth(s string, fontSize int) (w float64) {
	for _, r := range s {
		w += runeWidth(r, fontSize)
	}
	return w
}
func textTruncate(s string, maxWidth float64, fontSize int) string {
	if textWidth(s, fontSize) <= maxWidth {
		return s
	}
	runes, ellipsisW, acc := []rune(s), runeWidth('…', fontSize), 0.0
	for i, r := range runes {
		if rw := runeWidth(r, fontSize); acc+rw+ellipsisW > maxWidth {
			return string(runes[:i]) + "…"
		} else {
			acc += rw
		}
	}
	return s
}
func textWrap(s string, maxWidth float64, fontSize int) (lines []string) {
	cur, space, runes := "", false, []rune(s)
	flush := func() {
		if cur != "" {
			lines, cur = append(lines, cur), ""
		}
	}
	for i := 0; i < len(runes); {
		if unicode.IsSpace(runes[i]) {
			space, i = true, i+1
			continue
		}
		j := i + 1
		for !isWideRune(runes[i]) && j < len(runes) && !unicode.IsSpace(runes[j]) && !isWideRune(runes[j]) {
			j++
		}
		token, sep := string(runes[i:j]), pick(space && cur != "", " ", "")
		if cur != "" && textWidth(cur+sep+token, fontSize) <= maxWidth {
			cur += sep + token
		} else {
			flush()
			for _, r := range token {
				if cur != "" && textWidth(cur+string(r), fontSize) > maxWidth {
					flush()
				}
				cur += string(r)
			}
		}
		space, i = false, j
	}
	flush()
	return lines
}
func isASCIIRegexSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\f' || b == '\r'
}
func collapseASCIIWhitespace(s string) string {
	var buf strings.Builder
	buf.Grow(len(s))
	inSpace := false
	for i := 0; i < len(s); i++ {
		if isASCIIRegexSpace(s[i]) {
			if !inSpace {
				buf.WriteByte(' ')
				inSpace = true
			}
		} else {
			inSpace = false
			buf.WriteByte(s[i])
		}
	}
	return buf.String()
}
func searchExcerpt(length int, input interface{}) string {
	if length < 0 {
		panic("truncate: negative length")
	}
	s := toString(input)
	hasMarkup := strings.ContainsAny(s, "<>")
	fallback := func() string { return truncateFunc(length, collapseASCIIWhitespace(string(plainify(s)))) }
	var out strings.Builder
	out.Grow(min(len(s), 4096))
	count, wasSpace := 0, false
	for i := 0; i < len(s); {
		start := i
		r, size := utf8.DecodeRuneInString(s[i:])
		i += size
		if hasMarkup && r == '<' {
			end := strings.IndexByte(s[start:], '>')
			if end < 0 || strings.ContainsRune(s[start+1:start+end], '<') {
				return fallback()
			}
			i = start + end + 1
			if s[start:i] == "</p>" || s[start:i] == "<br>" || s[start:i] == "<br />" {
				r = '\n'
			} else {
				continue
			}
		} else if hasMarkup && (r == 0 || (r == utf8.RuneError && size == 1)) {
			return fallback()
		}
		isSpace := r < utf8.RuneSelf && isASCIIRegexSpace(byte(r))
		if hasMarkup {
			isSpace = unicode.IsSpace(r)
		}
		if isSpace && wasSpace {
			continue
		}
		wasSpace = isSpace
		if count == length {
			prefix := out.String()
			if !utf8.ValidString(prefix) {
				prefix = string([]rune(prefix))
			}
			return prefix + "…"
		}
		count++
		if r < utf8.RuneSelf && isASCIIRegexSpace(byte(r)) {
			out.WriteByte(' ')
		} else {
			out.WriteString(s[start:i])
		}
	}
	return out.String()
}
func stripTags(s string) string {
	start := strings.IndexByte(s, '<')
	if start < 0 {
		return s
	}
	end := strings.IndexByte(s[start+1:], '>')
	if end < 0 {
		return s
	}
	var buf strings.Builder
	buf.Grow(len(s))
	for start >= 0 && end >= 0 {
		buf.WriteString(s[:start])
		s = s[start+end+2:]
		if start = strings.IndexByte(s, '<'); start >= 0 {
			end = strings.IndexByte(s[start+1:], '>')
		}
	}
	buf.WriteString(s)
	return buf.String()
}
func plainify(v interface{}) template.HTML {
	orig := toString(v)
	if !strings.ContainsAny(orig, "<>") {
		return template.HTML(orig)
	}
	pre := stripHTMLReplacerPre.Replace(orig)
	s := stripTags(pre)
	if pre != orig {
		s = strings.ReplaceAll(s, hugoNewLinePlaceholder, "\n")
	}
	var wasSpace bool
	var buf strings.Builder
	buf.Grow(len(s))
	for _, r := range s {
		isSpace := unicode.IsSpace(r)
		if !(isSpace && wasSpace) {
			buf.WriteRune(r)
		}
		wasSpace = isSpace
	}
	return template.HTML(strings.ReplaceAll(buf.String(), "<", "&lt;"))
}
func uniqFunc(slice interface{}) []interface{} {
	seen, result := map[string]bool{}, []interface{}{}
	for _, item := range toSlice(slice) {
		if key := fmt.Sprintf("%v", item); !seen[key] {
			seen[key], result = true, append(result, item)
		}
	}
	return result
}
func querifyFunc(args ...interface{}) (string, error) {
	if len(args)%2 != 0 {
		return "", fmt.Errorf("querify requires even number of arguments")
	}
	parts := make([]string, 0, len(args)/2)
	for i := 0; i < len(args); i += 2 {
		parts = append(parts, fmt.Sprintf("%v=%v", args[i], args[i+1]))
	}
	return strings.Join(parts, "&"), nil
}
func parseTimeString(s string) (time.Time, bool) {
	for _, f := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05Z07:00", "2006-01-02T15:04:05Z", "2006-01-02 15:04:05", "2006-01-02"} {
		if t, err := time.Parse(f, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}
func timeParseFunc(args ...interface{}) (*TimeResult, error) {
	if len(args) == 0 {
		return &TimeResult{value: time.Now()}, nil
	}
	if s, ok := args[0].(string); !ok {
		return nil, fmt.Errorf("time expects string, got %T", args[0])
	} else if t, ok := parseTimeString(s); ok {
		return &TimeResult{value: t}, nil
	} else {
		return nil, fmt.Errorf("cannot parse time: %s", s)
	}
}
func dateFormatFunc(layout string, input interface{}) (string, error) {
	switch x := input.(type) {
	case time.Time:
		return x.Format(layout), nil
	case *time.Time:
		if x != nil {
			return x.Format(layout), nil
		}
	case string:
		if t, ok := parseTimeString(x); ok {
			return t.Format(layout), nil
		}
	case int:
		return time.Unix(int64(x), 0).Format(layout), nil
	case int64:
		return time.Unix(x, 0).Format(layout), nil
	}
	return "", fmt.Errorf("dateFormat: cannot parse %v as time", input)
}
func hreflangFunc(ctx interface{}) template.HTML {
	return withCtx(ctx, func(c *Context) template.HTML {
		if len(c.TranslationLinks) == 0 {
			return ""
		}
		defaultLang, defaultURL := "", ""
		if c.Site != nil && c.Site.Config != nil {
			defaultLang = c.Site.Config.DefaultLanguageCode()
		}
		var b strings.Builder
		for _, link := range c.TranslationLinks {
			fmt.Fprintf(&b, `<link rel="alternate" hreflang="%s" href="%s">`, link.Lang, link.URL)
			if link.Lang == defaultLang {
				defaultURL = link.URL
			}
		}
		if defaultURL != "" {
			fmt.Fprintf(&b, `<link rel="alternate" hreflang="x-default" href="%s">`, defaultURL)
		}
		return template.HTML(b.String())
	})
}
func appendSliceFunc(args ...interface{}) (interface{}, error) {
	if len(args) < 2 {
		return nil, fmt.Errorf("append requires at least 2 arguments")
	}
	for i, a := range args {
		if sl, ok := asAnySlice(a); ok {
			res := append(append(append([]interface{}{}, sl...), args[:i]...), args[i+1:]...)
			_, isPS := a.(PageSlice)
			return pick(isPS, interface{}(PageSlice(res)), interface{}(res)), nil
		}
	}
	return nil, fmt.Errorf("no slice argument found")
}
func firstFunc(n int, s interface{}) (interface{}, error) {
	sl := toSlice(s)
	sl = sl[:max(0, min(n, len(sl)))]
	_, isPS := s.(PageSlice)
	return pick(isPS, interface{}(PageSlice(sl)), interface{}(sl)), nil
}
func lastFunc(n int, s interface{}) ([]interface{}, error) {
	sl := toSlice(s)
	return sl[len(sl)-max(0, min(n, len(sl))):], nil
}
func whereFunc(args ...interface{}) (interface{}, error) {
	if len(args) < 3 {
		return nil, fmt.Errorf("where needs at least 3 args")
	}
	orig, key, op, val, hasOp := args[0], fmt.Sprintf("%v", args[1]), "eq", args[2], len(args) == 4
	if hasOp {
		op, val = fmt.Sprintf("%v", args[2]), args[3]
	}
	matched := []interface{}{}
	for _, item := range toSlice(orig) {
		if v := extractField(item, key); v != nil && ((!hasOp && val == nil) || matchOperator(v, op, val)) {
			matched = append(matched, item)
		}
	}
	if _, isPS := orig.(PageSlice); isPS {
		res := make(PageSlice, 0, len(matched))
		for _, m := range matched {
			if ctx := AsCtx(m); ctx != nil {
				res = append(res, ctx)
			}
		}
		return res, nil
	}
	return matched, nil
}
func matchOperator(v interface{}, op string, target interface{}) bool {
	switch op {
	case "eq", "=":
		return fmt.Sprintf("%v", v) == fmt.Sprintf("%v", target)
	case "ne", "!=":
		return fmt.Sprintf("%v", v) != fmt.Sprintf("%v", target)
	case "in":
		return inFunc(target, v)
	}
	return cmpOps[op] != nil && cmpOps[op](compare(v, target))
}
func mapLookup(m, key interface{}) (interface{}, bool) {
	if m == nil {
		return nil, false
	}
	if v, ok := m.(map[string]interface{}); ok {
		val, ok := v[fmt.Sprintf("%v", key)]
		return val, ok
	}
	rv := reflect.ValueOf(m)
	if rv.Kind() != reflect.Map {
		return nil, false
	}
	kt := rv.Type().Key()
	if key != nil {
		if kv := reflect.ValueOf(key); kv.Type().AssignableTo(kt) {
			if val := rv.MapIndex(kv); val.IsValid() {
				return val.Interface(), true
			}
		}
	}
	if kt.Kind() == reflect.String || kt.Kind() == reflect.Interface {
		if val := rv.MapIndex(reflect.ValueOf(fmt.Sprintf("%v", key)).Convert(kt)); val.IsValid() {
			return val.Interface(), true
		}
	}
	return nil, false
}
func extractField(item interface{}, key string) interface{} {
	cur := item
	for _, p := range strings.Split(key, ".") {
		if cur == nil {
			return nil
		}
		if val, ok := mapLookup(cur, p); ok {
			cur = val
			continue
		}
		rv := reflect.ValueOf(cur)
		for rv.Kind() == reflect.Ptr {
			rv = rv.Elem()
		}
		if rv.Kind() != reflect.Struct {
			return nil
		}
		f := rv.FieldByName(p)
		if !f.IsValid() || !f.CanInterface() {
			return nil
		}
		cur = f.Interface()
	}
	return cur
}
func sortFunc(slice interface{}, args ...string) ([]interface{}, error) {
	items := toSlice(slice)
	if len(items) <= 1 {
		return items, nil
	}
	keyOf := func(v interface{}) interface{} { return v }
	if len(args) > 0 && args[0] != "" {
		keyOf = func(v interface{}) interface{} { return extractField(v, args[0]) }
	}
	return cloneSort(items, func(a, b interface{}) bool { return compare(keyOf(a), keyOf(b)) < 0 }), nil
}
func indexFunc(m interface{}, keys ...interface{}) (interface{}, error) {
	cur := m
	for _, key := range keys {
		if val, ok := mapLookup(cur, key); ok {
			cur = val
			continue
		}
		if cur != nil {
			if rv := reflect.ValueOf(cur); rv.Kind() == reflect.Slice || rv.Kind() == reflect.Array {
				if idx, ok := toIntOK(key); ok && idx >= 0 && idx < rv.Len() {
					cur = rv.Index(idx).Interface()
					continue
				}
			}
		}
		return nil, nil
	}
	return cur, nil
}
func inFunc(slice, val interface{}) bool {
	target := fmt.Sprintf("%v", val)
	return slices.ContainsFunc(toSlice(slice), func(item interface{}) bool { return fmt.Sprintf("%v", item) == target })
}
func delimitFunc(slice, sep interface{}, last ...interface{}) string {
	items := toSlice(slice)
	strs := make([]string, len(items))
	for i, item := range items {
		strs[i] = fmt.Sprintf("%v", item)
	}
	if len(last) > 0 && len(strs) > 1 {
		return strings.Join(strs[:len(strs)-1], fmt.Sprintf("%v", sep)) + fmt.Sprintf("%v", last[0]) + strs[len(strs)-1]
	}
	return strings.Join(strs, fmt.Sprintf("%v", sep))
}
func lenFunc(v interface{}) int {
	if i, ok := v.(int); ok {
		return i
	}
	if v != nil {
		if rv := reflect.ValueOf(v); rv.Kind() == reflect.Slice || rv.Kind() == reflect.Array || rv.Kind() == reflect.Map || rv.Kind() == reflect.String {
			return rv.Len()
		}
	}
	return 0
}
func cachedRegexp(pattern string) *regexp.Regexp {
	if v, ok := regexpCache.Load(pattern); ok {
		return v.(*regexp.Regexp)
	}
	re := regexp.MustCompile(pattern)
	if regexpCacheCount.Load() < 512 {
		if _, loaded := regexpCache.LoadOrStore(pattern, re); !loaded {
			regexpCacheCount.Add(1)
		}
	}
	return re
}
func truncateFunc(length int, v interface{}) string {
	if length < 0 {
		panic("truncate: negative length")
	}
	s := toString(v)
	if runes := []rune(s); len(runes) > length {
		return string(runes[:length]) + "…"
	}
	return s
}
func dictFunc(args ...interface{}) (map[string]interface{}, error) {
	if len(args)%2 != 0 {
		return nil, fmt.Errorf("dict requires even number of arguments")
	}
	m := make(map[string]interface{}, len(args)/2)
	for i := 0; i < len(args); i += 2 {
		key, ok := args[i].(string)
		if !ok {
			return nil, fmt.Errorf("dict keys must be strings")
		}
		m[key] = args[i+1]
	}
	return m, nil
}
func mergeFunc(args ...interface{}) (map[string]interface{}, error) {
	result := map[string]interface{}{}
	for _, arg := range args {
		if arg == nil || reflect.ValueOf(arg).Kind() != reflect.Map {
			return nil, fmt.Errorf("merge expects maps, got %T", arg)
		}
		for it := reflect.ValueOf(arg).MapRange(); it.Next(); {
			result[fmt.Sprintf("%v", it.Key().Interface())] = it.Value().Interface()
		}
	}
	return result, nil
}
func toString(v interface{}) string {
	switch val := v.(type) {
	case nil:
		return ""
	case string:
		return val
	case []byte:
		return string(val)
	}
	if rv := reflect.ValueOf(v); rv.Kind() == reflect.String {
		return rv.String()
	}
	return fmt.Sprintf("%v", v)
}
func toSlice(v interface{}) []interface{} {
	if s, ok := asAnySlice(v); ok {
		return s
	}
	if _, ok := v.([]*interface{}); ok || v == nil {
		return nil
	}
	if rv := reflect.ValueOf(v); rv.Kind() == reflect.Slice || rv.Kind() == reflect.Array {
		out := make([]interface{}, rv.Len())
		for i := range out {
			out[i] = rv.Index(i).Interface()
		}
		return out
	}
	return nil
}
func toFloat64(v interface{}) (float64, bool) {
	switch n := v.(type) {
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case float32:
		return float64(n), true
	case float64:
		return n, true
	}
	return 0, false
}
func toIntOK(v interface{}) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case string:
		i, err := strconv.Atoi(strings.TrimSpace(n))
		return i, err == nil
	case nil:
		return 0, false
	}
	switch rv := reflect.ValueOf(v); {
	case rv.CanInt():
		return int(rv.Int()), true
	case rv.CanUint():
		return int(rv.Uint()), true
	case rv.CanFloat():
		return int(rv.Float()), true
	}
	return 0, false
}
func isNilValue(v interface{}) bool {
	if v == nil {
		return true
	}
	switch rv := reflect.ValueOf(v); rv.Kind() {
	case reflect.Ptr, reflect.Interface, reflect.Slice, reflect.Map, reflect.Func, reflect.Chan:
		return rv.IsNil()
	}
	return false
}
func compare(a, b interface{}) int {
	aNil, bNil := isNilValue(a), isNilValue(b)
	if aNil || bNil {
		return pick(aNil && bNil, 0, pick(aNil, -1, 1))
	}
	if af, aok := toFloat64(a); aok {
		if bf, bok := toFloat64(b); bok {
			return cmp.Compare(af, bf)
		}
	}
	return strings.Compare(comparisonText(a), comparisonText(b))
}
func comparisonText(v interface{}) string {
	switch text := v.(type) {
	case string:
		return text
	case template.HTML:
		return string(text)
	default:
		return fmt.Sprintf("%v", v)
	}
}
func markdownifyFunc(s string) (string, error) {
	var buf bytes.Buffer
	if err := markdownifyMD.Convert([]byte(s), &buf); err != nil {
		return "", fmt.Errorf("markdownify: %w", err)
	}
	return buf.String(), nil
}
func highlightFunc(s, lang string) string {
	lexer := lexers.Get(lang)
	if lexer == nil {
		lexer = lexers.Fallback
	}
	if tokens, err := chroma.Tokenise(lexer, nil, s); err == nil {
		var buf bytes.Buffer
		if chromahtml.New(chromahtml.WithClasses(true)).Format(&buf, styles.Fallback, chroma.Literator(tokens...)) == nil {
			return buf.String()
		}
	}
	return "<pre><code>" + s + "</code></pre>"
}
