package build

import (
	"bytes"
	"container/list"
	"crypto/sha256"
	"encoding/gob"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/iannil/huan/internal/config"
)

const maxMarkdownDiskEntry = 64 << 20

type (
	MarkdownCache struct {
		mu                                sync.Mutex
		maxBytes, bytes                   int64
		entries                           map[markdownKey]*list.Element
		lru                               list.List
		hits, misses, evictions, diskHits uint64
		disk                              *markdownDisk
	}
	MarkdownCacheStats struct {
		Hits, Misses, Evictions, DiskHits uint64
		Entries                           int
		Bytes, MaxBytes                   int64
	}
	markdownKey   struct{ Raw, Expanded, Markup [sha256.Size]byte }
	markdownValue struct {
		HTML, Plain, Summary string
		WordCount            int
	}
	markdownEntry struct {
		key   markdownKey
		value markdownValue
	}
	markdownDisk struct {
		dir, namespace string
		maxBytes       int64
		approxBytes    atomic.Int64
		mu             sync.RWMutex
	}
	markdownDiskRec struct {
		ID    [sha256.Size]byte
		Value markdownValue
	}
)

func (v markdownValue) size() int64 { return 512 + int64(len(v.HTML)+len(v.Plain)+len(v.Summary)) }
func NewMarkdownCache(maxBytes int64) *MarkdownCache {
	return &MarkdownCache{maxBytes: max(maxBytes, 0)}
}
func (c *MarkdownCache) Clear()    { c.clear(false) }
func (c *MarkdownCache) ClearAll() { c.clear(true) }
func (c *MarkdownCache) Close() error {
	return nil
}

func (c *MarkdownCache) clear(includeDisk bool) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.entries, c.bytes = nil, 0
	c.lru.Init()
	if includeDisk && c.disk != nil {
		c.disk.clear()
	}
	c.mu.Unlock()
}

