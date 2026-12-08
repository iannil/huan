package output

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/iannil/huan/internal/testprop"
)

// Property: concurrent writes across sibling/nested paths inside publishDir are race-free and complete.
func TestProp_WriterConcurrentWrites(t *testing.T) {
	testprop.Check(t, 25, func(t *testing.T, g *testprop.Gen) {
		pub := t.TempDir()
		dirName := g.ASCIIIdent(3, 8)
		w := NewWriter(pub)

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
			t.Fatalf("concurrent write failed: %v", err)
		}
		for i := 0; i < nWriters; i++ {
			full := filepath.Join(pub, dirName, fmt.Sprintf("page-%d", i), "index.html")
			if _, err := os.Stat(full); err != nil {
				t.Fatalf("missing concurrently written file %s: %v", full, err)
			}
		}
	})
}
