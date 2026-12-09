package content

import (
	"bytes"
	"cmp"
	"container/list"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"html/template"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/text/cases"
	"golang.org/x/text/collate"
	"golang.org/x/text/language"
	"gopkg.in/yaml.v3"

	"github.com/iannil/huan/internal/config"
	"github.com/iannil/huan/internal/i18n"
)

var versionCounter atomic.Uint64

const frontmatterDelim = "---"

type Page struct {
	Title         string                   `yaml:"title"`
	Date          string                   `yaml:"date"`
	PublishDate   string                   `yaml:"publishDate"`
	ExpiryDate    string                   `yaml:"expiryDate"`
	Lastmod       string                   `yaml:"lastmod"`
	Draft         bool                     `yaml:"draft"`
	Hidden        bool                     `yaml:"hidden"`
	Type          string                   `yaml:"type"`
	Slug          string                   `yaml:"slug"`
	Tags          []string                 `yaml:"tags"`
	Keywords      []string                 `yaml:"keywords"`
	Description   string                   `yaml:"description"`
	Author        string                   `yaml:"author"`
	Image         string                   `yaml:"image"`
	FeaturedImage string                   `yaml:"featured_image"`
	Build         config.BuildConfig       `yaml:"build"`
	Cascade       config.CascadeConfig     `yaml:"cascade"`
	Sitemap       config.SitemapPageConfig `yaml:"sitemap"`

	FilePath, RelPath, URL, Section, Kind, Language, Plain, RawContent string
	RawFileBytes                                                       []byte
	Content, Summary                                                   template.HTML
	WordCount, ReadingTime, Weight                                     int
	DateParsed, PublishDateParsed, ExpiryDateParsed, LastmodParsed     time.Time
	Version                                                            uint64
	Parent                                                             *Page
	Pages, RegularPages, RegularPagesRecursive, Sections               []*Page
}

func (p *Page) IsHome() bool    { return p.Kind == "home" }
func (p *Page) IsPage() bool    { return p.Kind == "page" }
func (p *Page) IsSection() bool { return p.Kind == "section" }
func (p *Page) IsDefaultLanguage(defaultCode string) bool {
	return p.Language == "" || p.Language == defaultCode
}

type Site struct {
	Title, BaseURL, Language string
	Params, Data             map[string]interface{}
	Menus                    map[string][]config.MenuItem
	Pages, RegularPages      []*Page
	Taxonomies               map[string]Taxonomy
	Config                   *config.Config
	Sections                 map[string]*Page
	TaxonomyOriginalCase     map[string]map[string]string
}

type Taxonomy map[string][]*Page

func LoadDataFiles(dataDir string) (map[string]interface{}, error) {
	result := map[string]interface{}{}
	entries, err := os.ReadDir(dataDir)
	if err != nil {
		if os.IsNotExist(err) {
			return result, nil
		}
		return nil, fmt.Errorf("read data dir: %w", err)
	}
	for _, entry := range entries {
		full := filepath.Join(dataDir, entry.Name())
		if entry.IsDir() {
			sub, err := LoadDataFiles(full)
			if err != nil {
				return nil, err
			}
			result[entry.Name()] = sub
			continue
		}
		ext := filepath.Ext(entry.Name())
		if ext != ".yaml" && ext != ".yml" && ext != ".json" {
			continue
		}
		data, err := os.ReadFile(full)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", full, err)
		}
		var val interface{}
		if ext == ".json" {
			err = json.Unmarshal(data, &val)
		} else {
			err = yaml.Unmarshal(data, &val)
			val = convertYAMLToMap(val)
		}
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", full, err)
		}
		result[strings.TrimSuffix(entry.Name(), ext)] = val
	}
	return result, nil
}

func convertYAMLToMap(v interface{}) interface{} {
	switch val := v.(type) {
	case map[string]interface{}:
		m := make(map[string]interface{}, len(val))
		for k, item := range val {
			m[k] = convertYAMLToMap(item)
		}
		return m
	case map[interface{}]interface{}:
		m := make(map[string]interface{}, len(val))
		for k, item := range val {
			m[fmt.Sprintf("%v", k)] = convertYAMLToMap(item)
		}
		return m
	case []interface{}:
		for i, item := range val {
			val[i] = convertYAMLToMap(item)
		}
		return val
	}
	return v
}

