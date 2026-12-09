package output

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unsafe"
)

const (
	inPlaceIndexMagic  = "HUANOI01"
	inPlaceRacyWindow  = 2_000_000_000 // 2 seconds
)

// InPlaceEntry records the size, mtime, and 128-bit content hash of one output file.
type InPlaceEntry struct {
	Size  int64
	ModNS int64
	Hash  [16]byte
}

// InPlaceIndex holds the output manifest from the previous build for in-place
// skip-unchanged full builds.
type InPlaceIndex struct {
	BuildStartNS int64
	Entries      map[string]InPlaceEntry
}

func hash128Bytes(b []byte) (out [16]byte) {
	sum := sha256.Sum256(b)
	copy(out[:], sum[:16])
	return out
}

func hash128String(s string) (out [16]byte) {
	if len(s) == 0 {
		return hash128Bytes(nil)
	}
	return hash128Bytes(unsafe.Slice(unsafe.StringData(s), len(s)))
}

// ReadInPlaceIndex loads a compact HUANOI01 binary index from path.
func ReadInPlaceIndex(path string) (*InPlaceIndex, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(data) < 20 || string(data[0:8]) != inPlaceIndexMagic {
		return nil, fmt.Errorf("invalid outindex header")
	}
	buildStart := int64(binary.LittleEndian.Uint64(data[8:16]))
	count := int(binary.LittleEndian.Uint32(data[16:20]))
	entries := make(map[string]InPlaceEntry, count)
	off := 20
	for range count {
		if off+2+32 > len(data) {
			return nil, fmt.Errorf("truncated outindex")
		}
		kLen := int(binary.LittleEndian.Uint16(data[off : off+2]))
		off += 2
		if off+kLen+32 > len(data) {
			return nil, fmt.Errorf("truncated outindex entry")
		}
		rel := string(data[off : off+kLen])
		off += kLen
		sz := int64(binary.LittleEndian.Uint64(data[off : off+8]))
		mod := int64(binary.LittleEndian.Uint64(data[off+8 : off+16]))
		var h [16]byte
		copy(h[:], data[off+16:off+32])
		off += 32
		entries[rel] = InPlaceEntry{Size: sz, ModNS: mod, Hash: h}
	}
	return &InPlaceIndex{BuildStartNS: buildStart, Entries: entries}, nil
}

// WriteInPlaceIndex atomically writes idx in compact HUANOI01 binary format.
func WriteInPlaceIndex(path string, idx *InPlaceIndex) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	buf := make([]byte, 0, 20+len(idx.Entries)*64)
	buf = append(buf, inPlaceIndexMagic...)
	buf = binary.LittleEndian.AppendUint64(buf, uint64(idx.BuildStartNS))
	buf = binary.LittleEndian.AppendUint32(buf, uint32(len(idx.Entries)))
	for rel, e := range idx.Entries {
		if len(rel) > 65535 {
			continue
		}
		buf = binary.LittleEndian.AppendUint16(buf, uint16(len(rel)))
		buf = append(buf, rel...)
		buf = binary.LittleEndian.AppendUint64(buf, uint64(e.Size))
		buf = binary.LittleEndian.AppendUint64(buf, uint64(e.ModNS))
		buf = append(buf, e.Hash[:]...)
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".outindex-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if _, err = f.Write(buf); err == nil {
		if err = f.Close(); err == nil {
			if err = os.Rename(tmp, path); err == nil {
				return nil
			}
		}
	}
	_ = f.Close()
	_ = os.Remove(tmp)
	return err
}

type inPlaceState struct {
	prev         *InPlaceIndex
	prefix       string // e.g. "" for default lang, "en/" for non-default
	skipAllowed  bool
	neverSkipExt map[string]bool
	seen         sync.Map // rel -> struct{}
	mu           sync.Mutex
	cur          map[string]InPlaceEntry
}

// EnableInPlaceIndex configures the Writer to record output hashes and (when
// skipAllowed && prev != nil) skip writing files whose bytes and on-disk stat
// already match prev.
func (w *Writer) EnableInPlaceIndex(prev *InPlaceIndex, prefix string, skipAllowed bool, neverSkipExt map[string]bool) {
	if prefix != "" && !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	w.inPlace = &inPlaceState{
		prev:         prev,
		prefix:       prefix,
		skipAllowed:  skipAllowed && prev != nil,
		neverSkipExt: neverSkipExt,
		cur:          make(map[string]InPlaceEntry, 2048),
	}
}

