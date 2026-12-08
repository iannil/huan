package dev

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iannil/huan/internal/testprop"
)

// Property for fix commits: febb661, 038501b (gate never opens on stale generation;
// Close always unblocks waiters; failed rebuild returns 503).
func TestProp_GateStaleGenerationAndShutdownRelease(t *testing.T) {
	testprop.Check(t, 50, func(t *testing.T, g *testprop.Gen) {
		gate := NewGate(2 * time.Second)

		// Advance generation N times; opening any earlier generation MUST return false.
		nDirty := g.IntRange(2, 8)
		gens := make([]uint64, nDirty)
		for i := 0; i < nDirty; i++ {
			gens[i] = gate.Dirty()
		}
		latest := gens[nDirty-1]
		for i := 0; i < nDirty-1; i++ {
			if gate.Open(gens[i]) {
				t.Fatalf("gate opened on stale generation %d (latest=%d)", gens[i], latest)
			}
		}

		if g.Bool() {
			// Opening with latest succeeds and middleware serves 200.
			if !gate.Open(latest) {
				t.Fatalf("gate failed to open on latest generation %d", latest)
			}
			h := gate.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
			}), nil)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("expected 200 when gate open, got %d", rec.Code)
			}
		} else if g.Bool() {
			// Fail with latest returns 503 to site requests.
			gate.Fail(latest, errors.New("boom"))
			h := gate.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
			}), nil)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("expected 503 after Fail, got %d", rec.Code)
			}
		} else {
			// Close() immediately unblocks concurrent waiters without waiting for maxWait (febb661).
			done := make(chan struct{})
			go func() {
				_, _ = gate.wait(context.Background())
				close(done)
			}()
			time.Sleep(2 * time.Millisecond)
			gate.Close()
			select {
			case <-done:
			case <-time.After(500 * time.Millisecond):
				t.Fatalf("waiter not released promptly after gate.Close()")
			}
		}
	})
}

// Property for fix commits: 103b4f9, 038501b (RebuildQueue serializes rebuilds and coalesces all paths).
func TestProp_RebuildQueueSerializesAndDeliversAllPaths(t *testing.T) {
	testprop.Check(t, 25, func(t *testing.T, g *testprop.Gen) {
		var inFlight atomic.Int32
		var maxConcurrency atomic.Int32
		var mu sync.Mutex
		seen := make(map[string]bool)

		q := NewRebuildQueue(func(paths []string) {
			cur := inFlight.Add(1)
			for {
				old := maxConcurrency.Load()
				if cur <= old || maxConcurrency.CompareAndSwap(old, cur) {
					break
				}
			}
			time.Sleep(time.Millisecond)
			mu.Lock()
			for _, p := range paths {
				seen[p] = true
			}
			mu.Unlock()
			inFlight.Add(-1)
		})

		n := g.IntRange(3, 15)
		expected := make([]string, n)
		var wg sync.WaitGroup
		for i := 0; i < n; i++ {
			p := fmt.Sprintf("content/posts/p-%d-%s.md", i, g.ASCIIIdent(3, 6))
			expected[i] = p
			wg.Add(1)
			go func(path string) {
				defer wg.Done()
				q.Submit([]string{path})
			}(p)
		}
		wg.Wait()
		q.Close()
		q.Wait()

		if maxConcurrency.Load() > 1 {
			t.Fatalf("RebuildQueue ran concurrently: max=%d", maxConcurrency.Load())
		}
		for _, p := range expected {
			if !seen[p] {
				t.Fatalf("submitted path %s was lost by RebuildQueue", p)
			}
		}
	})
}

// Property for fix commits: 5ce3e61 (always watch dot-prefixed walk root),
// e9cd728 (ignore editor artifacts), f14b26e (custom 404 fallback behavior).
func TestProp_WatcherDotRootAndEditorArtifacts(t *testing.T) {
	testprop.Check(t, 30, func(t *testing.T, g *testprop.Gen) {
		base := t.TempDir()
		dotRoot := filepath.Join(base, "."+g.ASCIIIdent(3, 7))
		if err := os.MkdirAll(filepath.Join(dotRoot, "content"), 0o755); err != nil {
			t.Fatal(err)
		}
		w, err := NewWatcher(WatcherOptions{
			SourceDir: dotRoot,
			Debounce:  10 * time.Millisecond,
			OnChanges: func([]string) {},
		})
		if err != nil {
			t.Fatalf("NewWatcher on dot-prefixed root %s: %v", dotRoot, err)
		}
		defer w.fsw.Close()

		// Dot-prefixed root itself must be in watched list (5ce3e61).
		watched := w.fsw.WatchList()
		foundRoot := false
		for _, p := range watched {
			if p == dotRoot || filepath.Clean(p) == filepath.Clean(dotRoot) {
				foundRoot = true
				break
			}
		}
		if !foundRoot {
			t.Fatalf("dot-prefixed root %s was not watched; list=%v", dotRoot, watched)
		}

		// Editor artifacts must always be ignored (e9cd728).
		stem := g.ASCIIIdent(3, 8)
		for _, artifact := range []string{
			filepath.Join(dotRoot, stem+".md.swp"),
			filepath.Join(dotRoot, stem+".md~"),
			filepath.Join(dotRoot, "#"+stem+".md#"),
			filepath.Join(dotRoot, ".#"+stem+".md"),
		} {
			if !w.isIgnored(artifact) {
				t.Fatalf("editor artifact %s was not ignored", artifact)
			}
		}
	})
}
