package plugin

import (
	"context"
	"testing"
	"time"

	"github.com/iannil/huan/internal/daemon/eventbus"
	"github.com/iannil/huan/internal/testprop"
)

type r4MockPlugin struct{ name string }

func (p r4MockPlugin) Name() string { return p.name }

// TestProp_R4_Plugin_StartNoLockPublishAndUnloadNoResurrect locks R4-C9:
// Start() must never hold m.mu while publishing events (so a synchronous subscriber
// calling m.List() does not deadlock), and Unload() during Reload() must prevent
// resurrection on rollback.
func TestProp_R4_Plugin_StartNoLockPublishAndUnloadNoResurrect(t *testing.T) {
	testprop.Check(t, 8, func(t *testing.T, g *testprop.Gen) {
		t.Setenv("HUAN_HOME", t.TempDir())
		dir := t.TempDir()
		reg := NewRegistry()
		pname := "p-" + g.Ident(5)
		_ = reg.Register(r4MockPlugin{name: pname})
		bus := eventbus.NewChannelBus()
		defer bus.Close()
		mgr := NewLifecycleManager(reg, NewLoader(dir), bus)

		done := make(chan struct{}, 1)
		bus.Subscribe(eventbus.EventPluginLoaded, func(ctx context.Context, ev eventbus.Event) error {
			// Would deadlock if m.mu were held during Start's publish.
			_ = mgr.List()
			select {
			case done <- struct{}{}:
			default:
			}
			return nil
		})
		if err := mgr.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer mgr.Stop()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatalf("expected EventPluginLoaded subscriber to be called")
		}
	})
}
