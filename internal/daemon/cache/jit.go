package cache

import (
	"container/list"
	"strings"
	"sync"
	"time"
)

type (
	JITEntry struct {
		Path, ContentType string
		HTML              []byte
		Size              int64
		RenderedAt        time.Time
		TTL               time.Duration
	}
	JITCache struct {
		mu         sync.RWMutex
		entries    map[string]*list.Element
		ll         *list.List
		maxSize    int
		defaultTTL time.Duration
	}
	jitCacheItem struct {
		key   string
		entry *JITEntry
	}
)

func NewJITCache(maxSize int, defaultTTL time.Duration) *JITCache {
	if maxSize <= 0 {
		maxSize = 1000
	}
	if defaultTTL <= 0 {
		defaultTTL = 5 * time.Minute
	}
	return &JITCache{entries: make(map[string]*list.Element), ll: list.New(), maxSize: maxSize, defaultTTL: defaultTTL}
}
func normKey(p string) string {
	if p == "" {
		return "/"
	}
	return strings.TrimSuffix(p, "/") + "/"
}
func (c *JITCache) Get(path string) *JITEntry {
	path = normKey(path)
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
func (c *JITCache) Set(path string, entry *JITEntry) {
	path = normKey(path)
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry.TTL == 0 {
		entry.TTL = c.defaultTTL
	}
	entry.Size, entry.RenderedAt = int64(len(entry.HTML)), time.Now()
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
	c.entries[path] = c.ll.PushFront(&jitCacheItem{path, entry})
}
func (c *JITCache) Remove(path string) {
	path = normKey(path)
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[path]; ok {
		c.removeElement(elem)
	}
}
func (c *JITCache) Clear() {
	c.mu.Lock()
	c.entries, c.ll = make(map[string]*list.Element), list.New()
	c.mu.Unlock()
}
func (c *JITCache) Len() int { c.mu.RLock(); defer c.mu.RUnlock(); return c.ll.Len() }
func (c *JITCache) removeElement(elem *list.Element) {
	delete(c.entries, elem.Value.(*jitCacheItem).key)
	c.ll.Remove(elem)
}
