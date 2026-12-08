package template

import (
	"fmt"
	"html/template"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/iannil/huan/internal/config"
	"github.com/iannil/huan/internal/content"
	"github.com/iannil/huan/internal/i18n"
	"github.com/iannil/huan/internal/theme"
)

// Context is the data object passed to every template; SiteContext and auxiliary types mirror Hugo's template model.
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
)

func cloneSort[S ~[]E, E any](s S, less func(E, E) bool) S {
	out := slices.Clone(s)
	sort.SliceStable(out, func(i, j int) bool { return less(out[i], out[j]) })
	return out
}
func asCtx(v interface{}) *Context { c, _ := v.(*Context); return c }

// AsCtx safely extracts a *Context from a slice element.
func AsCtx(v interface{}) *Context { return asCtx(v) }

func toPageSlice(items []interface{}) PageSlice {
	res := make(PageSlice, 0, len(items))
	for _, m := range items {
		if ctx := asCtx(m); ctx != nil {
			res = append(res, ctx)
		}
	}
	return res
}

func (p PageSlice) sortByTime(get func(*Context) time.Time) PageSlice {
	return cloneSort(p, func(ai, bi interface{}) bool {
		a, b := asCtx(ai), asCtx(bi)
		return a != nil && b != nil && get(a).Before(get(b))
	})
}

// PageSlice sorting, ordering, and inspection methods.
func (p PageSlice) ByDate() PageSlice {
	return p.sortByTime(func(c *Context) time.Time { return c.Date })
}
func (p PageSlice) ByLastmod() PageSlice {
	return p.sortByTime(func(c *Context) time.Time { return c.Lastmod })
}
func (p PageSlice) ByPublishDate() PageSlice { return p.ByDate() }
func (p PageSlice) Reverse() PageSlice       { out := slices.Clone(p); slices.Reverse(out); return out }
func (p PageSlice) Len() int                 { return len(p) }
func (p PageSlice) First() *Context {
	if len(p) == 0 {
		return &Context{}
	}
	return asCtx(p[0])
}
func (p PageSlice) latest() *Context {
	var best *Context
	for _, v := range p {
		if c := asCtx(v); c != nil && (best == nil || c.Lastmod.After(best.Lastmod)) {
			best = c
		}
	}
	return best
}

// SortDefault sorts in-place using Hugo's DefaultPageSort: Weight (0 last), Date desc, Title asc, RelPermalink asc.
func (p PageSlice) SortDefault(coll CompareFunc) {
	if coll == nil {
		coll = strings.Compare
	}
	sort.SliceStable(p, func(i, j int) bool {
		a, b := asCtx(p[i]), asCtx(p[j])
		if a == nil || b == nil {
			return false
		}
		if a.Weight != b.Weight {
			return b.Weight == 0 || (a.Weight != 0 && a.Weight < b.Weight)
		}
		if !a.Date.Equal(b.Date) {
			return a.Date.After(b.Date)
		}
		if c := coll(a.Title, b.Title); c != 0 {
			return c < 0
		}
		return a.RelPermalink < b.RelPermalink
	})
}

// GroupByDate groups pages by date layout, sorted newest-first across and within groups.
func (p PageSlice) GroupByDate(layout string) []DateGroup {
	groups, maxDate, langCode := map[string]PageSlice{}, map[string]time.Time{}, ""
	var keys []string
	for _, v := range p {
		c := asCtx(v)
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
		if di, dj := maxDate[keys[i]], maxDate[keys[j]]; !di.Equal(dj) {
			return di.After(dj)
		}
		return keys[i] > keys[j]
	})
	result := make([]DateGroup, 0, len(keys))
	for _, k := range keys {
		pages := groups[k]
		sort.SliceStable(pages, func(i, j int) bool {
			a, b := asCtx(pages[i]), asCtx(pages[j])
			if a == nil || b == nil {
				return false
			}
			if !a.Date.Equal(b.Date) {
				return a.Date.After(b.Date)
			}
			if c := coll.CompareString(a.Title, b.Title); c != 0 {
				return c > 0
			}
			var ap, bp string
			if a.File != nil {
				ap = a.File.Path
			}
			if b.File != nil {
				bp = b.File.Path
			}
			return ap > bp
		})
		result = append(result, DateGroup{Key: k, Pages: pages})
	}
	return result
}

