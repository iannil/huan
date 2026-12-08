// Package output handles writing rendered HTML and assets to the publish directory.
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
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

// Recorder decides per output file whether Writer must touch disk.
type Recorder interface {
	CheckCore(relPath string, contentHash [32]byte) (write bool)
	CheckStatic(relPath string, srcSize, srcModNS int64, hash func() ([32]byte, error)) (write bool, err error)
	Atomic() bool
	StalePath(relPath string) bool
	WriteFailed(relPath string)
}

const (
	tempFilePrefix     = ".huan-tmp-"
	tempCreateAttempts = 100
)

var tempSeq atomic.Uint64

// Writer writes files to the publish directory concurrently per path.
type Writer struct {
	mu                         sync.Mutex
	pathLocks                  [256]sync.Mutex
	publishDir                 string
	minifier                   *Minifier
	canonOpts                  *CanonifyOptions
	dirs                       sync.Map
	recorder                   Recorder
	staleMu                    sync.Mutex
	written, skipped, failures int
	bytes                      int64
}

// NewWriter creates a new Writer targeting publishDir without minification.
func NewWriter(publishDir string) *Writer { return &Writer{publishDir: publishDir} }

// NewWriterWithMinify creates a Writer that minifies output before writing.
func NewWriterWithMinify(publishDir string) *Writer {
	return &Writer{publishDir: publishDir, minifier: NewMinifier()}
}

// SetCanonify enables root-relative URL canonification.
func (w *Writer) SetCanonify(opts CanonifyOptions) { w.canonOpts = &opts }

// SetRecorder attaches r to the Writer before any write.
func (w *Writer) SetRecorder(r Recorder) { w.recorder = r }

// CleanPublishDir removes the publish directory.
func CleanPublishDir(publishDir string) error { return os.RemoveAll(publishDir) }

// URLToFilePath converts a URL path to publishDir/.../index.html.
func URLToFilePath(url, publishDir string) string {
	if clean := strings.Trim(url, "/"); clean != "" {
		return filepath.Join(publishDir, clean, "index.html")
	}
	return filepath.Join(publishDir, "index.html")
}

// PathToFilePath maps a relative path directly under publishDir.
func PathToFilePath(rel, publishDir string) string {
	return filepath.Join(publishDir, strings.TrimPrefix(rel, "/"))
}

// Stats returns the number of files written and total bytes.
func (w *Writer) Stats() (files int, bytes int64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.written, w.bytes
}

// Counts reports how many produced files were written to disk vs skipped.
func (w *Writer) Counts() (written, skipped int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.written - w.skipped, w.skipped
}

// Failures reports failed writes and static copies while a recorder was set.
func (w *Writer) Failures() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.failures
}

func (w *Writer) confinedPath(relPath string) (string, error) {
	fullPath := PathToFilePath(relPath, w.publishDir)
	absPub, err := filepath.Abs(w.publishDir)
	if err != nil {
		return "", err
	}
	absFull, err := filepath.Abs(fullPath)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(absPub, absFull)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("output path %q escapes publish directory", relPath)
	}
	return fullPath, nil
}

// Write minifies, canonifies (HTML), and writes content to relPath under publishDir.
func (w *Writer) Write(relPath, content string) error {
	if w.minifier != nil {
		content = w.minifier.Minify(relPath, content)
	}
	if w.canonOpts != nil && mediaTypeForExt(relPath) == "text/html" {
		opts := *w.canonOpts
		opts.IsHome = relPath == "index.html" || (strings.HasPrefix(relPath, "page/") && strings.HasSuffix(relPath, "/index.html"))
		content = Canonify(content, opts)
	}
	return w.writePayload(relPath, recordedPayload{str: content, isStr: true})
}

// WriteBytesPath writes raw bytes without applying minify or canonify.
func (w *Writer) WriteBytesPath(relPath string, data []byte) error {
	return w.writePayload(relPath, recordedPayload{bytes: data})
}

// WriteBytes minifies (if enabled) and writes raw bytes to relPath under publishDir.
func (w *Writer) WriteBytes(relPath string, data []byte) error {
	if w.minifier != nil {
		data = w.minifier.MinifyBytes(relPath, data)
	}
	return w.writePayload(relPath, recordedPayload{bytes: data})
}

