package sse

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/iannil/huan/internal/daemon/eventbus"
)

const (
	clientBufferSize  = 16
	maxClients        = 1000
	heartbeatInterval = 15 * time.Second
)

type (
	Event struct {
		Type string
		Data any
		raw  bool
	}
	SSEHub struct {
		mu      sync.RWMutex
		clients map[chan Event]struct{}
		done    chan struct{}
		closed  bool
		logf    func(format string, args ...any)
	}
)

func NewSSEHub(logf func(string, ...any)) *SSEHub {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	return &SSEHub{clients: map[chan Event]struct{}{}, done: make(chan struct{}), logf: logf}
}
func (h *SSEHub) Close() {
	h.mu.Lock()
	if !h.closed {
		h.closed = true
		close(h.done)
	}
	h.mu.Unlock()
}
func (h *SSEHub) registerClient() chan Event {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || len(h.clients) >= maxClients {
		return nil
	}
	ch := make(chan Event, clientBufferSize)
	h.clients[ch] = struct{}{}
	return ch
}
func (h *SSEHub) unregisterClient(ch chan Event)                   { h.mu.Lock(); delete(h.clients, ch); h.mu.Unlock() }
func (h *SSEHub) ClientCount() int                                 { h.mu.RLock(); defer h.mu.RUnlock(); return len(h.clients) }
func (h *SSEHub) broadcastRaw(line string)                         { h.Broadcast(Event{Data: line, raw: true}) }
func (h *SSEHub) Start(ctx context.Context)                        { go h.startHeartbeat(ctx) }
func (h *SSEHub) ServeHTTP(w http.ResponseWriter, r *http.Request) { h.HandleSubscribe(w, r) }
func (h *SSEHub) Broadcast(event Event) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for ch := range h.clients {
		select {
		case ch <- event:
		default:
			h.logf("sse: client buffer full, dropping event %q", event.Type)
		}
	}
}
func (h *SSEHub) startHeartbeat(ctx context.Context) {
	ticker := time.NewTicker(heartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			h.broadcastRaw(":heartbeat\n\n")
		}
	}
}
func encodeEvent(ev Event) (string, error) {
	if ev.raw {
		if s, ok := ev.Data.(string); ok {
			return s, nil
		}
	}
	data, err := json.Marshal(ev.Data)
	if err != nil {
		return "", fmt.Errorf("sse: marshal event data: %w", err)
	}
	if ev.Type == "" {
		return fmt.Sprintf("data: %s\n\n", data), nil
	}
	return fmt.Sprintf("event: %s\ndata: %s\n\n", ev.Type, data), nil
}
func (h *SSEHub) SubscribeBus(bus eventbus.EventBus) {
	for _, et := range []eventbus.EventType{eventbus.EventBuildCompleted, eventbus.EventBuildFailed, eventbus.EventContentChanged, eventbus.EventPluginLoaded, eventbus.EventPluginUnloaded} {
		bus.Subscribe(et, func(_ context.Context, ev eventbus.Event) error {
			h.Broadcast(Event{ev.Type.String(), ev.Payload, false})
			return nil
		})
	}
}
func (h *SSEHub) HandleSubscribe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	ch := h.registerClient()
	if ch == nil {
		http.Error(w, "too many connections", http.StatusServiceUnavailable)
		return
	}
	defer h.unregisterClient(ch)
	for k, v := range map[string]string{"Content-Type": "text/event-stream", "Cache-Control": "no-cache", "Connection": "keep-alive", "X-Accel-Buffering": "no"} {
		w.Header().Set(k, v)
	}
	w.WriteHeader(http.StatusOK)
	flusher.Flush()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-h.done:
			return
		case ev, ok := <-ch:
			if !ok {
				return
			}
			if line, err := encodeEvent(ev); err != nil {
				h.logf("sse: encode error: %v", err)
			} else if _, err := fmt.Fprint(w, line); err != nil {
				return
			} else {
				flusher.Flush()
			}
		}
	}
}
