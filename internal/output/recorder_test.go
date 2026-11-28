package output

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeRecorder records every call. Decisions default to "write" and
// "not stale"; maps override them per slash path.
type fakeRecorder struct {
	mu           sync.Mutex
	atomicWrites bool
	coreWrite    map[string]bool
	staticWrite  map[string]bool
	staticErr    error
	stale        map[string]bool

	coreCalls   []coreCall
	staticCalls []staticCall
	staleCalls  []string
	failedCalls []string
}

type coreCall struct {
	path string
	hash [32]byte
}

type staticCall struct {
	path    string
	size    int64
	modNS   int64
	hash    [32]byte
	hashErr error
}

var _ Recorder = (*fakeRecorder)(nil)

func (f *fakeRecorder) CheckCore(relPath string, contentHash [32]byte) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.coreCalls = append(f.coreCalls, coreCall{path: relPath, hash: contentHash})
	write, ok := f.coreWrite[relPath]
	return !ok || write
}

func (f *fakeRecorder) CheckStatic(relPath string, srcSize, srcModNS int64, hash func() ([32]byte, error)) (bool, error) {
	sum, hashErr := hash()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.staticCalls = append(f.staticCalls, staticCall{path: relPath, size: srcSize, modNS: srcModNS, hash: sum, hashErr: hashErr})
	if f.staticErr != nil {
		return false, f.staticErr
	}
	write, ok := f.staticWrite[relPath]
	return !ok || write, nil
}

func (f *fakeRecorder) Atomic() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.atomicWrites
}

func (f *fakeRecorder) StalePath(relPath string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.staleCalls = append(f.staleCalls, relPath)
	return f.stale[relPath]
}

func (f *fakeRecorder) WriteFailed(relPath string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failedCalls = append(f.failedCalls, relPath)
}

func (f *fakeRecorder) corePaths() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	paths := make([]string, len(f.coreCalls))
	for i, c := range f.coreCalls {
		paths[i] = c.path
	}
	return paths
}

var oldTime = time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)

