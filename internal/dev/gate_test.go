package dev

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// gateResult is the recorded response of one gated request.
type gateResult struct {
	code int
	body string
	rec  *httptest.ResponseRecorder
}

// serveGated runs one request through g in the background and delivers the
// response on the returned channel.
func serveGated(g *Gate, next http.Handler, req *http.Request) <-chan gateResult {
	done := make(chan gateResult, 1)
	go func() {
		rec := httptest.NewRecorder()
		g.Middleware(next, isGateBypass).ServeHTTP(rec, req)
		done <- gateResult{code: rec.Code, body: rec.Body.String(), rec: rec}
	}()
	return done
}

func okHandler(body string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(body)) })
}

func assertStillBlocked(t *testing.T, done <-chan gateResult) {
	t.Helper()
	select {
	case res := <-done:
		t.Fatalf("request returned %d %q while the gate is closed", res.code, res.body)
	case <-time.After(50 * time.Millisecond):
	}
}

func awaitResult(t *testing.T, done <-chan gateResult) gateResult {
	t.Helper()
	select {
	case res := <-done:
		return res
	case <-time.After(2 * time.Second):
		t.Fatal("request still blocked")
		return gateResult{}
	}
}

func TestGateOpenByDefault(t *testing.T) {
	g := NewGate(time.Second)
	res := awaitResult(t, serveGated(g, okHandler("ok"), httptest.NewRequest("GET", "/", nil)))
	if res.code != http.StatusOK || res.body != "ok" {
		t.Fatalf("got %d %q", res.code, res.body)
	}
}

func TestGateBlocksUntilOpen(t *testing.T) {
	g := NewGate(5 * time.Second)
	var version atomic.Int32
	version.Store(1)
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if version.Load() == 2 {
			_, _ = w.Write([]byte("new"))
			return
		}
		_, _ = w.Write([]byte("old"))
	})
	gen := g.Dirty()
	done := serveGated(g, next, httptest.NewRequest("GET", "/", nil))
	assertStillBlocked(t, done)
	version.Store(2)
	if !g.Open(gen) {
		t.Fatal("Open returned false without a newer Dirty")
	}
	res := awaitResult(t, done)
	if res.code != http.StatusOK || res.body != "new" {
		t.Fatalf("got %d %q, want 200 \"new\"", res.code, res.body)
	}
}

// The dev rebuild flow: a rebuild calls Dirty() at its start, so it closes
// the gate even when it was open; an event arriving while it runs calls Dirty
// again, so its Open must fail and the request stay blocked until the next
// rebuild, which starts a newer generation, opens the gate.
func TestGateStaysClosedOnNewerDirty(t *testing.T) {
	g := NewGate(5 * time.Second)
	g0 := g.Dirty()  // the watcher reports a change
	gen := g.Dirty() // rebuild R1 starts
	if gen <= g0 || gen != g.Generation() {
		t.Fatalf("R1 generation = %d, want > %d and current", gen, g0)
	}
	done := serveGated(g, okHandler("ok"), httptest.NewRequest("GET", "/", nil))
	g2 := g.Dirty() // a later event while R1 runs
	if g2 == gen {
		t.Fatal("Dirty did not advance the generation")
	}
	if g.Open(gen) {
		t.Fatal("R1's Open opened the gate after a newer Dirty")
	}
	assertStillBlocked(t, done)
	g.Fail(gen, errors.New("stale failure"))
	assertStillBlocked(t, done)
	next := g.Dirty() // rebuild R2 starts
	if next <= g2 {
		t.Fatalf("R2 generation = %d, want > %d", next, g2)
	}
	if !g.Open(next) {
		t.Fatal("R2's Open returned false")
	}
	if res := awaitResult(t, done); res.code != http.StatusOK {
		t.Fatalf("got %d %q", res.code, res.body)
	}
}

// A rebuild that starts while the gate is open (its change was already
// served by an earlier rebuild) closes the gate before it writes in place.
func TestGateRebuildStartClosesOpenGate(t *testing.T) {
	g := NewGate(5 * time.Second)
	if !g.Open(g.Dirty()) {
		t.Fatal("Open returned false without a newer Dirty")
	}
	gen := g.Dirty() // the next rebuild starts
	done := serveGated(g, okHandler("ok"), httptest.NewRequest("GET", "/", nil))
	assertStillBlocked(t, done)
	if !g.Open(gen) {
		t.Fatal("Open returned false for the running rebuild")
	}
	if res := awaitResult(t, done); res.code != http.StatusOK {
		t.Fatalf("got %d %q", res.code, res.body)
	}
}

func TestGateFailReturns503WithError(t *testing.T) {
	g := NewGate(5 * time.Second)
	g.SetLiveReloadURL("ws://localhost:1313/livereload")
	gen := g.Dirty()

	htmlReq := httptest.NewRequest("GET", "/", nil)
	htmlReq.Header.Set("Accept", "text/html,application/xhtml+xml")
	waiting := serveGated(g, okHandler("ok"), htmlReq)
	assertStillBlocked(t, waiting)
	g.Fail(gen, errors.New("template <single.html> broken"))

	for name, res := range map[string]gateResult{
		"waiting": awaitResult(t, waiting),
		"after":   awaitResult(t, serveGated(g, okHandler("ok"), htmlReq.Clone(context.Background()))),
	} {
		if res.code != http.StatusServiceUnavailable {
			t.Fatalf("%s: status %d, want 503", name, res.code)
		}
		if got := res.rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Fatalf("%s: Cache-Control %q", name, got)
		}
		if got := res.rec.Header().Get("Retry-After"); got != "1" {
			t.Fatalf("%s: Retry-After %q", name, got)
		}
		if !strings.Contains(res.body, "template &lt;single.html&gt; broken") {
			t.Fatalf("%s: body lacks the escaped error: %q", name, res.body)
		}
		if !strings.Contains(res.body, "livereload.js") {
			t.Fatalf("%s: HTML body lacks the LiveReload script: %q", name, res.body)
		}
	}

	plain := awaitResult(t, serveGated(g, okHandler("ok"), httptest.NewRequest("GET", "/style.css", nil)))
	if plain.code != http.StatusServiceUnavailable || !strings.Contains(plain.body, "template <single.html> broken") {
		t.Fatalf("plain: got %d %q", plain.code, plain.body)
	}
	if strings.Contains(plain.body, "<script") {
		t.Fatalf("plain body contains a script: %q", plain.body)
	}
	if got := plain.rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("plain: Cache-Control %q", got)
	}
}