// Taxonomy sorting and accessor methods.
func (t TermsList) ByCount() TermsList {
	return cloneSort(t, func(a, b TermSummaryExternal) bool { return a.Count > b.Count })
}
func (d *DataAccessor) GroupByDate(layout string) []DateGroup { return d.Pages.GroupByDate(layout) }
func (c *Context) TermsData() *DataAccessor {
	return &DataAccessor{Terms: TermsList(c.DataTerms), Plural: c.DataPlural}
}
func (t TaxonomyTerms) ByCount() TaxonomyTerms {
	return cloneSort(t, func(a, b TermCount) bool { return a.Count > b.Count })
}
func (t TaxonomyTerms) Alphabetical() TaxonomyTerms {
	return cloneSort(t, func(a, b TermCount) bool { return a.Term < b.Term })
}

// GetPage finds a page by ref/path, returning a zero Context stub when unmatched.
func (s *SiteContext) GetPage(args ...string) *Context {
	if len(args) > 0 {
		ref := strings.Trim(args[len(args)-1], "/")
		for _, item := range s.Pages {
			if p := asCtx(item); p != nil && strings.Trim(p.RelPermalink, "/") == ref {
				return p
			}
		}
	}
	return &Context{}
}

// Get returns the output format matching name case-insensitively, or nil.
func (p *PageOutputFormats) Get(name string) *PageOutputFormat {
	for i := range p.formats {
		if strings.EqualFold(p.formats[i].Name, name) {
			return &p.formats[i]
		}
	}
	return nil
}

// HTMLOnlyOutputFormats and DefaultPageOutputFormats construct standard page output format lists.
func HTMLOnlyOutputFormats(permalink, relPermalink string) *PageOutputFormats {
	return &PageOutputFormats{formats: []PageOutputFormat{
		{Name: "HTML", Rel: "alternate", MediaType: MediaType{Type: "text/html"}, Permalink: permalink, RelPermalink: relPermalink},
	}}
}
func DefaultPageOutputFormats(permalink, relPermalink string) *PageOutputFormats {
	out := HTMLOnlyOutputFormats(permalink, relPermalink)
	out.formats = append(out.formats, PageOutputFormat{
		Name: "RSS", Rel: "alternate", MediaType: MediaType{Type: "application/rss+xml"},
		Permalink: permalink + "index.xml", RelPermalink: relPermalink + "index.xml",
	})
	return out
}

// NewContext creates a template context from a Page and shared SiteContext.
func NewContext(p *content.Page, siteCtx *SiteContext, cfg *config.Config) *Context {
	lang := cfg.LanguageCode
	if lang == "" {
		lang = cfg.DefaultLanguageCode()
	}
	ctx := &Context{
		Title: p.Title, Type: pageType(p), Slug: p.Slug, Description: p.Description,
		Author: p.Author, Image: p.Image, FeaturedImage: p.FeaturedImage, Section: p.Section, Kind: p.Kind,
		Date: p.DateParsed, Lastmod: p.LastmodParsed, Draft: p.Draft, Hidden: p.Hidden,
		Tags: p.Tags, Keywords: p.Keywords, Weight: p.Weight, WordCount: p.WordCount,
		Content: p.Content, Summary: p.Summary, Plain: p.Plain, RawContent: p.RawContent,
		RelPermalink: permalinkEncode(p.URL), Permalink: permalinkEncode(cfg.BaseURL + strings.TrimPrefix(p.URL, "/")),
		Params: pageParams(p), Build: p.Build, Cascade: p.Cascade, Sitemap: mergeSitemap(cfg.Sitemap, p.Sitemap),
		Data: siteCtx.Data, Site: siteCtx, Scratch: NewScratch(),
		PageLanguage: lang, IsDefaultLanguage: lang == cfg.DefaultLanguageCode(),
		LanguagePrefix:   cfg.LanguageBaseURL(lang),
		TranslationLinks: buildTranslationLinks(p, cfg, lang, siteCtx.AvailableTranslations),
	}
	if p.FilePath != "" {
		ctx.File = &FileInfo{Path: p.RelPath, Dir: filepath.Dir(p.RelPath) + "/", BaseFileName: strings.TrimSuffix(filepath.Base(p.RelPath), ".md")}
	}
	ctx.OutputFormats = HTMLOnlyOutputFormats(ctx.Permalink, ctx.RelPermalink)
	if p.Kind == "home" || p.Kind == "section" || p.Kind == "taxonomy" || p.Kind == "term" {
		ctx.OutputFormats = DefaultPageOutputFormats(ctx.Permalink, ctx.RelPermalink)
	}
	return ctx
}

