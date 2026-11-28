package output

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
)

// Recorder decides, per output file, whether the Writer must touch the disk.
// Paths are slash-separated and relative to the Writer's publishDir.
// Methods may be called concurrently from many goroutines.
//
// Rule for implementations: once a path has been written in this build,
// every later CheckCore/CheckStatic for that path must return write=true.
// The snapshot only remembers the last writer of a path; skipping a later
// write would leave an earlier writer's bytes on disk.
type Recorder interface {
	// CheckCore records relPath as produced and reports whether it must be written.
	CheckCore(relPath string, contentHash [32]byte) (write bool)
	// CheckStatic does the same for a static copy. hash is called only when
	// size+mtime do not match the previous build.
	CheckStatic(relPath string, srcSize, srcModNS int64, hash func() ([32]byte, error)) (write bool, err error)
	// Atomic reports whether writes must go through temp file + rename.
	Atomic() bool
	// StalePath reports whether a path that blocks a write (a file where a
	// directory is needed, or the reverse) is a leftover the Writer may remove.
	StalePath(relPath string) bool
	// WriteFailed reports that the recorded write or copy of relPath returned
	// an error: the path may be missing or hold older bytes on disk.
	WriteFailed(relPath string)
}

// tempFilePrefix names the in-directory temp files used by atomic writes.
const tempFilePrefix = ".huan-tmp-"

// hashChunkSize bounds the copy buffer used when a hash cannot take strings.
const hashChunkSize = 32 << 10

// SetRecorder attaches r to the Writer. Call it once, before any write.
// A nil recorder (the default) keeps the plain write path unchanged.
func (w *Writer) SetRecorder(r Recorder) {
	w.recorder = r
}

// Counts reports how many produced files were written to disk and how many
// the recorder let the Writer skip. Stats keeps counting every produced file.
func (w *Writer) Counts() (written, skipped int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.written - w.skipped, w.skipped
}

// Failures reports how many writes and static copies failed while a recorder
// was set. A failed write may leave an older file on disk that the recorder
// already counts as current, so a caller must not trust such a build's
// record. Always 0 without a recorder.
func (w *Writer) Failures() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.failures
}

// recordFailure counts err when a recorder is set and returns it unchanged.
func (w *Writer) recordFailure(err error) error {
	if err != nil && w.recorder != nil {
		w.mu.Lock()
		w.failures++
		w.mu.Unlock()
	}
	return err
}

// recordPathFailure is recordFailure for the write or copy of relPath; it
// also tells the recorder which path failed.
func (w *Writer) recordPathFailure(relPath string, err error) error {
	if err != nil && w.recorder != nil {
		w.recorder.WriteFailed(recorderPath(relPath))
	}
	return w.recordFailure(err)
}

// recordedPayload is the exact byte sequence a recorded write emits: either a
// string (Write) or a byte slice (WriteBytes, WriteBytesPath).
type recordedPayload struct {
	str   string
	bytes []byte
	isStr bool
}

func (p recordedPayload) size() int64 {
	if p.isStr {
		return int64(len(p.str))
	}
	return int64(len(p.bytes))
}

func (p recordedPayload) hash() [32]byte {
	if p.isStr {
		return hashString(p.str)
	}
	return sha256.Sum256(p.bytes)
}

// writeDirect writes exactly as the recorder-less path does.
func (p recordedPayload) writeDirect(fullPath string) error {
	if p.isStr {
		return writeStringFile(fullPath, p.str, 0644)
	}
	return os.WriteFile(fullPath, p.bytes, 0644)
}

func (p recordedPayload) writeTo(f *os.File) error {
	var err error
	if p.isStr {
		_, err = f.WriteString(p.str)
	} else {
		_, err = f.Write(p.bytes)
	}
	return err
}

