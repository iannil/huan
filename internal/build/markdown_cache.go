package build

import (
	"container/list"
	"crypto/sha256"
	"encoding/binary"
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

const (
	maxMarkdownDiskEntry = 64 << 20
	markdownDiskMagic    = "HMC1"
	markdownPackMagic    = "HMP1"
	markdownDiskHdrBytes = 4 + sha256.Size + 16
)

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
		known          sync.Map
		writeSem       chan struct{}
		packed         bool
		dirty          atomic.Bool
	}
)

func (v markdownValue) size() int64 { return 512 + int64(len(v.HTML)+len(v.Plain)+len(v.Summary)) }
func NewMarkdownCache(maxBytes int64) *MarkdownCache {
	return &MarkdownCache{maxBytes: max(maxBytes, 0)}
}
func (c *MarkdownCache) Clear()    { c.clear(false) }
func (c *MarkdownCache) ClearAll() { c.clear(true) }
func (c *MarkdownCache) Close() error {
	if c == nil || c.disk == nil || !c.disk.packed || !c.disk.dirty.Load() {
		return nil
	}
	return c.flushPack()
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
		if c.disk.packed {
			c.disk.dirty.Store(true)
		} else {
			c.disk.store(key, value)
		}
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
	c.disk = &markdownDisk{dir: dir, namespace: namespace, maxBytes: diskBytes, writeSem: make(chan struct{}, 4)}
	if err := c.PruneDisk(); err != nil {
		return nil, err
	}
	return c, nil
}

// NewPackedMarkdownCache opens a single-file binary pack disk cache for CLI
// builds: 1 read on startup, 0 syscalls during markdown rendering, and 1 atomic
// write on Close() if new entries were added.
func NewPackedMarkdownCache(memoryBytes int64, dir, namespace string, diskBytes int64) (*MarkdownCache, error) {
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
	c.disk = &markdownDisk{dir: dir, namespace: namespace, maxBytes: diskBytes, packed: true}
	c.loadPack()
	return c, nil
}

func (d *markdownDisk) packPath() string {
	ns := sha256.Sum256([]byte(d.namespace))
	return filepath.Join(d.dir, "pack-"+hex.EncodeToString(ns[:8])+".mdpack")
}

func (c *MarkdownCache) loadPack() {
	data, err := os.ReadFile(c.disk.packPath())
	if err != nil || len(data) < 8 || string(data[0:4]) != markdownPackMagic {
		return
	}
	count := int(binary.LittleEndian.Uint32(data[4:8]))
	off := 8
	for range count {
		if off+sha256.Size*3+16 > len(data) {
			return
		}
		var k markdownKey
		copy(k.Raw[:], data[off:off+32])
		copy(k.Expanded[:], data[off+32:off+64])
		copy(k.Markup[:], data[off+64:off+96])
		off += 96
		wc := int(int32(binary.LittleEndian.Uint32(data[off : off+4])))
		hLen := int(binary.LittleEndian.Uint32(data[off+4 : off+8]))
		pLen := int(binary.LittleEndian.Uint32(data[off+8 : off+12]))
		sLen := int(binary.LittleEndian.Uint32(data[off+12 : off+16]))
		off += 16
		if wc < 0 || hLen < 0 || pLen < 0 || sLen < 0 || off+hLen+pLen+sLen > len(data) {
			return
		}
		v := markdownValue{
			HTML:      string(data[off : off+hLen]),
			Plain:     string(data[off+hLen : off+hLen+pLen]),
			Summary:   string(data[off+hLen+pLen : off+hLen+pLen+sLen]),
			WordCount: wc,
		}
		off += hLen + pLen + sLen
		c.putMemoryValue(k, v, true)
	}
}

func (c *MarkdownCache) flushPack() error {
	c.mu.Lock()
	items := make([]markdownEntry, 0, len(c.entries))
	var totalBytes int64 = 8
	for e := c.lru.Front(); e != nil; e = e.Next() {
		ent := e.Value.(markdownEntry)
		recLen := int64(96 + 16 + len(ent.value.HTML) + len(ent.value.Plain) + len(ent.value.Summary))
		if totalBytes+recLen > c.disk.maxBytes {
			break
		}
		totalBytes += recLen
		items = append(items, ent)
	}
	c.mu.Unlock()
	buf := make([]byte, 0, totalBytes)
	buf = append(buf, markdownPackMagic...)
	buf = binary.LittleEndian.AppendUint32(buf, uint32(len(items)))
	for _, ent := range items {
		buf = append(buf, ent.key.Raw[:]...)
		buf = append(buf, ent.key.Expanded[:]...)
		buf = append(buf, ent.key.Markup[:]...)
		buf = binary.LittleEndian.AppendUint32(buf, uint32(ent.value.WordCount))
		buf = binary.LittleEndian.AppendUint32(buf, uint32(len(ent.value.HTML)))
		buf = binary.LittleEndian.AppendUint32(buf, uint32(len(ent.value.Plain)))
		buf = binary.LittleEndian.AppendUint32(buf, uint32(len(ent.value.Summary)))
		buf = append(buf, ent.value.HTML...)
		buf = append(buf, ent.value.Plain...)
		buf = append(buf, ent.value.Summary...)
	}
	f, err := os.CreateTemp(c.disk.dir, ".mdpack-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if _, err = f.Write(buf); err == nil && f.Close() == nil && os.Rename(tmp, c.disk.packPath()) == nil {
		c.disk.dirty.Store(false)
		return nil
	}
	_ = f.Close()
	_ = os.Remove(tmp)
	return err
}

