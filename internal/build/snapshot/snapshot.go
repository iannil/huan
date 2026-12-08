// Package snapshot persists previous build output metadata so later builds skip unchanged files.
package snapshot

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/gob"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"unicode"
)

// FormatVersion is the on-disk snapshot format version.
const FormatVersion = 1

const (
	snapshotFileName = "snapshot.bin"
	markerFileName   = "in-progress"
	lockFileName     = "lock"
	magic            = "HUANSNAP"
	headerLen        = len(magic) + 4
)

// Hash is a SHA-256 digest of file content.
type Hash [32]byte

// Source describes how an output file was produced.
type Source uint8

const (
	SourceCore Source = iota + 1
	SourceStatic
	SourceDerived
)

// Entry records one output file of the previous build.
type Entry struct {
	Path, Lang          string
	Source              Source
	CoreHash, FinalHash Hash
	SrcSize, SrcModNS   int64
	Size, ModNS         int64
	Unsettled           bool
	Ext                 map[string][]byte
}

// PluginID identifies a plugin participating in a build.
type PluginID struct{ Name, Hash string }

// Params holds build parameters that influence output bytes.
type Params struct {
	IncludeDrafts, IncludeFuture, IncludeExpired, InjectLiveReload bool
	BaseURLOverride, LiveReloadURL, StrictI18N, MinifyOverride     string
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

// Reason explains why a build cannot run incrementally (empty means incremental).
type Reason string

const (
	ReasonNoSnapshot           Reason = "no_snapshot"
	ReasonUnreadable           Reason = "snapshot_unreadable"
	ReasonFormat               Reason = "format_changed"
	ReasonExecutable           Reason = "executable_changed"
	ReasonPlugins              Reason = "plugins_changed"
	ReasonConfig               Reason = "config_changed"
	ReasonParams               Reason = "params_changed"
	ReasonInProgress           Reason = "previous_build_incomplete"
	ReasonNoOutputDir          Reason = "output_dir_missing"
	ReasonPluginNotIncremental Reason = "plugin_not_incremental"
	ReasonForced               Reason = "forced_full"
	ReasonParallelLanguages    Reason = "parallel_languages"
	ReasonNoClean              Reason = "clean_disabled"
	ReasonImageProcessor       Reason = "image_processor"
	ReasonThemeHooks           Reason = "theme_hooks"
	ReasonDerivedUntrusted     Reason = "derived_untrusted"
	ReasonTooManyUntrusted     Reason = "too_many_untrusted"
	ReasonLocked               Reason = "snapshot_locked"
	ReasonForeignOutput        Reason = "foreign_output"
)

// DisablesSnapshot reports reasons under which no snapshot is saved either.
func (r Reason) DisablesSnapshot() bool {
	return r == ReasonNoClean || r == ReasonImageProcessor || r == ReasonThemeHooks || r == ReasonLocked
}

// Blockers are caller-gathered conditions that rule out incremental builds.
type Blockers struct {
	ForceFull, NoCache, ParallelLanguages, CleanDisabled bool
	OutputIsSource, ImageProcessor, ThemeHooks           bool
	NonIncrementalPlugin                                 string
}

// Decide returns the reason the build must be full, or "" if it may run incrementally.
func Decide(prev *Snapshot, loadErr error, cur Header, b Blockers, inProgress, outputDirExists bool) Reason {
	switch {
	case b.CleanDisabled || b.OutputIsSource:
		return ReasonNoClean
	case b.ImageProcessor:
		return ReasonImageProcessor
	case b.ThemeHooks:
		return ReasonThemeHooks
	case b.ForceFull || b.NoCache:
		return ReasonForced
	case b.ParallelLanguages:
		return ReasonParallelLanguages
	case b.NonIncrementalPlugin != "":
		return ReasonPluginNotIncremental
	case loadErr != nil && errors.Is(loadErr, os.ErrNotExist):
		return ReasonNoSnapshot
	case loadErr != nil:
		return ReasonUnreadable
	case prev == nil:
		return ReasonNoSnapshot
	case prev.Header.Format != cur.Format:
		return ReasonFormat
	case prev.Header.Executable != cur.Executable:
		return ReasonExecutable
	case !slices.Equal(prev.Header.Plugins, cur.Plugins):
		return ReasonPlugins
	case prev.Header.ConfigHash != cur.ConfigHash:
		return ReasonConfig
	case prev.Header.Params != cur.Params:
		return ReasonParams
	case inProgress:
		return ReasonInProgress
	case !outputDirExists:
		return ReasonNoOutputDir
	default:
		return ""
	}
}

// Dir returns <projectRoot>/.huan/snapshots/<safe name>.
func Dir(projectRoot, publishDir string) string {
	root, pub := absClean(projectRoot), absClean(publishDir)
	rel, ok := relInside(root, pub)
	var name string
	switch {
	case !ok:
		sum := sha256.Sum256([]byte(pub))
		name = "ext_" + hex.EncodeToString(sum[:])[:16]
	case rel == ".":
		name = "root"
	default:
		name = strings.Map(func(r rune) rune {
			if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '.' || r == '-' || r == '_' {
				return r
			}
			return '_'
		}, strings.ReplaceAll(filepath.ToSlash(rel), "/", "_"))
	}
	return filepath.Join(root, ".huan", "snapshots", name)
}

func absClean(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return filepath.Clean(p)
}

func relInside(base, target string) (string, bool) {
	rel, err := filepath.Rel(base, target)
	if err != nil || filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return rel, true
}

// Load reads the snapshot stored in dir.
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
			snap, err = nil, fmt.Errorf("snapshot: decode panic: %v", r)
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

// Save writes the snapshot to dir atomically via temp file + rename.
func (s *Snapshot) Save(dir string) (err error) {
	if err = os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	var buf bytes.Buffer
	buf.WriteString(magic)
	var ver [4]byte
	binary.BigEndian.PutUint32(ver[:], FormatVersion)
	buf.Write(ver[:])
	if err = gob.NewEncoder(&buf).Encode(s); err != nil {
		return fmt.Errorf("snapshot: encode: %w", err)
	}
	tmp, err := os.CreateTemp(dir, "snapshot-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()
	if _, err = tmp.Write(buf.Bytes()); err != nil {
		return err
	}
	if err = tmp.Sync(); err != nil {
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, filepath.Join(dir, snapshotFileName))
}

// MarkInProgress records that a build is writing into the publish directory.
func MarkInProgress(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, markerFileName), nil, 0o644)
}