// hashString returns the SHA-256 of s without copying all of s at once.
func hashString(s string) [32]byte {
	h := sha256.New()
	if sw, ok := h.(io.StringWriter); ok {
		_, _ = sw.WriteString(s)
	} else {
		buf := make([]byte, min(len(s), hashChunkSize))
		for len(s) > 0 {
			n := copy(buf, s)
			_, _ = h.Write(buf[:n])
			s = s[n:]
		}
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

// hashFile streams the file at name through SHA-256.
func hashFile(name string) ([32]byte, error) {
	var sum [32]byte
	f, err := os.Open(name)
	if err != nil {
		return sum, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return sum, err
	}
	h.Sum(sum[:0])
	return sum, nil
}

// recorderPath maps a Writer relPath to the slash path relative to publishDir
// that PathToFilePath resolves it to.
func recorderPath(relPath string) string {
	return path.Clean(strings.TrimPrefix(filepath.ToSlash(relPath), "/"))
}

// recordOutcome counts a produced file; skipped files are produced too.
func (w *Writer) recordOutcome(size int64, wrote bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.written++
	w.bytes += size
	if !wrote {
		w.skipped++
	}
}

// writeRecorded is the recorder path of Write, WriteBytes and WriteBytesPath.
// The caller holds the path lock and has already applied minify/canonify.
func (w *Writer) writeRecorded(relPath, fullPath string, p recordedPayload) error {
	rel := recorderPath(relPath)
	if !w.recorder.CheckCore(rel, p.hash()) {
		w.recordOutcome(p.size(), false)
		return nil
	}
	dir := filepath.Dir(fullPath)
	if err := w.ensureDirRecorded(dir); err != nil {
		return fmt.Errorf("mkdir %s: %w", dir, err)
	}
	atomic := w.recorder.Atomic()
	emit := func(dst string) error {
		if atomic {
			return writeAtomic(dst, p)
		}
		return p.writeDirect(dst)
	}
	if err := w.emitReplacingStaleDir(rel, fullPath, emit); err != nil {
		return fmt.Errorf("write %s: %w", fullPath, err)
	}
	w.recordOutcome(p.size(), true)
	return nil
}

// copyFileRecorded is the recorder path of copyFile. The caller holds the
// path lock.
func (w *Writer) copyFileRecorded(src, relPath, dst string) error {
	info, err := os.Stat(src)
	if err != nil {
		return fmt.Errorf("stat %s: %w", src, err)
	}
	size := info.Size()
	rel := recorderPath(relPath)
	write, err := w.recorder.CheckStatic(rel, size, info.ModTime().UnixNano(), func() ([32]byte, error) {
		return hashFile(src)
	})
	if err != nil {
		return fmt.Errorf("check %s: %w", src, err)
	}
	if !write {
		w.recordOutcome(size, false)
		return nil
	}
	if err := w.ensureDirRecorded(filepath.Dir(dst)); err != nil {
		return err
	}
	atomic := w.recorder.Atomic()
	emit := func(target string) error {
		if atomic {
			return copyAtomic(src, target)
		}
		return copyDirect(src, target)
	}
	if err := w.emitReplacingStaleDir(rel, dst, emit); err != nil {
		return err
	}
	w.recordOutcome(size, true)
	return nil
}

// writeAtomic writes p to a temp file next to fullPath and renames it over
// fullPath, so readers never see a partial file. The temp file is removed on
// any failure.
func writeAtomic(fullPath string, p recordedPayload) error {
	f, tmp, err := createTempFile(filepath.Dir(fullPath))
	if err != nil {
		return err
	}
	err = p.writeTo(f)
	if closeErr := f.Close(); closeErr != nil && err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmp, fullPath)
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}

// tempSeq numbers this process's temp files; O_EXCL catches any collision
// with another process.
var tempSeq atomic.Uint64

// tempCreateAttempts bounds createTempFile's retries on name collisions.
const tempCreateAttempts = 100

// createTempFile creates a new temp file in dir with mode 0644 under the
// process umask, the mode a direct write gives a new file (os.CreateTemp
// would use 0600 and need a Chmod that ignores the umask).
func createTempFile(dir string) (*os.File, string, error) {
	pid := strconv.Itoa(os.Getpid())
	for i := 0; i < tempCreateAttempts; i++ {
		name := filepath.Join(dir, tempFilePrefix+pid+"-"+strconv.FormatUint(tempSeq.Add(1), 10))
		f, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
		if err == nil {
			return f, name, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return nil, "", err
		}
	}
	return nil, "", fmt.Errorf("create temp file in %s: %d name collisions", dir, tempCreateAttempts)
}

// copyDirect copies src to dst exactly as copyFile does without a recorder:
// clone first, streaming copy on any clone error.
func copyDirect(src, dst string) error {
	if err := cloneFile(src, dst); err == nil {
		return nil
	}
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open %s: %w", src, err)
	}
	defer in.Close()

	out, err := os.Create(dst)
	if err != nil {
		return fmt.Errorf("create %s: %w", dst, err)
	}
	defer out.Close()

	if _, err := io.Copy(out, in); err != nil {
		return fmt.Errorf("copy to %s: %w", dst, err)
	}
	return nil
}