// writeOld creates path with content and an old mtime.
func writeOld(t *testing.T, path, content string) {
	t.Helper()
	mustWrite(t, path, content)
	if err := os.Chtimes(path, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
}

func assertFile(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if string(got) != want {
		t.Fatalf("%s = %q, want %q", path, got, want)
	}
}

func assertOldMtime(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().Equal(oldTime) {
		t.Fatalf("%s mtime changed: %v", path, info.ModTime())
	}
}

func assertNoTempFiles(t *testing.T, root string) {
	t.Helper()
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if strings.HasPrefix(d.Name(), tempFilePrefix) {
			t.Errorf("temp file left behind: %s", p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func assertCounts(t *testing.T, w *Writer, wantWritten, wantSkipped int) {
	t.Helper()
	if written, skipped := w.Counts(); written != wantWritten || skipped != wantSkipped {
		t.Fatalf("Counts = %d, %d; want %d, %d", written, skipped, wantWritten, wantSkipped)
	}
}

func forEachAtomic(t *testing.T, run func(t *testing.T, atomic bool)) {
	for _, atomic := range []bool{false, true} {
		t.Run(fmt.Sprintf("atomic=%v", atomic), func(t *testing.T) { run(t, atomic) })
	}
}

func TestWriterNilRecorderUnchanged(t *testing.T) {
	dir := t.TempDir()
	w := NewWriter(dir)
	content := "<html>unchanged</html>"
	if err := w.Write("posts/a/index.html", content); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "posts", "a", "index.html")
	assertFile(t, path, content)
	if files, size := w.Stats(); files != 1 || size != int64(len(content)) {
		t.Fatalf("Stats = %d, %d", files, size)
	}
	assertCounts(t, w, 1, 0)
	control := filepath.Join(t.TempDir(), "control")
	if err := os.WriteFile(control, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	a, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.Stat(control)
	if err != nil {
		t.Fatal(err)
	}
	if a.Mode() != b.Mode() {
		t.Fatalf("mode %v, want %v", a.Mode(), b.Mode())
	}
	assertNoTempFiles(t, dir)
}

func TestWriterSkipsWhenRecorderSaysNo(t *testing.T) {
	forEachAtomic(t, func(t *testing.T, atomic bool) {
		dir := t.TempDir()
		path := filepath.Join(dir, "a", "index.html")
		writeOld(t, path, "old")
		rec := &fakeRecorder{atomicWrites: atomic, coreWrite: map[string]bool{"a/index.html": false}}
		w := NewWriter(dir)
		w.SetRecorder(rec)
		content := "new content"
		if err := w.Write("a/index.html", content); err != nil {
			t.Fatal(err)
		}
		assertFile(t, path, "old")
		assertOldMtime(t, path)
		if files, size := w.Stats(); files != 1 || size != int64(len(content)) {
			t.Fatalf("Stats = %d, %d; want 1, %d", files, size, len(content))
		}
		assertCounts(t, w, 0, 1)
		if got := rec.corePaths(); len(got) != 1 || got[0] != "a/index.html" {
			t.Fatalf("CheckCore paths = %v", got)
		}
		if rec.coreCalls[0].hash != sha256.Sum256([]byte(content)) {
			t.Fatal("CheckCore hash is not the content SHA-256")
		}
	})
}

func TestWriterHashesPostTransformContent(t *testing.T) {
	dir := t.TempDir()
	rec := &fakeRecorder{}
	w := NewWriterWithMinify(dir)
	w.SetCanonify(CanonifyOptions{BaseURL: "https://example.org/"})
	w.SetRecorder(rec)
	html := `<html><head><style>body { color: #ffffff; }</style></head><body>  <a href="/page/">Page</a>  </body></html>`
	css := "body {  color: #ffffff;  }\n"
	if err := w.Write("posts/p/index.html", html); err != nil {
		t.Fatal(err)
	}
	if err := w.WriteBytes("css/main.css", []byte(css)); err != nil {
		t.Fatal(err)
	}
	inputs := map[string]string{"posts/p/index.html": html, "css/main.css": css}
	if len(rec.coreCalls) != 2 {
		t.Fatalf("CheckCore calls = %d", len(rec.coreCalls))
	}
	for _, call := range rec.coreCalls {
		disk, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(call.path)))
		if err != nil {
			t.Fatal(err)
		}
		if string(disk) == inputs[call.path] {
			t.Fatalf("%s was not transformed", call.path)
		}
		if call.hash != sha256.Sum256(disk) {
			t.Fatalf("%s: hash differs from on-disk content", call.path)
		}
	}
	html2, err := os.ReadFile(filepath.Join(dir, "posts", "p", "index.html"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(html2), "https://example.org/page/") {
		t.Fatalf("canonify not applied: %s", html2)
	}
}

func TestWriterAtomicWrite(t *testing.T) {
	dir := t.TempDir()
	existing := filepath.Join(dir, "old", "index.html")
	mustWrite(t, existing, "previous longer content")
	if err := os.Chmod(existing, 0600); err != nil {
		t.Fatal(err)
	}
	rec := &fakeRecorder{atomicWrites: true}
	w := NewWriter(dir)
	w.SetRecorder(rec)
	writes := map[string]string{
		"old/index.html": "replaced",
		"new/page.html":  "created",
		"raw/data.bin":   "raw\x00bytes",
	}
	if err := w.Write("old/index.html", writes["old/index.html"]); err != nil {
		t.Fatal(err)
	}
	if err := w.WriteBytes("new/page.html", []byte(writes["new/page.html"])); err != nil {
		t.Fatal(err)
	}
	if err := w.WriteBytesPath("raw/data.bin", []byte(writes["raw/data.bin"])); err != nil {
		t.Fatal(err)
	}
	// Atomic writes create a new file with mode 0644 under the process umask,
	// exactly like a direct write into a cleaned publish dir.
	control := filepath.Join(t.TempDir(), "control")
	if err := os.WriteFile(control, []byte("control"), 0644); err != nil {
		t.Fatal(err)
	}
	controlInfo, err := os.Stat(control)
	if err != nil {
		t.Fatal(err)
	}
	for rel, want := range writes {
		path := filepath.Join(dir, filepath.FromSlash(rel))
		assertFile(t, path, want)
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != controlInfo.Mode().Perm() {
			t.Fatalf("%s perm = %v, want %v", rel, info.Mode().Perm(), controlInfo.Mode().Perm())
		}
	}
	assertNoTempFiles(t, dir)
	assertCounts(t, w, 3, 0)
}

func TestWriterAllThreeEntryPointsConsultRecorder(t *testing.T) {
	forEachAtomic(t, func(t *testing.T, atomic bool) {
		dir := t.TempDir()
		rec := &fakeRecorder{atomicWrites: atomic}
		w := NewWriter(dir)
		w.SetRecorder(rec)
		if err := w.Write("a/index.html", "a"); err != nil {
			t.Fatal(err)
		}
		if err := w.WriteBytes("b.css", []byte("b")); err != nil {
			t.Fatal(err)
		}
		if err := w.WriteBytesPath("/c/d.bin", []byte("c")); err != nil {
			t.Fatal(err)
		}
		got := rec.corePaths()
		sort.Strings(got)
		want := []string{"a/index.html", "b.css", "c/d.bin"}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("CheckCore paths = %v, want %v", got, want)
		}
		assertFile(t, filepath.Join(dir, "a", "index.html"), "a")
		assertFile(t, filepath.Join(dir, "b.css"), "b")
		assertFile(t, filepath.Join(dir, "c", "d.bin"), "c")
		if files, size := w.Stats(); files != 3 || size != 3 {
			t.Fatalf("Stats = %d, %d", files, size)
		}
		assertCounts(t, w, 3, 0)
		assertNoTempFiles(t, dir)
	})
}

func TestCopyStaticSkipsUnchanged(t *testing.T) {
	forEachAtomic(t, func(t *testing.T, atomic bool) {
		src := t.TempDir()
		dst := t.TempDir()
		mustWrite(t, filepath.Join(src, "keep.txt"), "source keep")
		mustWrite(t, filepath.Join(src, "sub", "new.txt"), "source new")
		writeOld(t, filepath.Join(dst, "keep.txt"), "old keep")
		writeOld(t, filepath.Join(dst, "sub", "new.txt"), "old new")
		rec := &fakeRecorder{atomicWrites: atomic, staticWrite: map[string]bool{"keep.txt": false}}
		w := NewWriter(dst)
		w.SetRecorder(rec)
		if err := w.CopyStatic(src, nil); err != nil {
			t.Fatal(err)
		}
		assertFile(t, filepath.Join(dst, "keep.txt"), "old keep")
		assertOldMtime(t, filepath.Join(dst, "keep.txt"))
		assertFile(t, filepath.Join(dst, "sub", "new.txt"), "source new")
		if files, size := w.Stats(); files != 2 || size != int64(len("source keep")+len("source new")) {
			t.Fatalf("Stats = %d, %d", files, size)
		}
		assertCounts(t, w, 1, 1)
		assertNoTempFiles(t, dst)

		rec.mu.Lock()
		calls := append([]staticCall(nil), rec.staticCalls...)
		rec.mu.Unlock()
		if len(calls) != 2 {
			t.Fatalf("CheckStatic calls = %d", len(calls))
		}
		for _, call := range calls {
			srcPath := filepath.Join(src, filepath.FromSlash(call.path))
			info, err := os.Stat(srcPath)
			if err != nil {
				t.Fatalf("CheckStatic path %q: %v", call.path, err)
			}
			if call.size != info.Size() || call.modNS != info.ModTime().UnixNano() {
				t.Fatalf("%s: size/mtime = %d/%d, want %d/%d", call.path, call.size, call.modNS, info.Size(), info.ModTime().UnixNano())
			}
			data, err := os.ReadFile(srcPath)
			if err != nil {
				t.Fatal(err)
			}
			if call.hashErr != nil || call.hash != sha256.Sum256(data) {
				t.Fatalf("%s: hash func = %x, %v", call.path, call.hash, call.hashErr)
			}
		}
	})
}

func TestCopyStaticRecorderErrorFails(t *testing.T) {
	src := t.TempDir()
	dst := t.TempDir()
	mustWrite(t, filepath.Join(src, "a.txt"), "a")
	boom := errors.New("boom")
	w := NewWriter(dst)
	w.SetRecorder(&fakeRecorder{staticErr: boom})
	if err := w.CopyStatic(src, nil); !errors.Is(err, boom) {
		t.Fatalf("CopyStatic error = %v, want %v", err, boom)
	}
	if _, err := os.Stat(filepath.Join(dst, "a.txt")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("file copied despite error: %v", err)
	}
	if files, _ := w.Stats(); files != 0 {
		t.Fatalf("failed copy counted: %d", files)
	}
}

func TestWriterReplacesStaleFileWithDir(t *testing.T) {
	forEachAtomic(t, func(t *testing.T, atomic bool) {
		t.Run("file blocks dir, stale", func(t *testing.T) {
			dir := t.TempDir()
			mustWrite(t, filepath.Join(dir, "a"), "old file")
			mustWrite(t, filepath.Join(dir, "c"), "old file")
			rec := &fakeRecorder{atomicWrites: atomic, stale: map[string]bool{"a": true, "c": true}}
			w := NewWriter(dir)
			w.SetRecorder(rec)
			if err := w.Write("a/index.html", "page"); err != nil {
				t.Fatal(err)
			}
			if err := w.Write("c/deep/index.html", "deep"); err != nil {
				t.Fatal(err)
			}
			assertFile(t, filepath.Join(dir, "a", "index.html"), "page")
			assertFile(t, filepath.Join(dir, "c", "deep", "index.html"), "deep")
			if strings.Join(rec.staleCalls, ",") != "a,c" {
				t.Fatalf("StalePath calls = %v", rec.staleCalls)
			}
			assertNoTempFiles(t, dir)
		})
		t.Run("file blocks dir, not stale", func(t *testing.T) {
			dir := t.TempDir()
			mustWrite(t, filepath.Join(dir, "a"), "kept")
			rec := &fakeRecorder{atomicWrites: atomic}
			w := NewWriter(dir)
			w.SetRecorder(rec)
			if err := w.Write("a/index.html", "page"); err == nil {
				t.Fatal("write through a non-stale file succeeded")
			}
			assertFile(t, filepath.Join(dir, "a"), "kept")
			if strings.Join(rec.staleCalls, ",") != "a" {
				t.Fatalf("StalePath calls = %v", rec.staleCalls)
			}
			if files, _ := w.Stats(); files != 0 {
				t.Fatalf("failed write counted: %d", files)
			}
		})
		t.Run("dir blocks file, stale", func(t *testing.T) {
			dir := t.TempDir()
			mustWrite(t, filepath.Join(dir, "b", "child", "index.html"), "old")
			rec := &fakeRecorder{atomicWrites: atomic, stale: map[string]bool{"b": true}}
			w := NewWriter(dir)
			w.SetRecorder(rec)
			if err := w.WriteBytesPath("b", []byte("file now")); err != nil {
				t.Fatal(err)
			}
			assertFile(t, filepath.Join(dir, "b"), "file now")
			if strings.Join(rec.staleCalls, ",") != "b" {
				t.Fatalf("StalePath calls = %v", rec.staleCalls)
			}
			assertNoTempFiles(t, dir)
		})
		t.Run("dir blocks file, not stale", func(t *testing.T) {
			dir := t.TempDir()
			mustWrite(t, filepath.Join(dir, "b", "child", "index.html"), "old")
			rec := &fakeRecorder{atomicWrites: atomic}
			w := NewWriter(dir)
			w.SetRecorder(rec)
			if err := w.Write("b", "file now"); err == nil {
				t.Fatal("write over a non-stale directory succeeded")
			}
			assertFile(t, filepath.Join(dir, "b", "child", "index.html"), "old")
			assertNoTempFiles(t, dir)
		})
		t.Run("static copy over stale dir", func(t *testing.T) {
			src := t.TempDir()
			dir := t.TempDir()
			mustWrite(t, filepath.Join(src, "img"), "image")
			mustWrite(t, filepath.Join(dir, "img", "old.png"), "old")
			rec := &fakeRecorder{atomicWrites: atomic, stale: map[string]bool{"img": true}}
			w := NewWriter(dir)
			w.SetRecorder(rec)
			if err := w.CopyStatic(src, nil); err != nil {
				t.Fatal(err)
			}
			assertFile(t, filepath.Join(dir, "img"), "image")
			assertNoTempFiles(t, dir)
		})
		t.Run("dir cache stays consistent", func(t *testing.T) {
			dir := t.TempDir()
			rec := &fakeRecorder{atomicWrites: atomic, stale: map[string]bool{"b": true}}
			w := NewWriter(dir)
			w.SetRecorder(rec)
			// Caches publishDir/b/x, then turns b into a file, then back.
			if err := w.Write("b/x/index.html", "1"); err != nil {
				t.Fatal(err)
			}
			if err := w.Write("b", "2"); err != nil {
				t.Fatal(err)
			}
			if err := w.Write("b/x/index.html", "3"); err != nil {
				t.Fatal(err)
			}
			assertFile(t, filepath.Join(dir, "b", "x", "index.html"), "3")
		})
	})
}

func TestWriterDuplicatePathLastWriteWins(t *testing.T) {
	forEachAtomic(t, func(t *testing.T, atomic bool) {
		dir := t.TempDir()
		w := NewWriter(dir)
		w.SetRecorder(&fakeRecorder{atomicWrites: atomic})
		if err := w.Write("dup/index.html", "first, longer content"); err != nil {
			t.Fatal(err)
		}
		if err := w.Write("dup/index.html", "second"); err != nil {
			t.Fatal(err)
		}
		assertFile(t, filepath.Join(dir, "dup", "index.html"), "second")
		if files, size := w.Stats(); files != 2 || size != int64(len("first, longer content")+len("second")) {
			t.Fatalf("Stats = %d, %d", files, size)
		}
		assertCounts(t, w, 2, 0)
	})
}

func TestWriterRecorderConcurrentWrites(t *testing.T) {
	forEachAtomic(t, func(t *testing.T, atomic bool) {
		dir := t.TempDir()
		skip := map[string]bool{}
		for i := 0; i < 64; i += 4 {
			skip[fmt.Sprintf("p/%d/index.html", i)] = false
		}
		rec := &fakeRecorder{atomicWrites: atomic, coreWrite: skip}
		w := NewWriter(dir)
		w.SetRecorder(rec)
		var wg sync.WaitGroup
		for i := 0; i < 64; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				rel := fmt.Sprintf("p/%d/index.html", i)
				var err error
				switch i % 3 {
				case 0:
					err = w.Write(rel, rel)
				case 1:
					err = w.WriteBytes(rel, []byte(rel))
				default:
					err = w.WriteBytesPath(rel, []byte(rel))
				}
				if err != nil {
					t.Error(err)
				}
			}(i)
		}
		wg.Wait()
		if got := len(rec.corePaths()); got != 64 {
			t.Fatalf("CheckCore calls = %d", got)
		}
		assertCounts(t, w, 48, 16)
		if files, _ := w.Stats(); files != 64 {
			t.Fatalf("Stats files = %d", files)
		}
		assertNoTempFiles(t, dir)
	})
}

