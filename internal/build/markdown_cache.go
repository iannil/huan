package build

import (
	"bytes"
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

	"github.com/iannil/huan/internal/config"
)

const (
	markdownDiskMagic    = "HUANMD01"
	maxMarkdownDiskEntry = 64 << 20
)

// MarkdownCache stores immutable rendering results across builds with bounded LRU eviction.
type MarkdownCache struct {
	mu                                sync.Mutex
	maxBytes, bytes                   int64
	entries                           map[markdownKey]*list.Element
	lru                               list.List
	hits, misses, evictions, diskHits uint64
	disk                              *markdownDisk
}

// MarkdownCacheStats is a point-in-time snapshot of MarkdownCache usage and counters.
type MarkdownCacheStats struct {
	Hits, Misses, Evictions, DiskHits uint64
	Entries                           int
	Bytes, MaxBytes                   int64
}

type markdownKey struct{ Raw, Expanded, Markup [sha256.Size]byte }

type markdownValue struct {
	HTML, Plain, Summary string
	WordCount            int
}

type markdownEntry struct {
	key   markdownKey
	value markdownValue
}

func (v markdownValue) size() int64 {
	return 512 + int64(len(v.HTML)+len(v.Plain)+len(v.Summary))
}

// NewMarkdownCache creates a bounded LRU cache (<=0 disables storage).
func NewMarkdownCache(maxBytes int64) *MarkdownCache {
	return &MarkdownCache{maxBytes: max(maxBytes, 0)}
}

// Clear discards in-memory entries while retaining cumulative counters and any disk tier.
func (c *MarkdownCache) Clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.entries, c.bytes = nil, 0
	c.lru.Init()
	c.mu.Unlock()
}

// ClearAll discards both in-memory entries and persisted disk records.
func (c *MarkdownCache) ClearAll() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries, c.bytes = nil, 0
	c.lru.Init()
	if c.disk != nil {
		c.disk.clear()
	}
}

// Stats returns the current budget usage and lifetime counters.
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

// --- persistent disk tier ---

type markdownDisk struct {
	dir, namespace           string
	maxBytes, used, reserved int64
	mu                       sync.Mutex
	lease                    *os.File
	records                  map[string]*list.Element
	oldest                   list.List
	inflight                 map[string]bool
}

type markdownDiskRecord struct {
	name string
	cost int64
}

func markdownDiskCost(size int64) int64 { return max(size, 512) }

// NewPersistentMarkdownCache adds an optional best-effort disk tier with advisory writer leasing.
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
	d := &markdownDisk{dir: dir, namespace: namespace, maxBytes: diskBytes, records: map[string]*list.Element{}, inflight: map[string]bool{}}
	d.lease, _ = acquireMarkdownLease(dir)
	if d.lease != nil {
		if err := d.initialize(); err != nil {
			_ = d.lease.Close()
			return nil, err
		}
	}
	c.disk = d
	return c, nil
}

// Close releases the optional disk writer lease (idempotent and nil-safe).
func (c *MarkdownCache) Close() error {
	if c == nil || c.disk == nil {
		return nil
	}
	d := c.disk
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.lease == nil {
		return nil
	}
	err := d.lease.Close()
	d.lease = nil
	return err
}

// PruneDisk enforces the writer's disk budget without rescanning disk.
func (c *MarkdownCache) PruneDisk() error {
	if c == nil || c.disk == nil {
		return nil
	}
	d := c.disk
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.lease == nil {
		return nil
	}
	return d.makeRoom(0)
}

func (d *markdownDisk) initialize() error {
	entries, err := os.ReadDir(d.dir)
	if err != nil {
		return err
	}
	type existing struct {
		name string
		info os.FileInfo
	}
	var records []existing
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if strings.HasPrefix(name, ".markdown-") {
			if err := os.Remove(filepath.Join(d.dir, name)); err != nil && !os.IsNotExist(err) {
				return err
			}
			continue
		}
		stem, ok := strings.CutSuffix(name, ".mdcache")
		if !ok || len(stem) != 64 {
			continue
		}
		if _, err := hex.DecodeString(stem); err != nil {
			continue
		}
		info, err := entry.Info()
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			records = append(records, existing{name, info})
		}
	}
	sort.Slice(records, func(i, j int) bool { return records[i].info.ModTime().Before(records[j].info.ModTime()) })
	var total int64
	for _, r := range records {
		total += markdownDiskCost(r.info.Size())
	}
	for total > d.maxBytes {
		r := records[0]
		if err := os.Remove(filepath.Join(d.dir, r.name)); err != nil && !os.IsNotExist(err) {
			return err
		}
		total -= markdownDiskCost(r.info.Size())
		records = records[1:]
	}
	for _, r := range records {
		d.addRecord(r.name, markdownDiskCost(r.info.Size()))
	}
	return nil
}

func (d *markdownDisk) addRecord(name string, cost int64) {
	d.records[name] = d.oldest.PushBack(markdownDiskRecord{name, cost})
	d.used += cost
}

func (d *markdownDisk) removeRecord(e *list.Element) error {
	r := e.Value.(markdownDiskRecord)
	if err := os.Remove(filepath.Join(d.dir, r.name)); err != nil && !os.IsNotExist(err) {
		return err
	}
	d.used -= r.cost
	delete(d.records, r.name)
	d.oldest.Remove(e)
	return nil
}

