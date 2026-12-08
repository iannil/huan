package cache

import (
	"container/list"
	"sync"
	"time"
)

// JITEntry holds a single JIT-rendered page.
type JITEntry struct {
	Path        string
	HTML        []byte
	Size        int64
	ContentType string
	RenderedAt  time.Time
	TTL         time.Duration
}

// JITCache provides thread-safe LRU + TTL caching for JIT-rendered pages.
type JITCache struct {
	mu         sync.RWMutex
	entries    map[string]*list.Element
	ll         *list.List
	maxSize    int
	defaultTTL time.Duration
}

type jitCacheItem struct {
	key   string
	entry *JITEntry
}

// NewJITCache creates a JITCache with the given max entry count and default TTL.
func NewJITCache(maxSize int, defaultTTL time.Duration) *JITCache {
	if maxSize <= 0 {
		maxSize = 1000
	}
	if defaultTTL <= 0 {
		defaultTTL = 5 * time.Minute
	}
	return &JITCache{
		entries:    make(map[string]*list.Element),
		ll:         list.New(),
		maxSize:    maxSize,
		defaultTTL: defaultTTL,
	}
}

// Get retrieves a cached entry, returning nil if missing or expired.
func (c *JITCache) Get(path string) *JITEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.entries[path]
	if !ok {
		return nil
	}
	item := elem.Value.(*jitCacheItem)
	if time.Since(item.entry.RenderedAt) > item.entry.TTL {
		c.removeElement(elem)
		return nil
	}
	c.ll.MoveToFront(elem)
	return item.entry
}

// Set adds or updates a cached entry, evicting the oldest if full.
func (c *JITCache) Set(path string, entry *JITEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry.TTL == 0 {
		entry.TTL = c.defaultTTL
	}
	entry.Size = int64(len(entry.HTML))
	entry.RenderedAt = time.Now()
	if elem, ok := c.entries[path]; ok {
		elem.Value.(*jitCacheItem).entry = entry
		c.ll.MoveToFront(elem)
		return
	}
	if c.ll.Len() >= c.maxSize {
		if back := c.ll.Back(); back != nil {
			c.removeElement(back)
		}
	}
	c.entries[path] = c.ll.PushFront(&jitCacheItem{key: path, entry: entry})
}

// Remove deletes a cached entry.
func (c *JITCache) Remove(path string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[path]; ok {
		c.removeElement(elem)
	}
}

// Clear removes all cached entries.
func (c *JITCache) Clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = make(map[string]*list.Element)
	c.ll = list.New()
}

// Len returns the number of cached entries.
func (c *JITCache) Len() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.ll.Len()
}

func (c *JITCache) removeElement(elem *list.Element) {
	delete(c.entries, elem.Value.(*jitCacheItem).key)
	c.ll.Remove(elem)
}

// RenderCache wraps the JIT render cache and cache root directory.
type RenderCache struct {
	JIT  *JITCache
	Root string
}

// NewRenderCache creates a RenderCache.
func NewRenderCache(root string, jitMaxSize int, jitTTL time.Duration) *RenderCache {
	return &RenderCache{JIT: NewJITCache(jitMaxSize, jitTTL), Root: root}
}
