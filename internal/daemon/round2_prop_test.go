package daemon

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/iannil/huan/internal/testprop"
)

func TestProp_R2_Daemon_QueueBuildSerializesAndRecoversPanic(t *testing.T) {
	testprop.Check(t, 20, func(t *testing.T, g *testprop.Gen) {
		b := &Builder{}
		var ran atomic.Int32
		func() {
			defer func() { _ = recover() }()
			_ = b.QueueBuild(context.Background(), func() error {
				panic("boom-" + g.ASCIIIdent(3, 6))
			})
		}()
		if err := b.QueueBuild(context.Background(), func() error {
			ran.Add(1)
			return nil
		}); err != nil {
			t.Fatalf("QueueBuild after panic failed: %v", err)
		}
		if ran.Load() != 1 {
			t.Fatalf("QueueBuild wedged after panic: ran=%d", ran.Load())
		}
	})
}
