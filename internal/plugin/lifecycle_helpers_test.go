package plugin

import (
	"context"
	"sync"

	"github.com/iannil/huan/internal/daemon/eventbus"
)

type lifecycleTestPlugin struct{ name string }

func (p *lifecycleTestPlugin) Name() string { return p.name }

type testEventSubscriberPlugin struct {
	name     string
	events   []eventbus.EventType
	received []eventbus.Event
	mu       sync.Mutex
}

func (p *testEventSubscriberPlugin) Name() string                           { return p.name }
func (p *testEventSubscriberPlugin) SubscribedEvents() []eventbus.EventType { return p.events }
func (p *testEventSubscriberPlugin) HandleEvent(_ context.Context, e eventbus.Event) error {
	p.mu.Lock()
	p.received = append(p.received, e)
	p.mu.Unlock()
	return nil
}
func (p *testEventSubscriberPlugin) ReceivedCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.received)
}

type testMetadataPlugin struct {
	lifecycleTestPlugin
	meta PluginMeta
}

func (p *testMetadataPlugin) PluginMetadata() PluginMeta { return p.meta }
