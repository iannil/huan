package dev

import (
	"sync/atomic"
	"testing"

	"github.com/iannil/huan/internal/testprop"
)

func TestProp_R2_RebuildQueue_PanicRecoveryNeverDeadlocks(t *testing.T) {
	testprop.Check(t, 25, func(t *testing.T, g *testprop.Gen) {
		var ran atomic.Int32
		shouldPanic := true
		q := NewRebuildQueue(func(paths []string) {
			if shouldPanic {
				shouldPanic = false
				panic("simulated rebuild panic " + g.ASCIIIdent(3, 6))
			}
			ran.Add(1)
		})
		func() {
			defer func() { _ = recover() }()
			q.Submit([]string{"content/a.md"})
		}()
		q.Submit([]string{"content/b.md"})
		q.Wait()
		if ran.Load() != 1 {
			t.Fatalf("queue wedged after panic: ran=%d, want 1", ran.Load())
		}
	})
}
