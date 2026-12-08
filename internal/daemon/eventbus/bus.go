package eventbus

import (
	"context"
	"fmt"
	"log"
	"sync"
	"time"
)

const handlerTimeout = 30 * time.Second

type (
	EventType int
	Event     struct {
		Type      EventType
		Timestamp time.Time
		Payload   any
	}
	Handler  func(ctx context.Context, event Event) error
	EventBus interface {
		Publish(ctx context.Context, event Event) error
		Subscribe(eventType EventType, handler Handler) string
		Unsubscribe(eventType EventType, handlerID string)
		Close() error
	}
	handlerEntry struct {
		id      string
		handler Handler
	}
	ChannelBus struct {
		mu       sync.RWMutex
		handlers map[EventType][]handlerEntry
		closed   bool
		seq      uint64
		logf     func(format string, args ...any)
	}
)

const (
	EventContentChanged EventType = iota
	EventCacheUpdated
	EventBuildStarted
	EventBuildCompleted
	EventBuildFailed
	EventServerStart
	EventServerShutdown
	EventPluginLoaded EventType = iota + 10
	EventPluginUnloaded
	EventPluginReloaded
	EventPluginError
)

var eventTypeNames = map[EventType]string{
	EventContentChanged: "content_changed", EventCacheUpdated: "cache_updated", EventBuildStarted: "build_started",
	EventBuildCompleted: "build_completed", EventBuildFailed: "build_failed", EventServerStart: "server_start",
	EventServerShutdown: "server_shutdown", EventPluginLoaded: "plugin_loaded", EventPluginUnloaded: "plugin_unloaded",
	EventPluginReloaded: "plugin_reloaded", EventPluginError: "plugin_error",
}

func (et EventType) String() string {
	if s, ok := eventTypeNames[et]; ok {
		return s
	}
	return "unknown"
}
func NewChannelBus() *ChannelBus {
	return &ChannelBus{handlers: make(map[EventType][]handlerEntry), logf: log.Printf}
}
func (b *ChannelBus) Publish(ctx context.Context, event Event) error {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.closed {
		return fmt.Errorf("eventbus: closed")
	}
	for _, entry := range b.handlers[event.Type] {
		h, id := entry.handler, entry.id
		go func() {
			defer func() {
				if r := recover(); r != nil {
					b.logf("eventbus: handler %s panicked: %v", id, r)
				}
			}()
			hctx, cancel := context.WithTimeout(ctx, handlerTimeout)
			defer cancel()
			if err := h(hctx, event); err != nil {
				b.logf("eventbus: handler %s error: %v", id, err)
			}
		}()
	}
	return nil
}
func (b *ChannelBus) Subscribe(eventType EventType, handler Handler) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.handlers == nil {
		b.handlers = make(map[EventType][]handlerEntry)
	}
	b.seq++
	id := fmt.Sprintf("h%d", b.seq)
	b.handlers[eventType] = append(b.handlers[eventType], handlerEntry{id, handler})
	return id
}
func (b *ChannelBus) Unsubscribe(eventType EventType, handlerID string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	entries := b.handlers[eventType]
	for i, e := range entries {
		if e.id == handlerID {
			b.handlers[eventType] = append(entries[:i], entries[i+1:]...)
			return
		}
	}
}
func (b *ChannelBus) Close() error {
	b.mu.Lock()
	b.closed, b.handlers = true, nil
	b.mu.Unlock()
	return nil
}
