package dev

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestWatcherDeliversCompleteUniqueBurst(t *testing.T) {
	changes := make(chan []string, 2)
	var legacy atomic.Int32
	w, err := NewWatcher(WatcherOptions{
		SourceDir: t.TempDir(), Debounce: 20 * time.Millisecond,
		OnChange:  func() { legacy.Add(1) },
		OnChanges: func(paths []string) { changes <- paths },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer w.fsw.Close()
	want := []string{"a.md", "b.md", "c.md", "d.md", "e.md", "f.md", "g.md"}
	for _, path := range want {
		w.schedule(path)
		w.schedule(path)
	}
	select {
	case got := <-changes:
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("paths = %v, want %v", got, want)
		}
	case <-time.After(time.Second):
		t.Fatal("no changes delivered")
	}
	if legacy.Load() != 0 {
		t.Fatal("legacy callback called when OnChanges is configured")
	}
}

func TestWatcherCancelDiscardsPendingCallback(t *testing.T) {
	called := make(chan struct{}, 1)
	w, err := NewWatcher(WatcherOptions{
		SourceDir: t.TempDir(), Debounce: 50 * time.Millisecond,
		OnChange: func() { called <- struct{}{} },
	})
	if err != nil {
		t.Fatal(err)
	}
	w.schedule("pending.md")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := w.Run(ctx); err != context.Canceled {
		t.Fatalf("Run = %v", err)
	}
	select {
	case <-called:
		t.Fatal("callback fired after cancellation")
	case <-time.After(100 * time.Millisecond):
	}
}

func TestWatcherFiresOnChange(t *testing.T) {
	dir, err := os.MkdirTemp("", "huan-watch-test-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)

	var calls int32
	w, err := NewWatcher(WatcherOptions{
		SourceDir: dir,
		Debounce:  50 * time.Millisecond,
		OnChange: func() {
			atomic.AddInt32(&calls, 1)
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Run(ctx) //nolint:errcheck

	// Give watcher time to install hooks
	time.Sleep(100 * time.Millisecond)

	// Write a file
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Wait for debounce + processing
	time.Sleep(300 * time.Millisecond)

	if got := atomic.LoadInt32(&calls); got < 1 {
		t.Errorf("OnChange called %d times, want >= 1", got)
	}
}

func TestWatcherDebouncesBursts(t *testing.T) {
	dir, err := os.MkdirTemp("", "huan-watch-test-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)

	var calls int32
	w, err := NewWatcher(WatcherOptions{
		SourceDir: dir,
		Debounce:  100 * time.Millisecond,
		OnChange: func() {
			atomic.AddInt32(&calls, 1)
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Run(ctx) //nolint:errcheck

	time.Sleep(100 * time.Millisecond)

	// 5 rapid writes to the same file
	for i := 0; i < 5; i++ {
		_ = os.WriteFile(filepath.Join(dir, "burst.txt"), []byte("x"), 0o644)
		time.Sleep(5 * time.Millisecond)
	}

	// Wait past debounce
	time.Sleep(400 * time.Millisecond)

	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("OnChange called %d times, want exactly 1 (after debounce)", got)
	}
}

func TestWatcherIgnoresHiddenFiles(t *testing.T) {
	dir, err := os.MkdirTemp("", "huan-watch-test-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)

	var calls int32
	w, err := NewWatcher(WatcherOptions{
		SourceDir: dir,
		Debounce:  50 * time.Millisecond,
		OnChange: func() {
			atomic.AddInt32(&calls, 1)
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Run(ctx) //nolint:errcheck

	time.Sleep(100 * time.Millisecond)

	// Write a hidden file — should be ignored
	_ = os.WriteFile(filepath.Join(dir, ".hidden"), []byte("x"), 0o644)

	time.Sleep(300 * time.Millisecond)

	if got := atomic.LoadInt32(&calls); got != 0 {
		t.Errorf("OnChange called %d times for hidden file, want 0", got)
	}
}

func TestWatcherIgnoresEditorArtifacts(t *testing.T) {
	dir, err := os.MkdirTemp("", "huan-watch-test-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)

	var calls int32
	w, err := NewWatcher(WatcherOptions{
		SourceDir: dir,
		Debounce:  50 * time.Millisecond,
		OnChange: func() {
			atomic.AddInt32(&calls, 1)
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Run(ctx) //nolint:errcheck

	time.Sleep(100 * time.Millisecond)

	// Editor temp/swap/backup files — all should be ignored
	artifacts := []string{
		"post.md.swp",  // vim swap
		"post.md.swo",  // vim swap (overflow)
		"post.md~",     // vim/emacs backup
		"post.md.orig", // merge backup
		"4913",         // vim's write-test probe
		".#post.md",    // emacs lock (also caught by dotfile rule)
		"#post.md#",    // emacs auto-save
	}
	for _, name := range artifacts {
		_ = os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644)
	}

	time.Sleep(300 * time.Millisecond)

	if got := atomic.LoadInt32(&calls); got != 0 {
		t.Errorf("OnChange called %d times for editor artifacts, want 0", got)
	}
}

func TestWatcherAddsNewSubdirectories(t *testing.T) {
	dir, err := os.MkdirTemp("", "huan-watch-test-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)

	var calls int32
	w, err := NewWatcher(WatcherOptions{
		SourceDir: dir,
		Debounce:  50 * time.Millisecond,
		OnChange: func() {
			atomic.AddInt32(&calls, 1)
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Run(ctx) //nolint:errcheck

	time.Sleep(100 * time.Millisecond)

	// Create a new subdirectory then write a file inside it
	subdir := filepath.Join(dir, "newdir")
	if err := os.Mkdir(subdir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Give watcher time to detect the new dir and add it
	time.Sleep(100 * time.Millisecond)
	if err := os.WriteFile(filepath.Join(subdir, "inside.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	time.Sleep(300 * time.Millisecond)

	if got := atomic.LoadInt32(&calls); got < 1 {
		t.Errorf("OnChange called %d times, want >= 1 (should detect file in new subdir)", got)
	}
}

// TestWatcherRelativeSourceDir reproduces `huan dev`'s default invocation,
// where --source defaults to ".". The walk root itself must be watched even
// though its base name starts with a dot.
func TestWatcherRelativeSourceDir(t *testing.T) {
	dir := t.TempDir()
	oldWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(oldWd) }()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}

	var calls int32
	w, err := NewWatcher(WatcherOptions{
		SourceDir: ".",
		Debounce:  50 * time.Millisecond,
		OnChange: func() {
			atomic.AddInt32(&calls, 1)
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Run(ctx) //nolint:errcheck

	time.Sleep(100 * time.Millisecond)

	if err := os.WriteFile("a.txt", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	time.Sleep(300 * time.Millisecond)

	if got := atomic.LoadInt32(&calls); got < 1 {
		t.Errorf("OnChange called %d times with relative source dir, want >= 1", got)
	}
}

func TestWatcherIgnoresConfiguredDirs(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}

	var calls int32
	w, err := NewWatcher(WatcherOptions{
		SourceDir:  dir,
		Debounce:   50 * time.Millisecond,
		IgnoreDirs: []string{"docs"},
		OnChange: func() {
			atomic.AddInt32(&calls, 1)
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Run(ctx) //nolint:errcheck

	time.Sleep(100 * time.Millisecond)

	// Writes inside the ignored dir must not trigger a rebuild
	_ = os.WriteFile(filepath.Join(dir, "docs", "index.html"), []byte("x"), 0o644)
	time.Sleep(300 * time.Millisecond)
	if got := atomic.LoadInt32(&calls); got != 0 {
		t.Errorf("OnChange called %d times for ignored dir, want 0", got)
	}

	// Writes outside it still trigger
	_ = os.WriteFile(filepath.Join(dir, "a.txt"), []byte("x"), 0o644)
	time.Sleep(300 * time.Millisecond)
	if got := atomic.LoadInt32(&calls); got < 1 {
		t.Errorf("OnChange called %d times for normal file, want >= 1", got)
	}
}

func TestWatcherIgnoresChmodOnlyEvents(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "post.md")
	if err := os.WriteFile(target, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	var calls int32
	w, err := NewWatcher(WatcherOptions{
		SourceDir: dir,
		Debounce:  50 * time.Millisecond,
		OnChange: func() {
			atomic.AddInt32(&calls, 1)
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Run(ctx) //nolint:errcheck

	time.Sleep(100 * time.Millisecond)

	if err := os.Chmod(target, 0o600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	if got := atomic.LoadInt32(&calls); got != 0 {
		t.Errorf("OnChange called %d times for chmod-only event, want 0", got)
	}
}

func TestWatcherLogsChangedPaths(t *testing.T) {
	dir := t.TempDir()

	var calls int32
	logs := make(chan string, 4)
	w, err := NewWatcher(WatcherOptions{
		SourceDir: dir,
		Debounce:  50 * time.Millisecond,
		OnChange: func() {
			atomic.AddInt32(&calls, 1)
		},
		Logf: func(format string, args ...any) {
			logs <- fmt.Sprintf(format, args...)
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Run(ctx) //nolint:errcheck

	time.Sleep(100 * time.Millisecond)

	target := filepath.Join(dir, "post.md")
	if err := os.WriteFile(target, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	time.Sleep(300 * time.Millisecond)

	if got := atomic.LoadInt32(&calls); got < 1 {
		t.Fatalf("OnChange called %d times, want >= 1", got)
	}
	select {
	case msg := <-logs:
		if !strings.Contains(msg, "post.md") {
			t.Errorf("log %q does not mention changed path %q", msg, target)
		}
	default:
		t.Error("no changed-path log emitted")
	}
}

func TestWatcherCallsOnDirtyBeforeDebounce(t *testing.T) {
	dir := t.TempDir()
	const debounce = 200 * time.Millisecond
	var (
		mu        sync.Mutex
		log       []string // "dirty" / "changes", in call order
		firstAt   time.Time
		changesAt time.Time
	)
	logged := func() (dirty int, changes bool) {
		mu.Lock()
		defer mu.Unlock()
		for _, k := range log {
			if k == "dirty" {
				dirty++
			} else {
				changes = true
			}
		}
		return dirty, changes
	}
	w, err := NewWatcher(WatcherOptions{
		SourceDir: dir,
		Debounce:  debounce,
		OnDirty: func() {
			mu.Lock()
			if firstAt.IsZero() {
				firstAt = time.Now()
			}
			log = append(log, "dirty")
			mu.Unlock()
		},
		OnChanges: func([]string) {
			mu.Lock()
			if changesAt.IsZero() {
				changesAt = time.Now()
			}
			log = append(log, "changes")
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Run(ctx) //nolint:errcheck

	waitFor := func(what string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for !cond() {
			if time.Now().After(deadline) {
				mu.Lock()
				got := append([]string(nil), log...)
				mu.Unlock()
				t.Fatalf("timed out waiting for %s; log %v", what, got)
			}
			time.Sleep(2 * time.Millisecond)
		}
	}

	page := filepath.Join(dir, "page.md")
	if err := os.WriteFile(page, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitFor("first OnDirty", func() bool { n, _ := logged(); return n > 0 })
	// Let the first write's raw events settle, still well inside the burst.
	time.Sleep(20 * time.Millisecond)
	n1, delivered := logged()
	if delivered {
		t.Fatal("OnChanges before the debounce elapsed")
	}

	// A second write inside the same burst calls OnDirty again.
	if err := os.WriteFile(page, []byte("v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitFor("OnDirty for the second write", func() bool { n, _ := logged(); return n > n1 })
	if _, delivered := logged(); delivered {
		t.Fatal("burst delivered before the second write's OnDirty")
	}
	waitFor("OnChanges", func() bool { _, c := logged(); return c })

	mu.Lock()
	defer mu.Unlock()
	if log[0] != "dirty" {
		t.Fatalf("first callback %q, want dirty; log %v", log[0], log)
	}
	if gap := changesAt.Sub(firstAt); gap < debounce/2 {
		t.Fatalf("first OnDirty only %v before OnChanges, want at least %v", gap, debounce/2)
	}
}

// Dot directories are never watched, so this passes even without the
// IgnoreDirs entry; it proves writes under <source>/.huan never reach the
// callbacks, whichever rule catches them.
func TestWatcherIgnoresDotHuanDir(t *testing.T) {
	dir := t.TempDir()
	var dirty atomic.Int32
	changes := make(chan []string, 4)
	w, err := NewWatcher(WatcherOptions{
		SourceDir:  dir,
		Debounce:   50 * time.Millisecond,
		IgnoreDirs: []string{".huan"}, // as `huan dev` configures it
		OnDirty:    func() { dirty.Add(1) },
		OnChanges: func(paths []string) {
			select {
			case changes <- paths:
			default:
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Run(ctx) //nolint:errcheck

	snapDir := filepath.Join(dir, ".huan", "snapshots")
	if err := os.MkdirAll(snapDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(snapDir, "x"), []byte("snapshot"), 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case paths := <-changes:
		t.Fatalf("OnChanges(%v) for a write under .huan", paths)
	case <-time.After(200 * time.Millisecond):
	}
	if n := dirty.Load(); n != 0 {
		t.Fatalf("OnDirty called %d times for writes under .huan", n)
	}

	// The watcher still works: a content write is delivered without any
	// .huan path.
	if err := os.WriteFile(filepath.Join(dir, "page.md"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case paths := <-changes:
		for _, p := range paths {
			if strings.Contains(p, ".huan") {
				t.Fatalf("delivered ignored path %q", p)
			}
		}
	case <-time.After(3 * time.Second):
		t.Fatal("content write not delivered")
	}
	if dirty.Load() == 0 {
		t.Fatal("OnDirty not called for the content write")
	}
}