func (c *MarkdownCache) Stats() MarkdownCacheStats {
	if c == nil {
		return MarkdownCacheStats{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return MarkdownCacheStats{c.hits, c.misses, c.evictions, c.diskHits, len(c.entries), c.bytes, c.maxBytes}
}

func (c *MarkdownCache) get(key markdownKey) (markdownValue, bool) {
	if c == nil {
		return markdownValue{}, false
	}
	c.mu.Lock()
	if e := c.entries[key]; e != nil {
		c.hits++
		c.lru.MoveToFront(e)
		val := e.Value.(markdownEntry).value
		c.mu.Unlock()
		return val, true
	}
	c.mu.Unlock()
	if c.disk != nil {
		if val, ok := c.disk.load(key); ok {
			c.putMemoryValue(key, val, true)
			c.mu.Lock()
			c.hits++
			c.diskHits++
			c.mu.Unlock()
			return val, true
		}
	}
	c.mu.Lock()
	c.misses++
	c.mu.Unlock()
	return markdownValue{}, false
}

func (c *MarkdownCache) put(key markdownKey, value markdownValue) {
	if c == nil {
		return
	}
	if c.disk != nil {
		c.disk.store(key, value)
	}
	c.putMemoryValue(key, value, false)
}

func (c *MarkdownCache) putMemory(key markdownKey, value markdownValue) {
	c.putMemoryValue(key, value, false)
}

func (c *MarkdownCache) putMemoryValue(key markdownKey, value markdownValue, owned bool) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	size := value.size()
	if size > c.maxBytes {
		return
	}
	if e := c.entries[key]; e != nil {
		c.lru.MoveToFront(e)
		return
	}
	for c.bytes > c.maxBytes-size {
		e := c.lru.Back()
		entry := e.Value.(markdownEntry)
		delete(c.entries, entry.key)
		c.bytes -= entry.value.size()
		c.lru.Remove(e)
		c.evictions++
	}
	if !owned {
		value.HTML, value.Plain, value.Summary = strings.Clone(value.HTML), strings.Clone(value.Plain), strings.Clone(value.Summary)
	}
	if c.entries == nil {
		c.entries = map[markdownKey]*list.Element{}
	}
	c.entries[key] = c.lru.PushFront(markdownEntry{key, value})
	c.bytes += size
}

func markdownConfigDigest(cfg config.MarkupConfig) ([sha256.Size]byte, error) {
	data, err := json.Marshal(cfg)
	return sha256.Sum256(data), err
}

func NewPersistentMarkdownCache(memoryBytes int64, dir, namespace string, diskBytes int64) (*MarkdownCache, error) {
	c := NewMarkdownCache(memoryBytes)
	if diskBytes <= 0 {
		return c, nil
	}
	if dir == "" || namespace == "" {
		return nil, fmt.Errorf("markdown cache requires a directory and renderer namespace")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	c.disk = &markdownDisk{dir: dir, namespace: namespace, maxBytes: diskBytes}
	if err := c.PruneDisk(); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *MarkdownCache) PruneDisk() error {
	if c == nil || c.disk == nil {
		return nil
	}
	c.disk.mu.Lock()
	defer c.disk.mu.Unlock()
	return c.disk.pruneLocked(0)
}

func (d *markdownDisk) id(key markdownKey) (id [sha256.Size]byte) {
	h := sha256.New()
	_, _ = io.WriteString(h, d.namespace)
	_, _ = h.Write(key.Raw[:])
	_, _ = h.Write(key.Expanded[:])
	_, _ = h.Write(key.Markup[:])
	h.Sum(id[:0])
	return id
}

func (d *markdownDisk) path(id [sha256.Size]byte) string {
	return filepath.Join(d.dir, hex.EncodeToString(id[:])+".mdcache")
}
func (d *markdownDisk) limit() int64 { return min(d.maxBytes, maxMarkdownDiskEntry) }

func (d *markdownDisk) load(key markdownKey) (markdownValue, bool) {
	id := d.id(key)
	info, err := os.Stat(d.path(id))
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > d.limit() {
		return markdownValue{}, false
	}
	data, err := os.ReadFile(d.path(id))
	if err != nil || int64(len(data)) > d.limit() {
		return markdownValue{}, false
	}
	var rec markdownDiskRec
	if err := gob.NewDecoder(bytes.NewReader(data)).Decode(&rec); err != nil || rec.ID != id || rec.Value.WordCount < 0 {
		return markdownValue{}, false
	}
	return rec.Value, true
}

func (d *markdownDisk) store(key markdownKey, value markdownValue) {
	if value.WordCount < 0 {
		return
	}
	id := d.id(key)
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(markdownDiskRec{ID: id, Value: value}); err != nil || int64(buf.Len()) > d.limit() {
		return
	}
	n := int64(buf.Len())
	writeAtomic := func() bool {
		f, err := os.CreateTemp(d.dir, ".markdown-*")
		if err != nil {
			return false
		}
		tmp := f.Name()
		if _, err = f.Write(buf.Bytes()); err == nil && f.Close() == nil && os.Rename(tmp, d.path(id)) == nil {
			return true
		}
		_ = f.Close()
		_ = os.Remove(tmp)
		return false
	}
	d.mu.RLock()
	if d.approxBytes.Add(n) <= d.maxBytes {
		ok := writeAtomic()
		d.mu.RUnlock()
		if !ok {
			d.approxBytes.Add(-n)
		}
		return
	}
	d.approxBytes.Add(-n)
	d.mu.RUnlock()

	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.pruneLocked(n); err != nil {
		return
	}
	if !writeAtomic() {
		d.approxBytes.Add(-n)
	}
}

func (d *markdownDisk) pruneLocked(incoming int64) error {
	entries, err := os.ReadDir(d.dir)
	if err != nil {
		return err
	}
	type item struct {
		name  string
		size  int64
		mtime int64
	}
	var items []item
	var total int64
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".mdcache") {
			continue
		}
		if info, err := e.Info(); err == nil && info.Mode().IsRegular() {
			items = append(items, item{e.Name(), info.Size(), info.ModTime().UnixNano()})
			total += info.Size()
		}
	}
	if total+incoming <= d.maxBytes {
		d.approxBytes.Store(total + incoming)
		return nil
	}
	target := min(d.maxBytes-incoming, d.maxBytes*3/4)
	sort.Slice(items, func(i, j int) bool { return items[i].mtime < items[j].mtime })
	for _, it := range items {
		if total <= target {
			break
		}
		if err := os.Remove(filepath.Join(d.dir, it.name)); err != nil && !os.IsNotExist(err) {
			return err
		}
		total -= it.size
	}
	d.approxBytes.Store(total + incoming)
	return nil
}

func (d *markdownDisk) clear() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if entries, err := os.ReadDir(d.dir); err == nil {
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".mdcache") {
				_ = os.Remove(filepath.Join(d.dir, e.Name()))
			}
		}
	}
	d.approxBytes.Store(0)
}