// copyAtomic clones or copies src to a temp name next to dst, then renames
// it over dst. The temp file is removed on any failure.
func copyAtomic(src, dst string) error {
	tmp, err := reserveTempPath(filepath.Dir(dst))
	if err != nil {
		return fmt.Errorf("create temp for %s: %w", dst, err)
	}
	created, err := cloneOrCopyTo(src, tmp)
	if err == nil {
		err = os.Rename(tmp, dst)
	}
	if err != nil {
		if created {
			_ = os.Remove(tmp)
		}
		return fmt.Errorf("copy to %s: %w", dst, err)
	}
	return nil
}

// reserveTempPath returns an unused temp file name in dir. The name is
// reserved by creating the file, then freed so clonefile can create it.
func reserveTempPath(dir string) (string, error) {
	f, err := os.CreateTemp(dir, tempFilePrefix+"*")
	if err != nil {
		return "", err
	}
	name := f.Name()
	if err := f.Close(); err != nil {
		_ = os.Remove(name)
		return "", err
	}
	if err := os.Remove(name); err != nil {
		return "", err
	}
	return name, nil
}

// cloneOrCopyTo creates tmp (which must not exist) as a copy of src,
// preferring clonefile. created reports whether tmp now exists.
func cloneOrCopyTo(src, tmp string) (created bool, err error) {
	if err := cloneFile(src, tmp); err == nil {
		return true, nil
	}
	in, err := os.Open(src)
	if err != nil {
		return false, err
	}
	defer in.Close()

	// 0666 before umask matches os.Create in the non-atomic fallback.
	out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0666)
	if err != nil {
		return false, err
	}
	_, err = io.Copy(out, in)
	if closeErr := out.Close(); closeErr != nil && err == nil {
		err = closeErr
	}
	return true, err
}

// ensureDirRecorded is ensureDir plus stale-file recovery: when a regular
// file inside publishDir blocks dir and the recorder calls it stale, the file
// is removed and ensureDir is retried once. Otherwise the original error is
// returned.
//
// Recovery runs under staleMu so concurrent writers below the same stale
// file do not race: a writer that lost the race finds the directory already
// recreated on its first retry, and only a path Lstat confirms is still a
// regular file is ever removed (never a freshly created directory).
func (w *Writer) ensureDirRecorded(dir string) error {
	err := w.ensureDir(dir)
	if err == nil {
		return nil
	}
	w.staleMu.Lock()
	defer w.staleMu.Unlock()
	if w.ensureDir(dir) == nil {
		return nil
	}
	blocker, rel, ok := w.blockingFile(dir)
	if !ok || !w.recorder.StalePath(rel) {
		return err
	}
	if info, statErr := os.Lstat(blocker); statErr != nil || !info.Mode().IsRegular() {
		return err
	}
	if os.Remove(blocker) != nil {
		return err
	}
	return w.ensureDir(dir)
}

// blockingFile finds the regular file at dir or one of its parents, strictly
// inside publishDir, that prevents dir from being created.
func (w *Writer) blockingFile(dir string) (full, rel string, ok bool) {
	for p := dir; ; p = filepath.Dir(p) {
		r, err := filepath.Rel(w.publishDir, p)
		if err != nil || r == "." || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
			return "", "", false
		}
		info, err := os.Lstat(p)
		if err != nil {
			// Missing (ENOENT) or under a file (ENOTDIR): look one level up.
			continue
		}
		if info.Mode().IsRegular() {
			return p, filepath.ToSlash(r), true
		}
		return "", "", false
	}
}

// emitReplacingStaleDir runs emit(fullPath). When it fails because a
// directory sits at fullPath and the recorder calls it stale, the directory
// is removed and emit is retried once. Otherwise the original error is
// returned. Recovery runs under staleMu, like ensureDirRecorded.
func (w *Writer) emitReplacingStaleDir(rel, fullPath string, emit func(string) error) error {
	err := emit(fullPath)
	if err == nil {
		return nil
	}
	w.staleMu.Lock()
	defer w.staleMu.Unlock()
	info, statErr := os.Lstat(fullPath)
	if statErr != nil || !info.IsDir() || !w.recorder.StalePath(rel) {
		return err
	}
	if os.RemoveAll(fullPath) != nil {
		return err
	}
	w.forgetDirsUnder(fullPath)
	return emit(fullPath)
}

// forgetDirsUnder drops ensureDir cache entries for root and its descendants
// after root was removed, so later writes recreate them.
func (w *Writer) forgetDirsUnder(root string) {
	prefix := root + string(filepath.Separator)
	w.dirs.Range(func(key, _ any) bool {
		if d, ok := key.(string); ok && (d == root || strings.HasPrefix(d, prefix)) {
			w.dirs.Delete(key)
		}
		return true
	})
}
