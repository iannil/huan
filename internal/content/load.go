package content

import (
	"bytes"
	"container/list"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/iannil/huan/internal/config"
)

var versionCounter atomic.Uint64

const frontmatterDelim = "---"

// ParseCache reuses immutable parsed Markdown inputs across directory loads.
type ParseCache struct {
	mu           sync.Mutex
	maxBytes     int64
	bytes        int64
	entries      map[parseCacheKey]*list.Element
	lru          list.List
	hits, misses uint64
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

// ParseCacheStats describes cumulative lookups and retained input versions.
type ParseCacheStats struct {
	Hits, Misses    uint64
	Entries         int
	Bytes, MaxBytes int64
}

// NewParseCache creates a byte-bounded LRU cache for parsed Markdown inputs.
func NewParseCache(maxBytes int64) *ParseCache { return &ParseCache{maxBytes: max(maxBytes, 0)} }

// Stats returns a consistent snapshot of the cache counters and capacity.
func (c *ParseCache) Stats() ParseCacheStats {
	if c == nil {
		return ParseCacheStats{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return ParseCacheStats{Hits: c.hits, Misses: c.misses, Entries: len(c.entries), Bytes: c.bytes, MaxBytes: c.maxBytes}
}

func (c *ParseCache) peek(key parseCacheKey) bool {
	c.mu.Lock()
	_, ok := c.entries[key]
	c.mu.Unlock()
	return ok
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
	size := int64(2048 + len(key.path))
	for _, f := range parsedPageStrings(page) {
		size += int64(len(*f))
	}
	for _, s := range [][]string{page.Tags, page.Keywords} {
		for _, v := range s {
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
		c.entries = make(map[parseCacheKey]*list.Element)
	}
	stored := cloneParsedPage(page)
	stored.FilePath, stored.RelPath, stored.Language = "", "", ""
	for _, f := range parsedPageStrings(stored) {
		*f = strings.Clone(*f)
	}
	for _, s := range [][]string{stored.Tags, stored.Keywords} {
		for i, v := range s {
			s[i] = strings.Clone(v)
		}
	}
	key.path = strings.Clone(key.path)
	c.entries[key] = c.lru.PushFront(parseCacheEntry{key: key, page: stored, size: size})
	c.bytes += size
}

func parsedPageStrings(p *Page) []*string {
	return []*string{
		&p.Title, &p.Date, &p.PublishDate, &p.ExpiryDate, &p.Lastmod,
		&p.Type, &p.Slug, &p.Description, &p.Author, &p.Image, &p.FeaturedImage,
		&p.RawContent, &p.Build.List, &p.Build.Render,
		&p.Cascade.Build.List, &p.Cascade.Build.Render,
		&p.Cascade.Sitemap.ChangeFreq, &p.Sitemap.ChangeFreq,
	}
}

func cloneParsedPage(page *Page) *Page {
	res := *page
	res.Tags, res.Keywords = slices.Clone(page.Tags), slices.Clone(page.Keywords)
	res.Parent = nil
	res.Pages, res.RegularPages, res.RegularPagesRecursive, res.Sections = nil, nil, nil, nil
	return &res
}

// ParseFrontmatter splits a markdown file into frontmatter and body.
func ParseFrontmatter(data []byte) (frontmatter map[string]interface{}, body string, err error) {
	data = bytes.TrimSpace(data)
	rest, ok := bytes.CutPrefix(data, []byte(frontmatterDelim))
	if !ok {
		return nil, string(data), nil
	}
	switch {
	case bytes.HasPrefix(rest, []byte("\r\n")):
		rest = rest[2:]
	case bytes.HasPrefix(rest, []byte("\n")):
		rest = rest[1:]
	default:
		return nil, string(data), nil
	}
	fmEnd, bodyStart := findClosingFrontmatterLine(rest)
	if fmEnd < 0 {
		return nil, "", fmt.Errorf("unclosed frontmatter")
	}
	frontmatter = make(map[string]interface{})
	if err := yaml.Unmarshal(rest[:fmEnd], &frontmatter); err != nil {
		return nil, "", fmt.Errorf("parse frontmatter: %w", err)
	}
	return frontmatter, strings.TrimSpace(string(rest[bodyStart:])), nil
}

func findClosingFrontmatterLine(rest []byte) (fmEnd, bodyStart int) {
	for pos := 0; pos <= len(rest); {
		nl := bytes.IndexByte(rest[pos:], '\n')
		line, nextPos := rest[pos:], len(rest)
		if nl >= 0 {
			line, nextPos = rest[pos:pos+nl], pos+nl+1
		}
		if bytes.Equal(bytes.TrimRight(line, " \t\r"), []byte(frontmatterDelim)) {
			return pos, nextPos
		}
		if nl < 0 {
			break
		}
		pos = nextPos
	}
	return -1, -1
}

// LoadPageFromFrontmatterData creates a Page from raw file bytes.
func LoadPageFromFrontmatterData(data []byte, relPath string) (*Page, error) {
	fm, body, err := ParseFrontmatter(data)
	if err != nil {
		return nil, fmt.Errorf("LoadPageFromFrontmatterData parse %s: %w", relPath, err)
	}
	return loadPageFromFrontmatter(fm, body, relPath)
}

func parsePageBytes(path string, data []byte) (*Page, error) {
	fm, body, err := ParseFrontmatter(data)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	page, err := loadPageFromFrontmatter(fm, body, "")
	if err != nil {
		return nil, fmt.Errorf("load %s: %w", path, err)
	}
	return page, nil
}

func loadPageFromFrontmatter(fm map[string]interface{}, body, relPath string) (*Page, error) {
	p := &Page{
		RawContent: body, RelPath: relPath,
		Title: strField(fm, "title"), Description: strField(fm, "description"),
		Author: strField(fm, "author"), Image: strField(fm, "image"),
		FeaturedImage: strField(fm, "featured_image"), Slug: strField(fm, "slug"),
		Type: strField(fm, "type"), Draft: boolField(fm, "draft"),
		Hidden: boolField(fm, "hidden"), Weight: intField(fm, "weight"),
		Tags: strSliceField(fm, "tags"), Keywords: strSliceField(fm, "keywords"),
		Date: strField(fm, "date"), PublishDate: strField(fm, "publishDate"),
		ExpiryDate: strField(fm, "expiryDate"),
	}
	p.DateParsed = parseDate(p.Date)
	p.PublishDateParsed = parseDate(p.PublishDate)
	if p.PublishDateParsed.IsZero() {
		p.PublishDateParsed = p.DateParsed
	}
	p.ExpiryDateParsed = parseDate(p.ExpiryDate)
	if lm := strField(fm, "lastmod"); lm != "" {
		p.Lastmod, p.LastmodParsed = lm, parseDate(lm)
	} else {
		p.Lastmod, p.LastmodParsed = p.Date, p.DateParsed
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
	p.Version = versionCounter.Add(1)
	return p, nil
}

// LoadDir recursively loads all .md files from contentDir.
func LoadDir(contentDir string) ([]*Page, error) { return LoadDirWithCache(contentDir, nil, nil) }

// LoadDirWithObserver loads pages and calls observe with each file's raw bytes.
func LoadDirWithObserver(contentDir string, observe func(path string, data []byte)) ([]*Page, error) {
	return LoadDirWithCache(contentDir, nil, observe)
}

type loadedItem struct {
	path, relPath, langCode string
	data                    []byte
	key                     parseCacheKey
	cachedHit               bool
	page                    *Page
	readErr, err            error
}

// LoadDirWithCache loads all Markdown files in parallel and optionally reuses cached parses.
func LoadDirWithCache(contentDir string, cache *ParseCache, observe func(path string, data []byte)) ([]*Page, error) {
	var paths []string
	err := filepath.WalkDir(contentDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Ext(path) != ".md" {
			return err
		}
		paths = append(paths, path)
		return nil
	})
	if err != nil || len(paths) == 0 {
		return nil, err
	}
	items := make([]loadedItem, len(paths))
	workers := min(max(runtime.GOMAXPROCS(0), 1), len(paths))
	var nextIdx atomic.Int64
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for {
				i := int(nextIdx.Add(1) - 1)
				if i >= len(paths) {
					return
				}
				loadOneItem(&items[i], contentDir, paths[i], cache, observe != nil)
			}
		}()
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
				data, err := os.ReadFile(it.path)
				if err != nil {
					return pages, fmt.Errorf("read %s: %w", it.path, err)
				}
				if page, err = parsePageBytes(it.path, data); err != nil {
					return pages, err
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
		page.RelPath, page.FilePath, page.Language = it.relPath, it.path, it.langCode
		pages = append(pages, page)
	}
	return pages, nil
}

func loadOneItem(it *loadedItem, contentDir, p string, cache *ParseCache, keepData bool) {
	it.path = p
	data, err := os.ReadFile(p)
	if err != nil {
		it.readErr = fmt.Errorf("read %s: %w", p, err)
		return
	}
	if keepData {
		it.data = data
	}
	relPath, err := filepath.Rel(contentDir, p)
	if err != nil {
		it.err = fmt.Errorf("relpath %s: %w", p, err)
		return
	}
	relPath = filepath.ToSlash(relPath)
	if lang := detectLanguageFromFilename(filepath.Base(p)); lang != "" {
		relPath, it.langCode = strings.TrimSuffix(relPath, "."+lang+".md")+".md", lang
	}
	it.relPath = relPath
	if cache != nil {
		absPath, err := filepath.Abs(p)
		if err != nil {
			it.err = fmt.Errorf("abspath %s: %w", p, err)
			return
		}
		it.key = parseCacheKey{path: absPath, hash: sha256.Sum256(data)}
		if cache.peek(it.key) {
			it.cachedHit = true
			return
		}
	}
	it.page, it.err = parsePageBytes(p, data)
}

func detectLanguageFromFilename(name string) string {
	base, ok := strings.CutSuffix(name, ".md")
	if !ok {
		return ""
	}
	dot := strings.LastIndexByte(base, '.')
	if dot < 0 {
		return ""
	}
	suffix := base[dot+1:]
	if len(suffix) < 2 || len(suffix) > 8 {
		return ""
	}
	for _, r := range suffix {
		if !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9') && r != '-' {
			return ""
		}
	}
	return suffix
}

func strField(m map[string]interface{}, key string) string {
	v, ok := m[key]
	if !ok {
		return ""
	}
	switch val := v.(type) {
	case string:
		return val
	case time.Time:
		return val.Format("2006-01-02T15:04:05Z07:00")
	default:
		return fmt.Sprintf("%v", val)
	}
}

func boolField(m map[string]interface{}, key string) bool {
	switch val := m[key].(type) {
	case bool:
		return val
	case string:
		return val == "true"
	}
	return false
}

func intField(m map[string]interface{}, key string) int {
	switch val := m[key].(type) {
	case int:
		return val
	case float64:
		return int(val)
	}
	return 0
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
	if s == "" {
		return time.Time{}
	}
	for _, f := range []string{"2006-01-02T15:04:05Z07:00", "2006-01-02T15:04:05Z", "2006-01-02", time.RFC3339} {
		if t, err := time.Parse(f, s); err == nil {
			return t
		}
	}
	return time.Time{}
}