// CollectInPlaceEntries returns the recorded output entries for this Writer.
func (w *Writer) CollectInPlaceEntries() map[string]InPlaceEntry {
	if w.inPlace == nil {
		return nil
	}
	w.inPlace.mu.Lock()
	defer w.inPlace.mu.Unlock()
	out := make(map[string]InPlaceEntry, len(w.inPlace.cur))
	for k, v := range w.inPlace.cur {
		out[k] = v
	}
	return out
}

func (w *Writer) inPlaceKey(relPath string) string {
	rel := filepath.ToSlash(strings.TrimPrefix(relPath, "/"))
	if w.inPlace.prefix != "" {
		return w.inPlace.prefix + rel
	}
	return rel
}

func (w *Writer) trySkipInPlace(relPath, fullPath string, size int64, hash [16]byte) bool {
	ip := w.inPlace
	if ip == nil {
		return false
	}
	key := w.inPlaceKey(relPath)
	// Same path written twice in one build: never skip the second write.
	_, alreadySeen := ip.seen.LoadOrStore(key, struct{}{})
	if alreadySeen || !ip.skipAllowed || ip.prev == nil {
		return false
	}
	if ip.neverSkipExt[strings.ToLower(filepath.Ext(relPath))] {
		return false
	}
	prev, ok := ip.prev.Entries[key]
	if !ok || prev.Size != size || prev.Hash != hash {
		return false
	}
	// On coarse 1-second mtime filesystems, guard against same-second external edits.
	if prev.ModNS == 0 || (prev.ModNS%1_000_000_000 == 0 && prev.ModNS >= ip.prev.BuildStartNS-inPlaceRacyWindow) {
		return false
	}
	fi, err := os.Lstat(fullPath)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() != prev.Size || fi.ModTime().UnixNano() != prev.ModNS {
		return false
	}
	ip.mu.Lock()
	ip.cur[key] = prev
	ip.mu.Unlock()
	w.written.Add(1)
	w.bytes.Add(size)
	return true
}

func (w *Writer) recordInPlaceWritten(relPath, fullPath string, size int64, hash [16]byte) {
	ip := w.inPlace
	if ip == nil {
		return
	}
	var modNS int64
	if fi, err := os.Lstat(fullPath); err == nil {
		modNS = fi.ModTime().UnixNano()
	} else {
		modNS = time.Now().UnixNano()
	}
	key := w.inPlaceKey(relPath)
	ip.mu.Lock()
	ip.cur[key] = InPlaceEntry{Size: size, ModNS: modNS, Hash: hash}
	ip.mu.Unlock()
}

// RemoveStaleInPlace removes files present in prev that are not in cur,
// protecting macOS case-insensitive aliases via os.SameFile.
func RemoveStaleInPlace(root string, prev, cur map[string]InPlaceEntry) error {
	if len(prev) == 0 {
		return nil
	}
	lowerCur := make(map[string]string, len(cur))
	for k := range cur {
		lowerCur[strings.ToLower(k)] = k
	}
	var dirs []string
	for rel := range prev {
		if _, ok := cur[rel]; ok {
			continue
		}
		full := filepath.Join(root, filepath.FromSlash(rel))
		// Guard case-insensitive alias (e.g. Post.html -> post.html on APFS).
		if newKey, alias := lowerCur[strings.ToLower(rel)]; alias {
			newFull := filepath.Join(root, filepath.FromSlash(newKey))
			if fi1, e1 := os.Lstat(full); e1 == nil {
				if fi2, e2 := os.Lstat(newFull); e2 == nil && os.SameFile(fi1, fi2) {
					continue
				}
			}
		}
		if err := os.Remove(full); err != nil && !os.IsNotExist(err) {
			return err
		}
		dirs = append(dirs, filepath.Dir(full))
	}
	// Best-effort prune empty parent directories.
	absRoot, _ := filepath.Abs(root)
	for _, d := range dirs {
		for curDir := d; curDir != absRoot && strings.HasPrefix(curDir, absRoot+string(filepath.Separator)); curDir = filepath.Dir(curDir) {
			if os.Remove(curDir) != nil {
				break
			}
		}
	}
	return nil
}