func TestGateTimeoutReturns503(t *testing.T) {
	g := NewGate(20 * time.Millisecond)
	g.Dirty()
	start := time.Now()
	res := awaitResult(t, serveGated(g, okHandler("ok"), httptest.NewRequest("GET", "/", nil)))
	if res.code != http.StatusServiceUnavailable || !strings.Contains(res.body, "rebuild in progress") {
		t.Fatalf("got %d %q", res.code, res.body)
	}
	if got := res.rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control %q", got)
	}
	if elapsed := time.Since(start); elapsed < 20*time.Millisecond {
		t.Fatalf("returned after %v, before maxWait", elapsed)
	}
}

// A waiter woken by a newer Dirty keeps its original maxWait budget.
// Dirty keeps firing, so a budget restarted on every wake would never end.
func TestGateTimeoutSpansGenerations(t *testing.T) {
	g := NewGate(40 * time.Millisecond)
	g.Dirty()
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				g.Dirty()
			}
		}
	}()
	res := awaitResult(t, serveGated(g, okHandler("ok"), httptest.NewRequest("GET", "/", nil)))
	if res.code != http.StatusServiceUnavailable {
		t.Fatalf("got %d %q, want 503 after the original budget", res.code, res.body)
	}
}

func TestGateBypass(t *testing.T) {
	g := NewGate(5 * time.Second)
	gen := g.Dirty()
	for _, p := range []string{"/admin/", "/admin", "/admin/api/status", "/livereload", "/livereload.js"} {
		res := awaitResult(t, serveGated(g, okHandler("ok"), httptest.NewRequest("GET", p, nil)))
		if res.code != http.StatusOK {
			t.Fatalf("%s: got %d %q while closed", p, res.code, res.body)
		}
	}
	// Prefix look-alikes are site content and wait.
	done := serveGated(g, okHandler("ok"), httptest.NewRequest("GET", "/administrator/", nil))
	assertStillBlocked(t, done)
	g.Open(gen)
	awaitResult(t, done)
}

func TestGateRequestContextCancel(t *testing.T) {
	g := NewGate(5 * time.Second)
	g.Dirty()
	var called atomic.Bool
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { called.Store(true) })
	ctx, cancel := context.WithCancel(context.Background())
	done := serveGated(g, next, httptest.NewRequest("GET", "/", nil).WithContext(ctx))
	assertStillBlocked(t, done)
	cancel()
	awaitResult(t, done)
	if called.Load() {
		t.Fatal("handler called after the request context was cancelled")
	}
}

func TestGateRecoversAfterFail(t *testing.T) {
	g := NewGate(5 * time.Second)
	g.Fail(g.Dirty(), errors.New("boom"))
	if res := awaitResult(t, serveGated(g, okHandler("ok"), httptest.NewRequest("GET", "/", nil))); res.code != http.StatusServiceUnavailable {
		t.Fatalf("failed gate: got %d", res.code)
	}
	gen := g.Dirty()
	done := serveGated(g, okHandler("ok"), httptest.NewRequest("GET", "/", nil))
	assertStillBlocked(t, done)
	if !g.Open(gen) {
		t.Fatal("Open returned false")
	}
	if res := awaitResult(t, done); res.code != http.StatusOK || res.body != "ok" {
		t.Fatalf("got %d %q", res.code, res.body)
	}
}

func TestGateCloseReleasesWaiters(t *testing.T) {
	g := NewGate(time.Minute)
	gen := g.Dirty()
	done := serveGated(g, okHandler("ok"), httptest.NewRequest("GET", "/", nil))
	assertStillBlocked(t, done)
	g.Close()
	res := awaitResult(t, done)
	if res.code != http.StatusServiceUnavailable || !strings.Contains(res.body, "dev server is shutting down") {
		t.Fatalf("waiter: got %d %q", res.code, res.body)
	}
	for _, h := range []string{"Cache-Control", "Retry-After"} {
		if res.rec.Header().Get(h) == "" {
			t.Fatalf("waiter: missing %s", h)
		}
	}
	// Terminal: Open, Fail and Dirty change nothing.
	if g.Open(gen) {
		t.Fatal("Open succeeded after Close")
	}
	g.Fail(gen, errors.New("late"))
	if got := g.Dirty(); got != gen {
		t.Fatalf("Dirty after Close advanced the generation to %d", got)
	}
	res = awaitResult(t, serveGated(g, okHandler("ok"), httptest.NewRequest("GET", "/", nil)))
	if res.code != http.StatusServiceUnavailable || !strings.Contains(res.body, "shutting down") {
		t.Fatalf("after Close: got %d %q", res.code, res.body)
	}
	g.Close() // idempotent
}