func buildTranslationLinks(p *content.Page, cfg *config.Config, currentLang string, available map[string]map[string]bool) []TranslationLink {
	if !cfg.IsMultiLanguage() {
		return nil
	}
	masterBase := strings.TrimRight(cfg.BaseURL, "/")
	if suffix := strings.Trim(cfg.LanguageBaseURL(currentLang), "/"); suffix != "" && strings.HasSuffix(masterBase, suffix) {
		masterBase = strings.TrimRight(masterBase[:len(masterBase)-len(suffix)], "/")
	}
	var out []TranslationLink
	for _, entry := range cfg.SortedLanguages() {
		if langs, ok := available[p.RelPath]; ok && !langs[entry.Code] {
			continue
		}
		langPrefix := ""
		if entry.Lang.BaseURL != "" {
			langPrefix = "/" + strings.Trim(entry.Lang.BaseURL, "/")
		}
		relURL := collapseDoubleSlashes(langPrefix + p.URL)
		absURL := collapseDoubleSlashes(masterBase + relURL)
		if !strings.HasSuffix(relURL, "/") {
			relURL += "/"
		}
		if !strings.HasSuffix(absURL, "/") && (!strings.HasPrefix(absURL, masterBase+"/") || absURL != masterBase) {
			absURL += "/"
		}
		out = append(out, TranslationLink{
			Lang: entry.Code, LanguageName: cfg.LanguageName(entry.Code),
			URL: absURL, RelPermalink: relURL, IsCurrent: entry.Code == currentLang,
		})
	}
	return out
}

func collapseDoubleSlashes(s string) string {
	const sentinel = "__SCHEME_SENTINEL__"
	return strings.ReplaceAll(strings.ReplaceAll(strings.ReplaceAll(s, "://", sentinel), "//", "/"), sentinel, "://")
}

// NewSiteContext builds the shared SiteContext once before page contexts.
func NewSiteContext(site *content.Site, cfg *config.Config) *SiteContext {
	return &SiteContext{
		Title: site.Title, BaseURL: site.BaseURL, LanguageCode: cfg.LanguageCode,
		Language: &LanguageContext{LanguageCode: cfg.LanguageCode},
		Params:   site.Params, Menus: site.Menus, Data: site.Data, Config: cfg,
		Author: &AuthorContext{Name: cfg.Author.Name}, Taxonomies: buildTaxonomyContexts(site.Taxonomies),
		OutputFormats: &OutputFormatsContext{},
	}
}

func mergeSitemap(siteDefault config.SitemapConfig, page config.SitemapPageConfig) config.SitemapPageConfig {
	res := config.SitemapPageConfig{Disable: page.Disable, ChangeFreq: siteDefault.ChangeFreq, Priority: siteDefault.Priority}
	if page.ChangeFreq != "" {
		res.ChangeFreq = page.ChangeFreq
	}
	if page.Priority > 0 {
		res.Priority = page.Priority
	}
	return res
}
func filterContexts(pages []*content.Page, lookup map[*content.Page]*Context, includeDrafts bool) PageSlice {
	var out PageSlice
	for _, p := range pages {
		if includeDrafts || !p.Draft {
			if c, ok := lookup[p]; ok {
				out = append(out, c)
			}
		}
	}
	return out
}

// PopulateSitePages fills siteCtx.Pages and RegularPages, excluding drafts when includeDrafts is false.
func PopulateSitePages(siteCtx *SiteContext, site *content.Site, lookup map[*content.Page]*Context, includeDrafts bool) {
	siteCtx.RegularPages = append(siteCtx.RegularPages, filterContexts(site.RegularPages, lookup, includeDrafts)...)
	siteCtx.Pages = append(siteCtx.Pages, filterContexts(site.Pages, lookup, includeDrafts)...)
}

// LinkPageRelationships populates Pages, RegularPages, RegularPagesRecursive, Parent, and derived section Date.
func LinkPageRelationships(ctx *Context, p *content.Page, lookup map[*content.Page]*Context, includeDrafts bool) {
	ctx.Pages = append(ctx.Pages, filterContexts(p.Pages, lookup, includeDrafts)...)
	ctx.RegularPages = append(ctx.RegularPages, filterContexts(p.RegularPages, lookup, includeDrafts)...)
	ctx.RegularPagesRecursive = append(ctx.RegularPagesRecursive, filterContexts(p.RegularPagesRecursive, lookup, includeDrafts)...)
	if c, ok := lookup[p.Parent]; ok {
		ctx.Parent = c
	}
	if (p.Kind == "section" || p.Kind == "home") && ctx.Date.IsZero() {
		for _, item := range ctx.RegularPagesRecursive {
			if c := asCtx(item); c != nil {
				for _, t := range []time.Time{c.Lastmod, c.Date} {
					if t.After(ctx.Date) {
						ctx.Date = t
					}
				}
			}
		}
	}
}