func (w *Writer) writePayload(relPath string, p recordedPayload) error {
	lock := w.pathMutex(relPath)
	lock.Lock()
	defer lock.Unlock()
	fullPath, err := w.confinedPath(relPath)
	if err != nil {
		return w.recordPathFailure(relPath, err)
	}
	return w.emitFile(relPath, fullPath, p.size(),
		func(rel string) (bool, error) { return w.recorder.CheckCore(rel, p.hash()), nil },
		func(dst string) error { return writeAtomic(dst, p) },
		func(dst string) error { return p.writeDirect(dst) },
	)
}

func (w *Writer) emitFile(relPath, fullPath string, size int64, check func(rel string) (bool, error), atomicEmit, directEmit func(string) error) error {
	if w.recorder != nil {
		rel := recorderPath(relPath)
		write, err := check(rel)
		if err != nil {
			return w.recordPathFailure(relPath, err)
		}
		if !write {
			w.recordOutcome(size, false)
			return nil
		}
		if err := w.ensureDirRecorded(filepath.Dir(fullPath)); err != nil {
			return w.recordPathFailure(relPath, fmt.Errorf("mkdir %s: %w", filepath.Dir(fullPath), err))
		}
		emit := directEmit
		if w.recorder.Atomic() {
			emit = atomicEmit
		}
		if err := w.emitReplacingStaleDir(rel, fullPath, emit); err != nil {
			return w.recordPathFailure(relPath, fmt.Errorf("write %s: %w", fullPath, err))
		}
		w.recordOutcome(size, true)
		return nil
	}
	if err := w.ensureDir(filepath.Dir(fullPath)); err != nil {
		return fmt.Errorf("mkdir %s: %w", filepath.Dir(fullPath), err)
	}
	if err := directEmit(fullPath); err != nil {
		return fmt.Errorf("write %s: %w", fullPath, err)
	}
	w.recordOutcome(size, true)
	return nil
}

// CopyStatic copies files from srcDir into publishDir, skipping paths matching excludes.
func (w *Writer) CopyStatic(srcDir string, excludes []string) error {
	info, err := os.Stat(srcDir)
	if os.IsNotExist(err) || (err == nil && !info.IsDir()) {
		return nil
	}
	if err != nil {
		return w.recordFailure(err)
	}
	sem := make(chan struct{}, max(runtime.GOMAXPROCS(0), 1))
	var wg sync.WaitGroup
	var mu sync.Mutex
	var firstErr error
	walkErr := filepath.Walk(srcDir, func(p string, fi fs.FileInfo, err error) error {
		if err != nil || fi.IsDir() {
			return err
		}
		rel, err := filepath.Rel(srcDir, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		for _, ex := range excludes {
			if strings.HasPrefix(rel, ex) {
				return nil
			}
		}
		mu.Lock()
		failed := firstErr != nil
		mu.Unlock()
		if failed {
			return filepath.SkipAll
		}
		sem <- struct{}{}
		wg.Add(1)
		go func(src, relPath string) {
			defer wg.Done()
			defer func() { <-sem }()
			if err := w.copyFile(src, relPath); err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				mu.Unlock()
			}
		}(p, rel)
		return nil
	})
	wg.Wait()
	if walkErr != nil {
		return w.recordFailure(walkErr)
	}
	return firstErr
}

func (w *Writer) copyFile(src, relPath string) error {
	lock := w.pathMutex(relPath)
	lock.Lock()
	defer lock.Unlock()
	dst := PathToFilePath(relPath, w.publishDir)
	info, statErr := os.Stat(src)
	if w.recorder != nil && statErr != nil {
		return w.recordPathFailure(relPath, fmt.Errorf("stat %s: %w", src, statErr))
	}
	var size, modNS int64
	if statErr == nil {
		size, modNS = info.Size(), info.ModTime().UnixNano()
	}
	return w.emitFile(relPath, dst, size,
		func(rel string) (bool, error) {
			return w.recorder.CheckStatic(rel, size, modNS, func() ([32]byte, error) { return hashFile(src) })
		},
		func(target string) error { return copyAtomic(src, target) },
		func(target string) error { return copyDirect(src, target) },
	)
}

func (w *Writer) ensureDir(dir string) error {
	if _, ok := w.dirs.Load(dir); ok {
		return nil
	}
	if os.Mkdir(dir, 0755) != nil {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return err
		}
	}
	w.dirs.Store(dir, struct{}{})
	return nil
}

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
	for p := dir; ; p = filepath.Dir(p) {
		r, relErr := filepath.Rel(w.publishDir, p)
		if relErr != nil || r == "." || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
			return err
		}
		info, statErr := os.Lstat(p)
		if statErr != nil {
			continue
		}
		if !info.Mode().IsRegular() || !w.recorder.StalePath(filepath.ToSlash(r)) || os.Remove(p) != nil {
			return err
		}
		return w.ensureDir(dir)
	}
}