type ParseCache struct {
	mu              sync.Mutex
	maxBytes, bytes int64
	entries         map[parseCacheKey]*list.Element
	lru             list.List
	hits, misses    uint64
}

type parseCacheKey struct {
	path string
	hash [sha256.Size]byte
}

type parseCacheEntry struct {
	key  parseCacheKey
	page *Page
	size int64
}

type ParseCacheStats struct {
	Hits, Misses    uint64
	Entries         int
	Bytes, MaxBytes int64
}

func NewParseCache(maxBytes int64) *ParseCache { return &ParseCache{maxBytes: max(maxBytes, 0)} }

func (c *ParseCache) Stats() ParseCacheStats {
	if c == nil {
		return ParseCacheStats{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return ParseCacheStats{c.hits, c.misses, len(c.entries), c.bytes, c.maxBytes}
}

func (c *ParseCache) get(key parseCacheKey) (*Page, bool) {
	c.mu.Lock()
	e, ok := c.entries[key]
	if !ok {
		c.misses++
		c.mu.Unlock()
		return nil, false
	}
	c.hits++
	c.lru.MoveToFront(e)
	page := e.Value.(parseCacheEntry).page
	c.mu.Unlock()
	res := cloneParsedPage(page)
	res.Version = versionCounter.Add(1)
	return res, true
}

func (c *ParseCache) put(key parseCacheKey, page *Page) {
	c.mu.Lock()
	defer c.mu.Unlock()
	stored := cloneParsedPage(page)
	stored.FilePath, stored.RelPath, stored.Language, stored.RawFileBytes = "", "", "", nil
	size := int64(2048 + len(key.path))
	for _, f := range []*string{
		&stored.Title, &stored.Date, &stored.PublishDate, &stored.ExpiryDate, &stored.Lastmod,
		&stored.Type, &stored.Slug, &stored.Description, &stored.Author, &stored.Image,
		&stored.FeaturedImage, &stored.RawContent, &stored.Build.List, &stored.Build.Render,
		&stored.Cascade.Build.List, &stored.Cascade.Build.Render,
		&stored.Cascade.Sitemap.ChangeFreq, &stored.Sitemap.ChangeFreq,
	} {
		*f = strings.Clone(*f)
		size += int64(len(*f))
	}
	for _, s := range [][]string{stored.Tags, stored.Keywords} {
		for i, v := range s {
			s[i] = strings.Clone(v)
			size += 32 + int64(len(v))
		}
	}
	if size > c.maxBytes {
		return
	}
	if e, ok := c.entries[key]; ok {
		c.lru.MoveToFront(e)
		return
	}
	for c.bytes > c.maxBytes-size {
		oldest := c.lru.Back()
		entry := oldest.Value.(parseCacheEntry)
		delete(c.entries, entry.key)
		c.bytes -= entry.size
		c.lru.Remove(oldest)
	}
	if c.entries == nil {
		c.entries = map[parseCacheKey]*list.Element{}
	}
	key.path = strings.Clone(key.path)
	c.entries[key] = c.lru.PushFront(parseCacheEntry{key, stored, size})
	c.bytes += size
}

func cloneParsedPage(page *Page) *Page {
	res := *page
	res.Tags, res.Keywords = slices.Clone(page.Tags), slices.Clone(page.Keywords)
	res.Parent, res.Pages, res.RegularPages, res.RegularPagesRecursive, res.Sections = nil, nil, nil, nil, nil
	return &res
}

func ParseFrontmatter(data []byte) (map[string]interface{}, string, error) {
	data = bytes.TrimSpace(data)
	rest, ok := bytes.CutPrefix(data, []byte(frontmatterDelim))
	if !ok {
		return nil, string(data), nil
	}
	if r, ok := bytes.CutPrefix(rest, []byte("\r\n")); ok {
		rest = r
	} else if r, ok := bytes.CutPrefix(rest, []byte("\n")); ok {
		rest = r
	} else {
		return nil, string(data), nil
	}
	for pos := 0; pos <= len(rest); {
		line, next := rest[pos:], len(rest)
		if nl := bytes.IndexByte(line, '\n'); nl >= 0 {
			line, next = line[:nl], pos+nl+1
		}
		if bytes.Equal(bytes.TrimRight(line, " \t\r"), []byte(frontmatterDelim)) {
			fm := map[string]interface{}{}
			if err := yaml.Unmarshal(rest[:pos], &fm); err != nil {
				return nil, "", fmt.Errorf("parse frontmatter: %w", err)
			}
			return fm, strings.TrimSpace(string(rest[next:])), nil
		}
		if next == len(rest) {
			break
		}
		pos = next
	}
	return nil, "", fmt.Errorf("unclosed frontmatter")
}

func LoadPageFromFrontmatterData(data []byte, relPath string) (*Page, error) {
	if p, ok := tryParsePageFast(data, relPath); ok {
		return p, nil
	}
	fm, body, err := ParseFrontmatter(data)
	if err != nil {
		return nil, fmt.Errorf("LoadPageFromFrontmatterData parse %s: %w", relPath, err)
	}
	return loadPageFromFrontmatter(fm, body, relPath), nil
}

func parsePageBytes(path string, data []byte) (*Page, error) {
	if p, ok := tryParsePageFast(data, ""); ok {
		return p, nil
	}
	fm, body, err := ParseFrontmatter(data)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return loadPageFromFrontmatter(fm, body, ""), nil
}

// tryParsePageFast parses simple flat YAML frontmatter without reflection or
// map allocation, returning (nil, false) on any complex/ambiguous YAML so the
// caller falls back to yaml.v3.
func tryParsePageFast(data []byte, relPath string) (*Page, bool) {
	trimmed := bytes.TrimSpace(data)
	rest, ok := bytes.CutPrefix(trimmed, []byte(frontmatterDelim))
	if !ok {
		return loadPageFromFrontmatter(nil, string(trimmed), relPath), true
	}
	if r, ok := bytes.CutPrefix(rest, []byte("\r\n")); ok {
		rest = r
	} else if r, ok := bytes.CutPrefix(rest, []byte("\n")); ok {
		rest = r
	} else {
		return loadPageFromFrontmatter(nil, string(trimmed), relPath), true
	}
	fmEnd, bodyStart := -1, -1
	for pos := 0; pos <= len(rest); {
		line, next := rest[pos:], len(rest)
		if nl := bytes.IndexByte(line, '\n'); nl >= 0 {
			line, next = line[:nl], pos+nl+1
		}
		if bytes.Equal(bytes.TrimRight(line, " \t\r"), []byte(frontmatterDelim)) {
			fmEnd, bodyStart = pos, next
			break
		}
		if next == len(rest) {
			break
		}
		pos = next
	}
	if fmEnd < 0 {
		return nil, false
	}
	p := &Page{RawContent: strings.TrimSpace(string(rest[bodyStart:])), RelPath: relPath, Version: versionCounter.Add(1)}
	fm := string(rest[:fmEnd])
	var listKey string
	var lastmodRaw string
	for pos := 0; pos < len(fm); {
		nl := strings.IndexByte(fm[pos:], '\n')
		var line string
		if nl < 0 {
			line, pos = fm[pos:], len(fm)
		} else {
			line, pos = fm[pos:pos+nl], pos+nl+1
		}
		line = strings.TrimRight(line, "\r")
		trim := strings.TrimSpace(line)
		if trim == "" || trim[0] == '#' {
			continue
		}
		if line[0] == ' ' || line[0] == '\t' || line[0] == '-' {
			if listKey != "" && strings.HasPrefix(trim, "- ") {
				item, ok := parseFastScalar(strings.TrimSpace(trim[2:]))
				if !ok {
					return nil, false
				}
				if listKey == "tags" {
					p.Tags = append(p.Tags, item)
				} else if listKey == "keywords" {
					p.Keywords = append(p.Keywords, item)
				}
				continue
			}
			// Nested mapping/list under another key: fall back to yaml.v3.
			return nil, false
		}
		listKey = ""
		colon := strings.IndexByte(line, ':')
		if colon <= 0 {
			return nil, false
		}
		key := strings.TrimSpace(line[:colon])
		rawVal := strings.TrimSpace(line[colon+1:])
		if key == "build" || key == "cascade" || key == "sitemap" {
			return nil, false
		}
		if rawVal == "" {
			if key == "tags" || key == "keywords" {
				listKey = key
			}
			continue
		}
		if rawVal[0] == '|' || rawVal[0] == '>' || rawVal[0] == '&' || rawVal[0] == '*' || rawVal[0] == '{' {
			return nil, false
		}
		switch key {
		case "tags", "keywords":
			items, ok := parseFastInlineSlice(rawVal)
			if !ok {
				return nil, false
			}
			if key == "tags" {
				p.Tags = items
			} else {
				p.Keywords = items
			}
		case "draft", "hidden":
			switch strings.ToLower(rawVal) {
			case "true":
				if key == "draft" {
					p.Draft = true
				} else {
					p.Hidden = true
				}
			case "false":
			default:
				return nil, false
			}
		case "weight":
			w, err := strconv.Atoi(rawVal)
			if err != nil {
				return nil, false
			}
			p.Weight = w
		case "title", "description", "author", "image", "featured_image", "slug", "type", "date", "publishDate", "expiryDate", "lastmod":
			val, ok := parseFastScalar(rawVal)
			if !ok {
				return nil, false
			}
			// Match yaml.v3 + strField normalization for unquoted ISO dates.
			if (key == "date" || key == "publishDate" || key == "expiryDate" || key == "lastmod") && rawVal[0] != '"' && rawVal[0] != '\'' {
				if t := parseDate(val); !t.IsZero() {
					val = t.Format("2006-01-02T15:04:05Z07:00")
				}
			}
			switch key {
			case "title":
				p.Title = val
			case "description":
				p.Description = val
			case "author":
				p.Author = val
			case "image":
				p.Image = val
			case "featured_image":
				p.FeaturedImage = val
			case "slug":
				p.Slug = val
			case "type":
				p.Type = val
			case "date":
				p.Date = val
			case "publishDate":
				p.PublishDate = val
			case "expiryDate":
				p.ExpiryDate = val
			case "lastmod":
				lastmodRaw = val
			}
		default:
			// Unknown flat scalar/inline list is ignored by loadPageFromFrontmatter;
			// only bail out if it starts a multi-line or complex construct (handled above).
		}
	}
	p.DateParsed, p.PublishDateParsed, p.ExpiryDateParsed = parseDate(p.Date), parseDate(p.PublishDate), parseDate(p.ExpiryDate)
	if p.PublishDateParsed.IsZero() {
		p.PublishDateParsed = p.DateParsed
	}
	p.Lastmod, p.LastmodParsed = p.Date, p.DateParsed
	if lastmodRaw != "" {
		p.Lastmod, p.LastmodParsed = lastmodRaw, parseDate(lastmodRaw)
	}
	return p, true
}

func parseFastScalar(raw string) (string, bool) {
	if raw == "" {
		return "", true
	}
	if raw[0] == '"' {
		if len(raw) < 2 || raw[len(raw)-1] != '"' || strings.ContainsAny(raw[1:len(raw)-1], `\"`) {
			return "", false
		}
		return raw[1 : len(raw)-1], true
	}
	if raw[0] == '\'' {
		if len(raw) < 2 || raw[len(raw)-1] != '\'' || strings.IndexByte(raw[1:len(raw)-1], '\'') >= 0 {
			return "", false
		}
		return raw[1 : len(raw)-1], true
	}
	// Plain unquoted scalar: bail on inline comments, flow indicators, or null literals.
	if strings.Contains(raw, " #") || raw[0] == '[' || raw[0] == '{' || raw == "null" || raw == "~" {
		return "", false
	}
	return raw, true
}

func parseFastInlineSlice(raw string) ([]string, bool) {
	if len(raw) < 2 || raw[0] != '[' || raw[len(raw)-1] != ']' {
		return nil, false
	}
	inner := strings.TrimSpace(raw[1 : len(raw)-1])
	if inner == "" {
		return []string{}, true
	}
	if strings.ContainsAny(inner, `\'[]`) {
		return nil, false
	}
	var out []string
	for part := range strings.SplitSeq(inner, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		v, ok := parseFastScalar(part)
		if !ok {
			return nil, false
		}
		out = append(out, v)
	}
	return out, true
}

func loadPageFromFrontmatter(fm map[string]interface{}, body, relPath string) *Page {
	p := &Page{
		RawContent: body, RelPath: relPath,
		Title: strField(fm, "title"), Description: strField(fm, "description"),
		Author: strField(fm, "author"), Image: strField(fm, "image"),
		FeaturedImage: strField(fm, "featured_image"), Slug: strField(fm, "slug"),
		Type: strField(fm, "type"), Draft: boolField(fm, "draft"),
		Hidden: boolField(fm, "hidden"), Weight: intField(fm, "weight"),
		Tags: strSliceField(fm, "tags"), Keywords: strSliceField(fm, "keywords"),
		Date: strField(fm, "date"), PublishDate: strField(fm, "publishDate"),
		ExpiryDate: strField(fm, "expiryDate"), Version: versionCounter.Add(1),
	}
	p.DateParsed, p.PublishDateParsed, p.ExpiryDateParsed = parseDate(p.Date), parseDate(p.PublishDate), parseDate(p.ExpiryDate)
	if p.PublishDateParsed.IsZero() {
		p.PublishDateParsed = p.DateParsed
	}
	p.Lastmod, p.LastmodParsed = p.Date, p.DateParsed
	if lm := strField(fm, "lastmod"); lm != "" {
		p.Lastmod, p.LastmodParsed = lm, parseDate(lm)
	}
	parseBuild := func(m map[string]interface{}) config.BuildConfig {
		return config.BuildConfig{List: strField(m, "list"), Render: strField(m, "render"), PublishResources: boolField(m, "publishResources")}
	}
	if bc, ok := fm["build"].(map[string]interface{}); ok {
		p.Build = parseBuild(bc)
	}
	if cc, ok := fm["cascade"].(map[string]interface{}); ok {
		if cbc, ok := cc["build"].(map[string]interface{}); ok {
			p.Cascade.Build = parseBuild(cbc)
		}
		if sc, ok := cc["sitemap"].(map[string]interface{}); ok {
			p.Cascade.Sitemap.Disable = boolField(sc, "disable")
		}
	}
	if sc, ok := fm["sitemap"].(map[string]interface{}); ok {
		p.Sitemap.Disable = boolField(sc, "disable")
	}
	return p
}

func LoadDir(contentDir string) ([]*Page, error) { return LoadDirWithCache(contentDir, nil, nil) }

func LoadDirWithObserver(contentDir string, observe func(path string, data []byte)) ([]*Page, error) {
	return LoadDirWithCache(contentDir, nil, observe)
}

func LoadDirWithCache(contentDir string, cache *ParseCache, observe func(path string, data []byte)) ([]*Page, error) {
	var paths []string
	err := filepath.WalkDir(contentDir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && filepath.Ext(p) == ".md" {
			paths = append(paths, p)
		}
		return err
	})
	if err != nil || len(paths) == 0 {
		return nil, err
	}
	type loadedItem struct {
		path, relPath, langCode string
		data                    []byte
		key                     parseCacheKey
		cachedHit               bool
		page                    *Page
		readErr, err            error
	}
	items := make([]loadedItem, len(paths))
	var nextIdx atomic.Int64
	var wg sync.WaitGroup
	for range min(max(runtime.GOMAXPROCS(0), 1), len(paths)) {
		wg.Go(func() {
			for {
				i := int(nextIdx.Add(1) - 1)
				if i >= len(paths) {
					return
				}
				it, p := &items[i], paths[i]
				it.path = p
				data, err := os.ReadFile(p)
				if err != nil {
					it.readErr = fmt.Errorf("read %s: %w", p, err)
					continue
				}
				it.data = data
				relPath, err := filepath.Rel(contentDir, p)
				if err != nil {
					it.err = fmt.Errorf("relpath %s: %w", p, err)
					continue
				}
				relPath = filepath.ToSlash(relPath)
				if lang := DetectLanguageFromFilename(filepath.Base(p)); lang != "" {
					relPath, it.langCode = strings.TrimSuffix(relPath, "."+lang+".md")+".md", lang
				}
				it.relPath = relPath
				if cache != nil {
					absPath, err := filepath.Abs(p)
					if err != nil {
						it.err = fmt.Errorf("abspath %s: %w", p, err)
						continue
					}
					it.key = parseCacheKey{absPath, sha256.Sum256(data)}
					cache.mu.Lock()
					_, hit := cache.entries[it.key]
					cache.mu.Unlock()
					if hit {
						it.cachedHit = true
						continue
					}
				}
				it.page, it.err = parsePageBytes(p, data)
			}
		})
	}
	wg.Wait()

	pages := make([]*Page, 0, len(items))
	for i := range items {
		it := &items[i]
		if it.readErr != nil {
			return pages, it.readErr
		}
		if observe != nil {
			observe(it.path, it.data)
		}
		var page *Page
		if cache != nil && it.key.path != "" {
			if p, ok := cache.get(it.key); ok {
				page = p
			} else if it.cachedHit {
				var perr error
				if page, perr = parsePageBytes(it.path, it.data); perr != nil {
					return pages, perr
				}
				cache.put(it.key, page)
			}
		}
		if it.err != nil {
			return pages, it.err
		}
		if page == nil {
			page = it.page
			if cache != nil {
				cache.put(it.key, page)
			}
		}
		page.RelPath, page.FilePath, page.Language, page.RawFileBytes = it.relPath, it.path, it.langCode, it.data
		pages = append(pages, page)
	}
	return pages, nil
}

func detectLanguageFromFilename(name string) string { return DetectLanguageFromFilename(name) }
func DetectLanguageFromFilename(name string) string {
	base, ok := strings.CutSuffix(name, ".md")
	dot := strings.LastIndexByte(base, '.')
	if !ok || dot < 0 {
		return ""
	}
	suffix := base[dot+1:]
	if len(suffix) < 2 || len(suffix) > 8 || strings.ContainsFunc(suffix, func(r rune) bool {
		return !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9') && r != '-'
	}) {
		return ""
	}
	return suffix
}

func strField(m map[string]interface{}, key string) string {
	switch val := m[key].(type) {
	case nil:
		return ""
	case string:
		return val
	case time.Time:
		return val.Format("2006-01-02T15:04:05Z07:00")
	default:
		return fmt.Sprintf("%v", val)
	}
}

func boolField(m map[string]interface{}, key string) bool {
	if b, ok := m[key].(bool); ok {
		return b
	}
	s, _ := m[key].(string)
	return s == "true"
}

func intField(m map[string]interface{}, key string) int {
	if n, ok := m[key].(int); ok {
		return n
	}
	f, _ := m[key].(float64)
	return int(f)
}

func strSliceField(m map[string]interface{}, key string) []string {
	switch val := m[key].(type) {
	case []interface{}:
		out := make([]string, 0, len(val))
		for _, item := range val {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	case []string:
		return val
	}
	return nil
}

func parseDate(s string) time.Time {
	for _, f := range []string{"2006-01-02T15:04:05Z07:00", "2006-01-02T15:04:05Z", "2006-01-02", time.RFC3339} {
		if t, err := time.Parse(f, s); err == nil {
			return t
		}
	}
	return time.Time{}
}

func BuildTree(pages []*Page, cfg *config.Config, _ string) (*Site, error) {
	site := &Site{
		Title: cfg.Title, BaseURL: cfg.BaseURL, Language: cfg.LanguageCode,
		Params: paramsToMap(cfg), Menus: cfg.Menu, Config: cfg,
		Sections: map[string]*Page{}, Data: map[string]interface{}{},
	}
	sectionMap, topLevelHasNonIndex := map[string]*Page{}, map[string]bool{}
	for _, p := range pages {
		computePageMeta(p)
		if filepath.Base(p.RelPath) == "_index.md" {
			dir := filepath.Dir(p.RelPath)
			p.Kind = "section"
			if dir == "." {
				p.Kind = "home"
			}
			sectionMap[dir] = p
		} else if p.Kind == "page" && !p.Draft && p.Build.List != "never" {
			if parts := strings.Split(filepath.ToSlash(p.RelPath), "/"); len(parts) > 1 && parts[len(parts)-1] != "index.md" {
				topLevelHasNonIndex[parts[0]] = true
			}
		}
	}
	for _, dir := range slices.Sorted(maps.Keys(topLevelHasNonIndex)) {
		if sectionMap[dir] == nil {
			title := cases.Title(language.English).String(strings.NewReplacer("-", " ", "_", " ").Replace(dir))
			sp := &Page{Title: title, Kind: "section", Section: dir, URL: "/" + dir + "/", RelPath: dir + "/_index.md"}
			computePageMeta(sp)
			sectionMap[dir] = sp
			pages = append(pages, sp)
		}
	}
	applyCascade := func(p, sec *Page) {
		if p.Kind == "page" {
			p.Build.List = cmp.Or(p.Build.List, sec.Cascade.Build.List)
			p.Build.Render = cmp.Or(p.Build.Render, sec.Cascade.Build.Render)
			p.Sitemap.Disable = p.Sitemap.Disable || sec.Cascade.Sitemap.Disable
		}
	}
	for _, p := range pages {
		if p.Kind == "home" {
			continue
		}
		search := filepath.Dir(p.RelPath)
		if filepath.Base(p.RelPath) == "_index.md" {
			search = filepath.Dir(search)
		}
		for ; search != "." && search != ""; search = filepath.Dir(search) {
			if sec := sectionMap[search]; sec != nil {
				if p.Parent == nil {
					p.Parent = sec
					if filepath.Base(p.RelPath) != "_index.md" {
						p.Kind = "page"
					}
				}
				applyCascade(p, sec)
			}
		}
		if rootSec := sectionMap["."]; rootSec != nil {
			applyCascade(p, rootSec)
		}
	}
	for _, p := range pages {
		if p.Parent == nil || (p.Kind == "page" && p.Build.List == "never") {
			continue
		}
		p.Parent.Pages = append(p.Parent.Pages, p)
		if p.Kind == "page" {
			p.Parent.RegularPages = append(p.Parent.RegularPages, p)
		} else if p.Kind == "section" {
			p.Parent.Sections = append(p.Parent.Sections, p)
		}
	}
	coll := i18n.BuildCollator(cfg.LanguageCode)
	for _, p := range pages {
		for _, list := range [][]*Page{p.Pages, p.RegularPages, p.Sections} {
			if len(list) > 1 {
				sortPagesDefault(list, coll)
			}
		}
	}
	homeExists := false
	for _, p := range pages {
		if p.Kind == "section" || p.Kind == "home" {
			p.RegularPagesRecursive = collectRegularPagesRecursive(p)
		}
		homeExists = homeExists || p.Kind == "home"
		site.Pages = append(site.Pages, p)
		if p.Kind == "page" && p.Build.List != "never" {
			site.RegularPages = append(site.RegularPages, p)
		}
	}
	if len(site.RegularPages) > 1 {
		sortPagesDefault(site.RegularPages, coll)
	}
	if !homeExists {
		hp := &Page{
			Title: site.Title, Kind: "home", URL: "/", RelPath: "_index.md",
			RegularPages: site.RegularPages, RegularPagesRecursive: site.RegularPages,
			Pages: slices.Clone(site.RegularPages),
		}
		site.Pages = append([]*Page{hp}, site.Pages...)
	}
	for _, dir := range slices.Sorted(maps.Keys(sectionMap)) {
		if dir != "." {
			slashDir := filepath.ToSlash(dir)
			top, _, _ := strings.Cut(slashDir, "/")
			if site.Sections[top] == nil || top == slashDir {
				site.Sections[top] = sectionMap[dir]
			}
		}
	}
	return site, nil
}

func collectRegularPagesRecursive(section *Page) []*Page {
	result := slices.Clone(section.RegularPages)
	for _, sub := range section.Sections {
		result = append(result, collectRegularPagesRecursive(sub)...)
	}
	return result
}

func sortPagesDefault(pages []*Page, coll *collate.Collator) {
	slices.SortStableFunc(pages, func(a, b *Page) int {
		if (a.Weight == 0) != (b.Weight == 0) {
			if b.Weight == 0 {
				return -1
			}
			return 1
		}
		if c := cmp.Compare(a.Weight, b.Weight); c != 0 {
			return c
		}
		if !a.DateParsed.Equal(b.DateParsed) {
			if a.DateParsed.After(b.DateParsed) {
				return -1
			}
			return 1
		}
		return cmp.Or(coll.CompareString(a.Title, b.Title), cmp.Compare(a.RelPath, b.RelPath))
	})
}

func computePageMeta(p *Page) {
	rel := filepath.ToSlash(p.RelPath)
	base, dir := filepath.Base(rel), filepath.Dir(rel)
	isIdx := base == "_index.md" || base == "index.md"
	if isIdx && dir == "." {
		p.Kind, p.Section, p.URL = "home", "", "/"
		return
	}
	p.Kind = "page"
	if base == "_index.md" {
		p.Kind = "section"
	}
	if base != "index.md" || strings.Count(rel, "/") >= 2 {
		if top, _, ok := strings.Cut(rel, "/"); ok {
			p.Section = top
		}
	}
	if isIdx {
		p.URL = "/" + dir + "/"
		return
	}
	seg := strings.TrimSuffix(base, ".md")
	if p.Slug != "" {
		var safe []string
		for s := range strings.SplitSeq(strings.ReplaceAll(p.Slug, "\\", "/"), "/") {
			if s = strings.TrimSpace(s); s != "" && s != "." && s != ".." {
				safe = append(safe, s)
			}
		}
		if len(safe) > 0 {
			seg = strings.Join(safe, "/")
		}
	}
	if dir == "." {
		p.URL = "/" + seg + "/"
	} else {
		p.URL = "/" + dir + "/" + seg + "/"
	}
}

func paramsToMap(cfg *config.Config) map[string]interface{} {
	social := make([]interface{}, 0, len(cfg.Social))
	for _, s := range cfg.Social {
		social = append(social, map[string]interface{}{"name": s.Name, "url": s.URL, "weight": s.Weight})
	}
	author := map[string]interface{}{"name": cfg.Params.Author.Name}
	return map[string]interface{}{
		"subTitle": cfg.Params.SubTitle, "subtitle": cfg.Params.SubTitle,
		"SubTitle": cfg.Params.SubTitle, "Subtitle": cfg.Params.SubTitle, "SUBTITLE": cfg.Params.SubTitle,
		"footerSlogan": cfg.Params.FooterSlogan, "FooterSlogan": cfg.Params.FooterSlogan,
		"keywords": cfg.Params.Keywords, "description": cfg.Params.Description,
		"copyrights": cfg.Params.Copyrights, "enableMathJax": cfg.Params.EnableMathJax,
		"enableSummary": cfg.Params.EnableSummary, "mainSections": cfg.Params.MainSections,
		"googleAnalytics": cfg.Params.GoogleAnalytics, "cdnURL": cfg.Params.CDNURL,
		"author": author, "Author": author,
		"social": social, "Social": slices.Clone(social),
	}
}
