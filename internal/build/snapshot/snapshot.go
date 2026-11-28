// Package snapshot persists the record of a previous build's output so that a
// later build can skip work for unchanged files. It is a leaf package: it must
// not import internal/output or internal/build.
package snapshot

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/gob"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode"
)

// FormatVersion is the on-disk snapshot format version. Bump it whenever the
// encoded structure changes incompatibly.
const FormatVersion = 1

const (
	snapshotFileName = "snapshot.bin"
	markerFileName   = "in-progress"
	lockFileName     = "lock"

	// magic identifies a snapshot file; it is exactly 8 bytes.
	magic = "HUANSNAP"
	// headerLen is the magic plus a 4-byte big-endian format version.
	headerLen = len(magic) + 4
)

// Hash is a SHA-256 digest of file content.
type Hash [32]byte

// Source describes how an output file was produced.
type Source uint8

// Source values.
const (
	// SourceCore is a file written by the core build pipeline.
	SourceCore Source = iota + 1
	// SourceStatic is a file copied from a static directory.
	SourceStatic
	// SourceDerived is a file produced by a plugin after the core build.
	SourceDerived
)

// Entry records one output file of the previous build.
type Entry struct {
	Path      string // slash-separated, relative to publish root
	Lang      string // owning language code ("" for single-language)
	Source    Source
	CoreHash  Hash  // core: bytes handed to disk before plugins; static: source file content
	SrcSize   int64 // static only
	SrcModNS  int64 // static only
	FinalHash Hash  // on-disk content after all plugins
	Size      int64
	ModNS     int64
	Unsettled bool
	Ext       map[string][]byte // reserved for phase 2; round-trips untouched
}

// PluginID identifies a plugin participating in a build.
type PluginID struct {
	Name string
	Hash string // "builtin" for compiled-in plugins
}

// Params holds the build parameters that influence output bytes.
type Params struct {
	IncludeDrafts    bool
	IncludeFuture    bool
	IncludeExpired   bool
	InjectLiveReload bool
	BaseURLOverride  string
	LiveReloadURL    string
	StrictI18N       string
	MinifyOverride   string // "", "true", "false"
}

// Header describes the environment a snapshot was produced in.
type Header struct {
	Format     int
	Executable string
	Plugins    []PluginID // sorted by Name
	ConfigHash Hash
	Params     Params
}

// Snapshot is the full record of a previous build.
type Snapshot struct {
	Header  Header
	Entries map[string]*Entry
}

// Dir returns the snapshot directory for a publish directory:
// <projectRoot>/.huan/snapshots/<safe name>.
func Dir(projectRoot, publishDir string) string {
	root := absClean(projectRoot)
	pub := absClean(publishDir)
	return filepath.Join(root, ".huan", "snapshots", safeName(root, pub))
}

func absClean(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return filepath.Clean(p)
}

func safeName(root, pub string) string {
	rel, err := filepath.Rel(root, pub)
	inside := err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
	if !inside {
		sum := sha256.Sum256([]byte(pub))
		return "ext_" + hex.EncodeToString(sum[:])[:16]
	}
	if rel == "." {
		return "root"
	}
	name := strings.ReplaceAll(filepath.ToSlash(rel), "/", "_")
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '.' || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, name)
}

// Load reads the snapshot stored in dir. It returns an error satisfying
// errors.Is(err, os.ErrNotExist) when no snapshot exists, and a different
// non-nil error when the file is corrupt or has an unsupported version.
func Load(dir string) (snap *Snapshot, err error) {
	data, err := os.ReadFile(filepath.Join(dir, snapshotFileName))
	if err != nil {
		return nil, err
	}
	if len(data) < headerLen || string(data[:len(magic)]) != magic {
		return nil, errors.New("snapshot: bad magic")
	}
	if v := binary.BigEndian.Uint32(data[len(magic):headerLen]); v != FormatVersion {
		return nil, fmt.Errorf("snapshot: unsupported format version %d", v)
	}
	defer func() {
		if r := recover(); r != nil {
			snap = nil
			err = fmt.Errorf("snapshot: decode panic: %v", r)
		}
	}()
	var s Snapshot
	if derr := gob.NewDecoder(bytes.NewReader(data[headerLen:])).Decode(&s); derr != nil {
		return nil, fmt.Errorf("snapshot: decode: %w", derr)
	}
	if s.Entries == nil {
		s.Entries = map[string]*Entry{}
	}
	return &s, nil
}

// Save writes the snapshot to dir atomically (temp file plus rename),
// creating dir if needed.
func (s *Snapshot) Save(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	var buf bytes.Buffer
	buf.WriteString(magic)
	var ver [4]byte
	binary.BigEndian.PutUint32(ver[:], FormatVersion)
	buf.Write(ver[:])
	if err := gob.NewEncoder(&buf).Encode(s); err != nil {
		return fmt.Errorf("snapshot: encode: %w", err)
	}
	tmp, err := os.CreateTemp(dir, "snapshot-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(buf.Bytes()); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, filepath.Join(dir, snapshotFileName)); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

// MarkInProgress records that a build is writing into the publish directory.
func MarkInProgress(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, markerFileName), nil, 0o644)
}

// ClearInProgress removes the in-progress marker; a missing marker is not an error.
func ClearInProgress(dir string) error {
	err := os.Remove(filepath.Join(dir, markerFileName))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// InProgress reports whether the in-progress marker exists.
func InProgress(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, markerFileName))
	return err == nil
}

// Lock takes a non-blocking exclusive lock on dir. ok is false when another
// holder has the lock, or when the platform does not support locking (in
// which case incremental builds are disabled). Call unlock to release it.
func Lock(dir string) (unlock func(), ok bool, err error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, false, err
	}
	return lockFile(filepath.Join(dir, lockFileName))
}
