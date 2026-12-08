package output

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/iannil/huan/internal/testprop"
)

type propStaleRecorder struct {
	mu    sync.Mutex
	stale map[string]bool
}

func (r *propStaleRecorder) CheckCore(string, [32]byte) bool { return true }
func (r *propStaleRecorder) CheckStatic(string, int64, int64, func() ([32]byte, error)) (bool, error) {
	return true, nil
}
func (r *propStaleRecorder) Atomic() bool { return true }
func (r *propStaleRecorder) StalePath(rel string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stale[rel]
}
func (r *propStaleRecorder) WriteFailed(string) {}

// Property for fix commit: 21b9141 (serialize stale-path recovery across concurrent writers).
func TestProp_WriterConcurrentStaleFileRecovery(t *testing.T) {
	testprop.Check(t, 25, func(t *testing.T, g *testprop.Gen) {
		pub := t.TempDir()
		dirName := g.ASCIIIdent(3, 8)
		// Pre-populate a stale regular file blocking directory `dirName`.
		if err := os.WriteFile(filepath.Join(pub, dirName), []byte("old-file"), 0o644); err != nil {
			t.Fatal(err)
		}
		w := NewWriter(pub)
		w.SetRecorder(&propStaleRecorder{stale: map[string]bool{dirName: true}})

		nWriters := g.IntRange(2, 8)
		var wg sync.WaitGroup
		errs := make(chan error, nWriters)
		for i := 0; i < nWriters; i++ {
			rel := fmt.Sprintf("%s/page-%d/index.html", dirName, i)
			body := fmt.Sprintf("<p>%s-%d</p>", g.Word(3, 10), i)
			wg.Add(1)
			go func(rel, body string) {
				defer wg.Done()
				if err := w.Write(rel, body); err != nil {
					errs <- err
				}
			}(rel, body)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatalf("concurrent stale-file recovery failed: %v", err)
		}
		for i := 0; i < nWriters; i++ {
			full := filepath.Join(pub, dirName, fmt.Sprintf("page-%d", i), "index.html")
			if _, err := os.Stat(full); err != nil {
				t.Fatalf("missing concurrently written file %s: %v", full, err)
			}
		}
	})
}