// ClearInProgress removes the in-progress marker; missing marker is not an error.
func ClearInProgress(dir string) error {
	if err := os.Remove(filepath.Join(dir, markerFileName)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// InProgress reports whether the in-progress marker exists.
func InProgress(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, markerFileName))
	return err == nil
}

// Lock acquires a non-blocking exclusive lock on dir.
func Lock(dir string) (unlock func(), ok bool, err error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, false, err
	}
	return lockFile(filepath.Join(dir, lockFileName))
}

func resolveDir(dir, errPrefix string) (string, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return "", fmt.Errorf("%s: %w", errPrefix, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%s: %s is not a directory", errPrefix, dir)
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", fmt.Errorf("%s: %w", errPrefix, err)
	}
	return resolved, nil
}

func runPool(n, workers int, fn func(int)) {
	if n == 0 {
		return
	}
	if workers <= 0 {
		workers = runtime.GOMAXPROCS(0)
	}
	workers = min(workers, n)
	next := make(chan int)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				fn(i)
			}
		}()
	}
	for i := range n {
		next <- i
	}
	close(next)
	wg.Wait()
}

func hashRegularFile(full, key string) (fileState, bool, error) {
	f, err := os.Open(full)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fileState{}, false, nil
		}
		return fileState{}, false, fmt.Errorf("snapshot: open %s: %w", key, err)
	}
	defer f.Close()
	// Stat before reading so concurrent writes leave an older mtime that forces rehash next build.
	opened, err := f.Stat()
	if err != nil {
		return fileState{}, false, fmt.Errorf("snapshot: stat %s: %w", key, err)
	}
	if !opened.Mode().IsRegular() {
		return fileState{}, false, nil
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return fileState{}, false, fmt.Errorf("snapshot: read %s: %w", key, err)
	}
	st := fileState{size: opened.Size(), modNS: opened.ModTime().UnixNano()}
	h.Sum(st.hash[:0])
	return st, true, nil
}