// Paginator, SetPaginator, and Paginate implement Hugo-compatible section pagination.
func (c *Context) Paginator() *PaginatorContext {
	if c.paginatorCache == nil {
		c.paginatorCache = c.Paginate(c.RegularPages)
	}
	return c.paginatorCache
}
func SetPaginator(c *Context, p *PaginatorContext) { c.paginatorCache = p }
func (c *Context) Paginate(args ...interface{}) *PaginatorContext {
	if c.paginatorCache != nil {
		return c.paginatorCache
	}
	size := 10
	if c.Site != nil && c.Site.Config != nil && c.Site.Config.Paginate > 0 {
		size = c.Site.Config.Paginate
	}
	pages := c.RegularPages
	if len(args) > 0 {
		if ps, ok := args[0].(PageSlice); ok {
			pages = ps
		} else if sl := toSlice(args[0]); sl != nil {
			pages = toPageSlice(sl)
		}
		if len(args) >= 2 {
			if n, ok := args[1].(int); ok && n > 0 {
				size = n
			}
		}
	}
	return buildPaginator(pages, size, c.RelPermalink)
}

func buildPaginator(pages PageSlice, size int, sectionURL string) *PaginatorContext {
	total, base := max((len(pages)+size-1)/size, 1), strings.TrimRight(sectionURL, "/")
	pagers := make([]*PaginatorContext, total)
	for i := range pagers {
		pageURL := sectionURL
		if i > 0 {
			pageURL = fmt.Sprintf("%s/page/%d/", base, i+1)
		}
		pagers[i] = &PaginatorContext{
			PageNumber: i + 1, URL: pageURL, Pages: pages[i*size : min((i+1)*size, len(pages))],
			TotalPages: total, PagerSize: size,
		}
	}
	for i, p := range pagers {
		if i > 0 {
			p.HasPrev, p.Prev = true, pagers[i-1]
		}
		if i < total-1 {
			p.HasNext, p.Next = true, pagers[i+1]
		}
		p.First, p.Last = pagers[0], pagers[total-1]
	}
	return pagers[0]
}

// Kind, date, and translation accessors on Context.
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

// FormatDate formats t with layout, returning "" for the zero time.
func FormatDate(layout string, t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Format(layout)
}

func permalinkEncode(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r < 128 {
			b.WriteRune(r)
		} else {
			appendPercentEncoded(&b, r)
		}
	}
	return b.String()
}
func pageType(p *content.Page) string {
	if p.Type != "" {
		return p.Type
	}
	return p.Section
}
func pageParams(p *content.Page) map[string]interface{} {
	m := map[string]interface{}{
		"title": p.Title, "date": p.Date, "draft": p.Draft, "hidden": p.Hidden,
		"tags": p.Tags, "keywords": p.Keywords, "description": p.Description,
		"slug": p.Slug, "type": p.Type, "image": p.Image, "featured_image": p.FeaturedImage,
	}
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

// Renderer executes templates with pooled cloned workers for concurrent safety.
type (
	Renderer struct {
		tmpl    *template.Template
		funcMap template.FuncMap
		workers sync.Pool
	}
	renderWorker struct {
		tmpl *template.Template
		site *SiteContext
	}
)

// NewRenderer creates a Renderer backed by the given factory template.
func NewRenderer(tmpl *template.Template, funcMap template.FuncMap) *Renderer {
	return &Renderer{tmpl: tmpl, funcMap: funcMap}
}

// Render executes a named template with the given context.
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
	defer func() { worker.site = nil; r.workers.Put(worker) }()
	var buf strings.Builder
	if err := worker.tmpl.ExecuteTemplate(&buf, templateName, ctx); err != nil {
		return "", fmt.Errorf("execute %s: %w", templateName, err)
	}
	return buf.String(), nil
}
func (r *Renderer) newWorker() (*renderWorker, error) {
	cloned, err := r.tmpl.Clone()
	if err != nil {
		return nil, fmt.Errorf("clone template: %w", err)
	}
	worker := &renderWorker{tmpl: cloned}
	partialFn := makePartialFunc(cloned.Lookup)
	perBuild := template.FuncMap{"partial": partialFn, "partialCached": partialFn, "site": func() *SiteContext { return worker.site }}
	for _, k := range []string{"i18n", "T", "absURL", "relURL"} {
		if fn, ok := r.funcMap[k]; ok {
			perBuild[k] = fn
		}
	}
	cloned.Funcs(perBuild)
	return worker, nil
}

// LoadAllTemplates discovers and loads all templates for a site.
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
