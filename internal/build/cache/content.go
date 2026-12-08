// Package cache provides content and per-build template context caches for the build pipeline.
package cache

import (
	"container/list"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/iannil/huan/internal/content"
	tmpl "github.com/iannil/huan/internal/template"
)

// LoadPageFunc loads a single page from the given content-relative path and returns its mtime.
type LoadPageFunc func(path string) (*content.Page, time.Time, error)

type pageEntry struct {
	key     string
	page    *content.Page
	mtime   time.Time
	element *list.Element
}

// ContentCache provides thread-safe LRU caching for loaded content pages keyed by content-relative path.
type ContentCache struct {
	mu    sync.RWMutex
	items map[string]*pageEntry
	lru   *list.List
	max   int
}

// NewContentCache creates a ContentCache with the given max entries (default 5000 if <= 0).
func NewContentCache(max int) *ContentCache {
	if max <= 0 {
		max = 5000
	}
	return &ContentCache{items: make(map[string]*pageEntry), lru: list.New(), max: max}
}

// GetOrLoad returns the cached page for path or loads and caches it via loadFn.
func (c *ContentCache) GetOrLoad(path string, loadFn LoadPageFunc) (*content.Page, error) {
	c.mu.Lock() // write lock required because MoveToFront mutates the LRU list
	defer c.mu.Unlock()
	if e, ok := c.items[path]; ok {
		c.lru.MoveToFront(e.element)
		return e.page, nil
	}
	pg, mtime, err := loadFn(path)
	if err != nil {
		return nil, fmt.Errorf("content cache: load %s: %w", path, err)
	}
	c.putLocked(path, pg, mtime)
	return pg, nil
}

// Store unconditionally inserts or updates the cache entry for path.
func (c *ContentCache) Store(path string, pg *content.Page, mtime time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.items[path]; ok {
		c.lru.Remove(e.element)
		delete(c.items, path)
	}
	c.putLocked(path, pg, mtime)
}

func (c *ContentCache) putLocked(path string, pg *content.Page, mtime time.Time) {
	for c.lru.Len() >= c.max {
		oldest := c.lru.Back()
		if oldest == nil {
			break
		}
		delete(c.items, oldest.Value.(*pageEntry).key)
		c.lru.Remove(oldest)
	}
	e := &pageEntry{key: path, page: pg, mtime: mtime}
	e.element = c.lru.PushFront(e)
	c.items[path] = e
}

// Invalidate removes a single entry from the cache by path.
func (c *ContentCache) Invalidate(path string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.items[path]; ok {
		c.lru.Remove(e.element)
		delete(c.items, path)
	}
}

// InvalidateByPrefix removes all entries whose key starts with prefix.
func (c *ContentCache) InvalidateByPrefix(prefix string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, e := range c.items {
		if strings.HasPrefix(k, prefix) {
			c.lru.Remove(e.element)
			delete(c.items, k)
		}
	}
}

// Clear removes all entries from the cache.
func (c *ContentCache) Clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.items, c.lru = make(map[string]*pageEntry), list.New()
}

// Len returns the current number of cached entries.
func (c *ContentCache) Len() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.lru.Len()
}

// ContextCache caches per-page template contexts invalidated on page version changes.
type ContextCache struct {
	mu    sync.RWMutex
	items map[*content.Page]cachedContext
}

type cachedContext struct {
	ctx         *tmpl.Context
	pageVersion uint64
}

// NewContextCache creates a new ContextCache.
func NewContextCache() *ContextCache {
	return &ContextCache{items: make(map[*content.Page]cachedContext)}
}

// Get returns the cached template context for pg if its version matches, else nil.
func (c *ContextCache) Get(pg *content.Page) *tmpl.Context {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if e, ok := c.items[pg]; ok && e.pageVersion == pg.Version {
		return e.ctx
	}
	return nil
}

// Set stores a template context for pg associated with its current version.
func (c *ContextCache) Set(pg *content.Page, ctx *tmpl.Context) {
	c.mu.Lock()
	c.items[pg] = cachedContext{ctx: ctx, pageVersion: pg.Version}
	c.mu.Unlock()
}

// Invalidate removes the cache entry for pg, if any.
func (c *ContextCache) Invalidate(pg *content.Page) {
	c.mu.Lock()
	delete(c.items, pg)
	c.mu.Unlock()
}

// Clear removes all entries from the cache.
func (c *ContextCache) Clear() {
	c.mu.Lock()
	c.items = make(map[*content.Page]cachedContext)
	c.mu.Unlock()
}

// Len returns the number of cached entries.
func (c *ContextCache) Len() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.items)
}