func (d *markdownDisk) makeRoom(cost int64) error {
	for d.used+d.reserved > d.maxBytes-cost {
		e := d.oldest.Front()
		if e == nil {
			return fmt.Errorf("markdown disk cache capacity reserved by active writes")
		}
		if err := d.removeRecord(e); err != nil {
			return err
		}
	}
	return nil
}

func (d *markdownDisk) reserve(name string, cost int64) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.lease == nil || d.inflight[name] || cost > d.maxBytes {
		return false
	}
	if e := d.records[name]; e != nil {
		if err := d.removeRecord(e); err != nil {
			return false
		}
	}
	if err := d.makeRoom(cost); err != nil {
		return false
	}
	d.inflight[name] = true
	d.reserved += cost
	return true
}

func (d *markdownDisk) finish(name, retained string, cost int64) {
	d.mu.Lock()
	delete(d.inflight, name)
	d.reserved -= cost
	if retained != "" {
		d.addRecord(retained, cost)
	}
	d.mu.Unlock()
}

func (d *markdownDisk) id(key markdownKey) [32]byte {
	h := sha256.New()
	_, _ = io.WriteString(h, d.namespace)
	_, _ = h.Write(key.Raw[:])
	_, _ = h.Write(key.Expanded[:])
	_, _ = h.Write(key.Markup[:])
	var id [32]byte
	copy(id[:], h.Sum(nil))
	return id
}

func (d *markdownDisk) path(id [32]byte) string {
	return filepath.Join(d.dir, hex.EncodeToString(id[:])+".mdcache")
}

func (d *markdownDisk) limit() int64 { return min(d.maxBytes, maxMarkdownDiskEntry) }

func (d *markdownDisk) load(key markdownKey) (markdownValue, bool) {
	id := d.id(key)
	f, err := os.Open(d.path(id))
	if err != nil {
		return markdownValue{}, false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() < 72 || info.Size() > d.limit() {
		return markdownValue{}, false
	}
	data, ok := readSizedMarkdownRecord(f, info.Size())
	if !ok || string(data[:8]) != markdownDiskMagic || !bytes.Equal(data[8:40], id[:]) {
		return markdownValue{}, false
	}
	sum := sha256.Sum256(data[72:])
	if !bytes.Equal(data[40:72], sum[:]) || len(data[72:]) < 8 {
		return markdownValue{}, false
	}
	payload := data[72:]
	words := binary.LittleEndian.Uint64(payload[:8])
	payload = payload[8:]
	if words > uint64(^uint(0)>>1) {
		return markdownValue{}, false
	}
	value := markdownValue{WordCount: int(words)}
	for _, field := range []*string{&value.HTML, &value.Plain, &value.Summary} {
		if len(payload) < 8 {
			return markdownValue{}, false
		}
		n := binary.LittleEndian.Uint64(payload[:8])
		payload = payload[8:]
		if n > uint64(len(payload)) {
			return markdownValue{}, false
		}
		*field, payload = string(payload[:int(n)]), payload[int(n):]
	}
	return value, len(payload) == 0
}

func readSizedMarkdownRecord(r io.Reader, size int64) ([]byte, bool) {
	if size < 0 || size > maxMarkdownDiskEntry {
		return nil, false
	}
	data := make([]byte, int(size)+1)
	n, err := io.ReadFull(r, data)
	if int64(n) != size || (err != io.EOF && err != io.ErrUnexpectedEOF) {
		return nil, false
	}
	return data[:n], true
}

func (d *markdownDisk) store(key markdownKey, value markdownValue) {
	size := int64(104 + len(value.HTML) + len(value.Plain) + len(value.Summary))
	if size > d.limit() || value.WordCount < 0 {
		return
	}
	id := d.id(key)
	name, cost := hex.EncodeToString(id[:])+".mdcache", markdownDiskCost(size)
	if !d.reserve(name, cost) {
		return
	}
	retained := ""
	defer func() { d.finish(name, retained, cost) }()
	record := make([]byte, 0, int(size))
	record = append(record, markdownDiskMagic...)
	record = append(record, id[:]...)
	record = append(record, make([]byte, sha256.Size)...)
	record = binary.LittleEndian.AppendUint64(record, uint64(value.WordCount))
	for _, s := range []string{value.HTML, value.Plain, value.Summary} {
		record = binary.LittleEndian.AppendUint64(record, uint64(len(s)))
		record = append(record, s...)
	}
	sum := sha256.Sum256(record[72:])
	copy(record[40:72], sum[:])
	f, err := os.CreateTemp(d.dir, ".markdown-*")
	if err != nil {
		return
	}
	tmp := f.Name()
	defer func() {
		if retained != name {
			if err := os.Remove(tmp); err != nil && !os.IsNotExist(err) {
				retained = filepath.Base(tmp)
			}
		}
	}()
	if _, err = f.Write(record); err != nil {
		_ = f.Close()
		return
	}
	if err = f.Close(); err != nil {
		return
	}
	if err := os.Rename(tmp, d.path(id)); err == nil {
		retained = name
	}
}

func (d *markdownDisk) clear() {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if entries, err := os.ReadDir(d.dir); err == nil {
		for _, entry := range entries {
			if strings.HasSuffix(entry.Name(), ".mdcache") {
				_ = os.Remove(filepath.Join(d.dir, entry.Name()))
			}
		}
	}
	d.records, d.used = map[string]*list.Element{}, 0
	d.oldest.Init()
}