func (c *MarkdownCache) PruneDisk() error {
	if c == nil || c.disk == nil || c.disk.packed {
		return nil
	}
	c.disk.mu.Lock()
	defer c.disk.mu.Unlock()
	return c.disk.pruneLocked(0)
}

func (c *MarkdownCache) PruneDiskIfNeeded() error {
	if c == nil || c.disk == nil || c.disk.packed || c.disk.approxBytes.Load() <= c.disk.maxBytes {
		return nil
	}
	return c.PruneDisk()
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

func encodeMarkdownDiskRec(id [sha256.Size]byte, v markdownValue) []byte {
	n := markdownDiskHdrBytes + len(v.HTML) + len(v.Plain) + len(v.Summary)
	b := make([]byte, n)
	copy(b[0:4], markdownDiskMagic)
	copy(b[4:36], id[:])
	binary.LittleEndian.PutUint32(b[36:40], uint32(v.WordCount))
	binary.LittleEndian.PutUint32(b[40:44], uint32(len(v.HTML)))
	binary.LittleEndian.PutUint32(b[44:48], uint32(len(v.Plain)))
	binary.LittleEndian.PutUint32(b[48:52], uint32(len(v.Summary)))
	off := markdownDiskHdrBytes
	off += copy(b[off:], v.HTML)
	off += copy(b[off:], v.Plain)
	copy(b[off:], v.Summary)
	return b
}

func decodeMarkdownDiskRec(data []byte, wantID [sha256.Size]byte) (markdownValue, bool) {
	if len(data) < markdownDiskHdrBytes || string(data[0:4]) != markdownDiskMagic {
		return markdownValue{}, false
	}
	var gotID [sha256.Size]byte
	copy(gotID[:], data[4:36])
	if gotID != wantID {
		return markdownValue{}, false
	}
	wc := int(int32(binary.LittleEndian.Uint32(data[36:40])))
	hLen := int(binary.LittleEndian.Uint32(data[40:44]))
	pLen := int(binary.LittleEndian.Uint32(data[44:48]))
	sLen := int(binary.LittleEndian.Uint32(data[48:52]))
	if wc < 0 || hLen < 0 || pLen < 0 || sLen < 0 || markdownDiskHdrBytes+hLen+pLen+sLen != len(data) {
		return markdownValue{}, false
	}
	off := markdownDiskHdrBytes
	html := string(data[off : off+hLen])
	off += hLen
	plain := string(data[off : off+pLen])
	off += pLen
	summary := string(data[off : off+sLen])
	return markdownValue{HTML: html, Plain: plain, Summary: summary, WordCount: wc}, true
}

func (d *markdownDisk) load(key markdownKey) (markdownValue, bool) {
	if d.packed {
		return markdownValue{}, false
	}
	id := d.id(key)
	if _, known := d.known.Load(id); !known {
		return markdownValue{}, false
	}
	data, err := os.ReadFile(d.path(id))
	if err != nil || int64(len(data)) > d.limit() {
		return markdownValue{}, false
	}
	return decodeMarkdownDiskRec(data, id)
}

func (d *markdownDisk) store(key markdownKey, value markdownValue) {
	if value.WordCount < 0 {
		return
	}
	id := d.id(key)
	encoded := encodeMarkdownDiskRec(id, value)
	n := int64(len(encoded))
	if n > d.limit() {
		return
	}
	writeAtomic := func() bool {
		if d.writeSem != nil {
			d.writeSem <- struct{}{}
			defer func() { <-d.writeSem }()
		}
		f, err := os.CreateTemp(d.dir, ".markdown-*")
		if err != nil {
			return false
		}
		tmp := f.Name()
		if _, err = f.Write(encoded); err == nil && f.Close() == nil && os.Rename(tmp, d.path(id)) == nil {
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
			return
		}
		d.known.Store(id, struct{}{})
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
		return
	}
	d.known.Store(id, struct{}{})
}

func (d *markdownDisk) pruneLocked(incoming int64) error {
	entries, err := os.ReadDir(d.dir)
	if err != nil {
		return err
	}
	type item struct {
		name  string
		id    [sha256.Size]byte
		hasID bool
		size  int64
		mtime int64
	}
	var items []item
	var total int64
	d.known.Clear()
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".mdcache") {
			continue
		}
		if info, err := e.Info(); err == nil && info.Mode().IsRegular() {
			var id [sha256.Size]byte
			var hasID bool
			if stem := strings.TrimSuffix(e.Name(), ".mdcache"); len(stem) == sha256.Size*2 {
				if raw, derr := hex.DecodeString(stem); derr == nil && len(raw) == sha256.Size {
					copy(id[:], raw)
					d.known.Store(id, struct{}{})
					hasID = true
				}
			}
			items = append(items, item{e.Name(), id, hasID, info.Size(), info.ModTime().UnixNano()})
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
		if it.hasID {
			d.known.Delete(it.id)
		}
		total -= it.size
	}
	d.approxBytes.Store(total + incoming)
	return nil
}

func (d *markdownDisk) clear() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.packed {
		_ = os.Remove(d.packPath())
		d.dirty.Store(false)
		return
	}
	if entries, err := os.ReadDir(d.dir); err == nil {
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".mdcache") {
				_ = os.Remove(filepath.Join(d.dir, e.Name()))
			}
		}
	}
	d.known.Clear()
	d.approxBytes.Store(0)
}