func (w *Writer) emitReplacingStaleDir(rel, fullPath string, emit func(string) error) error {
	err := emit(fullPath)
	if err == nil {
		return nil
	}
	w.staleMu.Lock()
	defer w.staleMu.Unlock()
	info, statErr := os.Lstat(fullPath)
	if statErr != nil || !info.IsDir() || !w.recorder.StalePath(rel) || os.RemoveAll(fullPath) != nil {
		return err
	}
	prefix := fullPath + string(filepath.Separator)
	w.dirs.Range(func(k, _ any) bool {
		if d, ok := k.(string); ok && (d == fullPath || strings.HasPrefix(d, prefix)) {
			w.dirs.Delete(k)
		}
		return true
	})
	return emit(fullPath)
}

func (w *Writer) pathMutex(relPath string) *sync.Mutex {
	p := filepath.Clean(PathToFilePath(relPath, w.publishDir))
	var h uint32 = 2166136261
	for i := 0; i < len(p); i++ {
		h = (h ^ uint32(p[i])) * 16777619
	}
	return &w.pathLocks[h%uint32(len(w.pathLocks))]
}

func (w *Writer) recordOutcome(size int64, wrote bool) {
	w.mu.Lock()
	w.written++
	w.bytes += size
	if !wrote {
		w.skipped++
	}
	w.mu.Unlock()
}

func (w *Writer) recordFailure(err error) error {
	if err != nil && w.recorder != nil {
		w.mu.Lock()
		w.failures++
		w.mu.Unlock()
	}
	return err
}

func (w *Writer) recordPathFailure(relPath string, err error) error {
	if err != nil && w.recorder != nil {
		w.recorder.WriteFailed(recorderPath(relPath))
	}
	return w.recordFailure(err)
}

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
	if !p.isStr {
		return sha256.Sum256(p.bytes)
	}
	h := sha256.New()
	_, _ = io.WriteString(h, p.str)
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

func (p recordedPayload) writeDirect(fullPath string) error {
	if p.isStr {
		return writeStringFile(fullPath, p.str, 0644)
	}
	return os.WriteFile(fullPath, p.bytes, 0644)
}

func writeStringFile(dst, content string, perm fs.FileMode) error {
	f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	_, err = f.WriteString(content)
	if closeErr := f.Close(); closeErr != nil && err == nil {
		err = closeErr
	}
	return err
}

func runAtomic(dst string, create func(tmp string) error) error {
	dir, pid := filepath.Dir(dst), strconv.Itoa(os.Getpid())
	var tmp string
	var err error
	for range tempCreateAttempts {
		tmp = filepath.Join(dir, tempFilePrefix+pid+"-"+strconv.FormatUint(tempSeq.Add(1), 10))
		if err = create(tmp); err == nil || !errors.Is(err, fs.ErrExist) {
			break
		}
	}
	if err == nil {
		err = os.Rename(tmp, dst)
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}

func writeAtomic(fullPath string, p recordedPayload) error {
	return runAtomic(fullPath, func(tmp string) error {
		f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
		if err != nil {
			return err
		}
		if p.isStr {
			_, err = f.WriteString(p.str)
		} else {
			_, err = f.Write(p.bytes)
		}
		if closeErr := f.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
		return err
	})
}

func copyStream(src, dst string, flags int) error {
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open %s: %w", src, err)
	}
	defer in.Close()
	out, err := os.OpenFile(dst, flags, 0666)
	if err != nil {
		return fmt.Errorf("create %s: %w", dst, err)
	}
	_, err = io.Copy(out, in)
	if closeErr := out.Close(); closeErr != nil && err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("copy to %s: %w", dst, err)
	}
	return nil
}

func copyDirect(src, dst string) error {
	if cloneFile(src, dst) == nil {
		return nil
	}
	return copyStream(src, dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
}

func copyAtomic(src, dst string) error {
	return runAtomic(dst, func(tmp string) error {
		if cloneFile(src, tmp) == nil {
			return nil
		}
		return copyStream(src, tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	})
}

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

func recorderPath(relPath string) string {
	return path.Clean(strings.TrimPrefix(filepath.ToSlash(relPath), "/"))
}