func TestWriterConcurrentWritesUnderStaleFile(t *testing.T) {
	forEachAtomic(t, func(t *testing.T, atomic bool) {
		dir := t.TempDir()
		mustWrite(t, filepath.Join(dir, "docs"), "stale file")
		rec := &fakeRecorder{atomicWrites: atomic, stale: map[string]bool{"docs": true}}
		w := NewWriter(dir)
		w.SetRecorder(rec)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < 16; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				rel := fmt.Sprintf("docs/%d/index.html", i)
				if err := w.Write(rel, rel); err != nil {
					t.Errorf("Write(%s): %v", rel, err)
				}
			}(i)
		}
		close(start)
		wg.Wait()
		for i := 0; i < 16; i++ {
			rel := fmt.Sprintf("docs/%d/index.html", i)
			assertFile(t, filepath.Join(dir, filepath.FromSlash(rel)), rel)
		}
		assertCounts(t, w, 16, 0)
		assertNoTempFiles(t, dir)
	})
}

// TestWriterCountsFailuresWithRecorder: a write that fails after the
// recorder was consulted must be visible to the caller, which then refuses
// to save the record. Without a recorder nothing is counted.
func TestWriterCountsFailuresWithRecorder(t *testing.T) {
	entries := []struct {
		name string
		emit func(w *Writer, src string) error
	}{
		{"Write", func(w *Writer, _ string) error { return w.Write("a/index.html", "<p>x</p>") }},
		{"WriteBytes", func(w *Writer, _ string) error { return w.WriteBytes("a/index.html", []byte("x")) }},
		{"WriteBytesPath", func(w *Writer, _ string) error { return w.WriteBytesPath("a/index.html", []byte("x")) }},
		{"CopyStatic", func(w *Writer, src string) error { return w.CopyStatic(src, nil) }},
	}
	for _, e := range entries {
		for _, withRecorder := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/recorder=%v", e.name, withRecorder), func(t *testing.T) {
				src := t.TempDir()
				mustWrite(t, filepath.Join(src, "a", "index.html"), "x")
				dst := t.TempDir()
				// A non-empty directory where the file must go: the write
				// fails, and the recorder does not call it stale.
				mustWrite(t, filepath.Join(dst, "a", "index.html", "keep.txt"), "keep")

				w := NewWriter(dst)
				want := 0
				if withRecorder {
					w.SetRecorder(&fakeRecorder{})
					want = 1
				}
				if err := e.emit(w, src); err == nil {
					t.Fatal("expected the write to fail")
				}
				if got := w.Failures(); got != want {
					t.Fatalf("Failures() = %d, want %d", got, want)
				}
			})
		}
	}
}
