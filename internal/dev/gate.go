package dev

import (
	"context"
	"fmt"
	"html"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/iannil/huan/internal/build"
)

// gateState is the state of a Gate.
type gateState int

const (
	gateOpen     gateState = iota // the served output is the latest build
	gateClosed                    // a rebuild is pending or running
	gateFailed                    // the latest rebuild failed
	gateShutdown                  // terminal: the dev server is shutting down
)

// Gate holds back site requests while a rebuild is pending or running, so a
// browser never reads the old output, or a mix of old and new files, once a
// change is known. Every Dirty starts a new generation; only the rebuild that
// started in the current generation can open or fail the gate.
//
// Waiting uses one channel that is closed and replaced on every state change,
// guarded by mu; nothing polls.
type Gate struct {
	maxWait time.Duration

	mu            sync.Mutex
	state         gateState
	gen           uint64
	err           error
	changed       chan struct{}
	liveReloadURL string
}

// NewGate returns an open gate. Requests wait at most maxWait for a rebuild.
func NewGate(maxWait time.Duration) *Gate {
	return &Gate{maxWait: maxWait, changed: make(chan struct{})}
}

// SetLiveReloadURL sets the LiveReload WebSocket URL whose client script the
// HTML 503 pages include, so the browser reloads once a rebuild succeeds.
// "" (the default) leaves the script out.
func (g *Gate) SetLiveReloadURL(wsURL string) {
	g.mu.Lock()
	g.liveReloadURL = wsURL
	g.mu.Unlock()
}

// Dirty closes the gate and returns a new generation. Safe to call repeatedly.
// After Close it only returns the current generation.
func (g *Gate) Dirty() uint64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.state == gateShutdown {
		return g.gen
	}
	g.gen++
	g.state, g.err = gateClosed, nil
	g.notifyLocked()
	return g.gen
}

// Generation returns the current generation.
func (g *Gate) Generation() uint64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.gen
}

// Open opens the gate only if no Dirty call happened after gen.
func (g *Gate) Open(gen uint64) (opened bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if gen != g.gen || g.state == gateShutdown {
		return false
	}
	g.state, g.err = gateOpen, nil
	g.notifyLocked()
	return true
}

// Fail keeps the gate closed for content and makes waiters return err. It
// does nothing when a Dirty call happened after gen: a newer rebuild is
// coming and the gate stays closed for it.
func (g *Gate) Fail(gen uint64, err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if gen != g.gen || g.state == gateShutdown {
		return
	}
	g.state, g.err = gateFailed, err
	g.notifyLocked()
}

// Close moves the gate to its terminal state: waiters are released into it,
// every later site request gets 503 at once, and Dirty, Open and Fail do
// nothing. Call it before shutting the HTTP server down, whose Shutdown does
// not cancel request contexts. Safe to call more than once.
func (g *Gate) Close() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.state == gateShutdown {
		return
	}
	g.state, g.err = gateShutdown, nil
	g.notifyLocked()
}

// notifyLocked wakes every waiter. The caller holds mu.
func (g *Gate) notifyLocked() {
	close(g.changed)
	g.changed = make(chan struct{})
}

// gateOutcome is how a request's wait ended.
type gateOutcome int

const (
	outcomeOpen gateOutcome = iota
	outcomeFailed
	outcomeTimeout
	outcomeCanceled
	outcomeShutdown
)

// wait blocks until the gate is open or failed, ctx is done or maxWait
// elapses. A wake into a newer closed generation keeps waiting within the
// same maxWait budget.
func (g *Gate) wait(ctx context.Context) (gateOutcome, error) {
	g.mu.Lock()
	state, err, changed := g.state, g.err, g.changed
	g.mu.Unlock()
	switch state {
	case gateOpen:
		return outcomeOpen, nil
	case gateFailed:
		return outcomeFailed, err
	case gateShutdown:
		return outcomeShutdown, nil
	}
	timer := time.NewTimer(g.maxWait)
	defer timer.Stop()
	for {
		select {
		case <-changed:
		case <-ctx.Done():
			return outcomeCanceled, ctx.Err()
		case <-timer.C:
			return outcomeTimeout, nil
		}
		g.mu.Lock()
		state, err, changed = g.state, g.err, g.changed
		g.mu.Unlock()
		switch state {
		case gateOpen:
			return outcomeOpen, nil
		case gateFailed:
			return outcomeFailed, err
		case gateShutdown:
			return outcomeShutdown, nil
		}
	}
}

// Middleware blocks requests while the gate is closed. bypass returns true
// for requests that must never wait (/admin, its API, the LiveReload endpoint).
func (g *Gate) Middleware(next http.Handler, bypass func(*http.Request) bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if bypass != nil && bypass(r) {
			next.ServeHTTP(w, r)
			return
		}
		outcome, err := g.wait(r.Context())
		switch outcome {
		case outcomeOpen:
			next.ServeHTTP(w, r)
		case outcomeFailed:
			msg := "rebuild failed"
			if err != nil {
				msg = "rebuild failed: " + err.Error()
			}
			g.serveUnavailable(w, r, "Rebuild failed", msg)
		case outcomeTimeout:
			g.serveUnavailable(w, r, "Rebuilding", "rebuild in progress, retry shortly")
		case outcomeShutdown:
			g.serveUnavailable(w, r, "Shutting down", "dev server is shutting down")
		case outcomeCanceled:
			// The client went away; nothing is written.
		}
	})
}

// serveUnavailable writes a 503 that no cache keeps. HTML requests get a
// page with the LiveReload client, so the browser recovers by itself once a
// rebuild succeeds; other requests get plain text.
func (g *Gate) serveUnavailable(w http.ResponseWriter, r *http.Request, title, msg string) {
	g.mu.Lock()
	lrURL := g.liveReloadURL
	g.mu.Unlock()
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Retry-After", "1")
	if !strings.Contains(r.Header.Get("Accept"), "text/html") {
		h.Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprintf(w, "huan dev: %s\n", msg)
		return
	}
	page := "<!DOCTYPE html><html><head><meta charset=\"utf-8\"><title>" + html.EscapeString(title) +
		"</title></head><body><h1>" + html.EscapeString(title) + "</h1><pre>huan dev: " +
		html.EscapeString(msg) + "</pre><p>This page reloads when the next rebuild succeeds.</p></body></html>\n"
	if lrURL != "" {
		page = build.InjectLiveReload(page, lrURL)
	}
	h.Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusServiceUnavailable)
	_, _ = w.Write([]byte(page))
}
