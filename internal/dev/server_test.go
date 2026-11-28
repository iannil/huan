package dev

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func writeStaticFixture(t *testing.T, dir string) {
	t.Helper()
	mustWrite := func(rel, content string) {
		path := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	mustWrite("index.html", "<html><body>hello</body></html>")
	mustWrite("posts/foo.html", "<html><body>post foo</body></html>")
}

func TestServerServesStaticFiles(t *testing.T) {
	tmp, err := os.MkdirTemp("", "huan-serve-test-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmp)

	writeStaticFixture(t, tmp)

	srv := New(ServerOptions{
		OutputDir: tmp,
		Bind:      "127.0.0.1",
		Port:      "0",
	})

	addrCh := make(chan string, 1)
	srv.addrCh = addrCh

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go srv.Run(ctx) //nolint:errcheck

	var addr string
	select {
	case addr = <-addrCh:
	case <-time.After(2 * time.Second):
		t.Fatal("server did not start within 2s")
	}

	resp, err := http.Get("http://" + addr + "/")
	if err != nil {
		t.Fatalf("get /: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "hello") {
		t.Errorf("body = %q, want contains 'hello'", string(body))
	}

	resp2, err := http.Get("http://" + addr + "/posts/foo.html")
	if err != nil {
		t.Fatalf("get /posts/foo.html: %v", err)
	}
	defer resp2.Body.Close()
	body2, _ := io.ReadAll(resp2.Body)
	if !strings.Contains(string(body2), "post foo") {
		t.Errorf("body = %q, want contains 'post foo'", string(body2))
	}
}

func TestServerServesLivereloadJS(t *testing.T) {
	tmp, err := os.MkdirTemp("", "huan-serve-test-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmp)

	srv := New(ServerOptions{
		OutputDir: tmp,
		Bind:      "127.0.0.1",
		Port:      "0",
	})
	addrCh := make(chan string, 1)
	srv.addrCh = addrCh

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go srv.Run(ctx) //nolint:errcheck

	var addr string
	select {
	case addr = <-addrCh:
	case <-time.After(2 * time.Second):
		t.Fatal("server did not start within 2s")
	}

	resp, err := http.Get("http://" + addr + "/livereload.js")
	if err != nil {
		t.Fatalf("get /livereload.js: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/javascript" {
		t.Errorf("Content-Type = %q, want application/javascript", ct)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "LiveReload") {
		t.Errorf("body does not look like livereload.js (no 'LiveReload' substring, len=%d)", len(body))
	}
}

func TestServerRoutesLivereloadWS(t *testing.T) {
	tmp, err := os.MkdirTemp("", "huan-serve-test-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmp)

	hub := NewHub()
	srv := New(ServerOptions{
		OutputDir: tmp,
		Bind:      "127.0.0.1",
		Port:      "0",
		Hub:       hub,
	})
	addrCh := make(chan string, 1)
	srv.addrCh = addrCh

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go srv.Run(ctx) //nolint:errcheck

	var addr string
	select {
	case addr = <-addrCh:
	case <-time.After(2 * time.Second):
		t.Fatal("server did not start within 2s")
	}

	// Try to connect via WebSocket
	c, _, err := websocket.Dial(ctx, "ws://"+addr+"/livereload", nil)
	if err != nil {
		t.Fatalf("dial /livereload: %v", err)
	}
	defer c.CloseNow()

	c.SetReadLimit(1 << 16)
	_, msg, err := c.Read(ctx)
	if err != nil {
		t.Fatalf("read hello: %v", err)
	}
	if !strings.Contains(string(msg), `"hello"`) {
		t.Errorf("first msg = %s, want hello", string(msg))
	}
}

// TestServerServesCustom404 verifies that requests for missing files
// serve the project's 404.html (if present) with status 404.
func TestServerServesCustom404(t *testing.T) {
	tmp, err := os.MkdirTemp("", "huan-serve-test-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmp)

	// Write index.html and a custom 404.html
	if err := os.WriteFile(filepath.Join(tmp, "index.html"), []byte("<html><body>home</body></html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "404.html"), []byte("<html><body>custom 404 page</body></html>"), 0o644); err != nil {
		t.Fatal(err)
	}

	srv := New(ServerOptions{
		OutputDir: tmp,
		Bind:      "127.0.0.1",
		Port:      "0",
	})
	addrCh := make(chan string, 1)
	srv.addrCh = addrCh

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go srv.Run(ctx) //nolint:errcheck

	var addr string
	select {
	case addr = <-addrCh:
	case <-time.After(2 * time.Second):
		t.Fatal("server did not start within 2s")
	}

	// Missing path → should serve 404.html with 404 status
	resp, err := http.Get("http://" + addr + "/does-not-exist")
	if err != nil {
		t.Fatalf("get missing: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Errorf("status = %d, want 404", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "custom 404 page") {
		t.Errorf("body = %q, want custom 404 content", string(body))
	}

	// Existing path → 200
	resp2, err := http.Get("http://" + addr + "/")
	if err != nil {
		t.Fatalf("get /: %v", err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != 200 {
		t.Errorf("status = %d, want 200", resp2.StatusCode)
	}
}

// TestServer404FallbackWithout404HTML verifies that when there's no 404.html,
// the server falls back to Go's default 404 behavior.
func TestServer404FallbackWithout404HTML(t *testing.T) {
	tmp, err := os.MkdirTemp("", "huan-serve-test-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmp)

	if err := os.WriteFile(filepath.Join(tmp, "index.html"), []byte("<html><body>home</body></html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Note: no 404.html

	srv := New(ServerOptions{
		OutputDir: tmp,
		Bind:      "127.0.0.1",
		Port:      "0",
	})
	addrCh := make(chan string, 1)
	srv.addrCh = addrCh

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go srv.Run(ctx) //nolint:errcheck

	var addr string
	select {
	case addr = <-addrCh:
	case <-time.After(2 * time.Second):
		t.Fatal("server did not start within 2s")
	}

	resp, err := http.Get("http://" + addr + "/missing")
	if err != nil {
		t.Fatalf("get missing: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Errorf("status = %d, want 404", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "404 page not found") {
		t.Errorf("body = %q, want Go default 404 text", string(body))
	}
}

func TestServerGatesSiteContentOnly(t *testing.T) {
	tmp := t.TempDir()
	writeStaticFixture(t, tmp)
	gate := NewGate(5 * time.Second)
	admin := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("admin")) })
	srv := New(ServerOptions{OutputDir: tmp, Bind: "127.0.0.1", Port: "0", AdminHandler: admin, Gate: gate})
	addrCh := make(chan string, 1)
	srv.addrCh = addrCh
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go srv.Run(ctx) //nolint:errcheck
	var addr string
	select {
	case addr = <-addrCh:
	case <-time.After(2 * time.Second):
		t.Fatal("server did not start within 2s")
	}

	gen := gate.Dirty()
	for _, p := range []string{"/admin/", "/livereload.js"} {
		resp, err := http.Get("http://" + addr + p)
		if err != nil {
			t.Fatalf("get %s: %v", p, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: status %d while the gate is closed", p, resp.StatusCode)
		}
	}

	done := make(chan string, 1)
	go func() {
		resp, err := http.Get("http://" + addr + "/")
		if err != nil {
			done <- "error: " + err.Error()
			return
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		done <- string(body)
	}()
	select {
	case body := <-done:
		t.Fatalf("site content served while the gate is closed: %q", body)
	case <-time.After(50 * time.Millisecond):
	}
	gate.Open(gen)
	select {
	case body := <-done:
		if !strings.Contains(body, "hello") {
			t.Fatalf("body = %q", body)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("site content still blocked after Open")
	}
}

// startTestServer runs a Server on tmp with gate and returns its address and
// the channel Run's result arrives on.
func startTestServer(t *testing.T, ctx context.Context, tmp string, gate *Gate) (string, <-chan error) {
	t.Helper()
	srv := New(ServerOptions{OutputDir: tmp, Bind: "127.0.0.1", Port: "0", Gate: gate})
	addrCh := make(chan string, 1)
	srv.addrCh = addrCh
	runErr := make(chan error, 1)
	go func() { runErr <- srv.Run(ctx) }()
	select {
	case addr := <-addrCh:
		return addr, runErr
	case <-time.After(2 * time.Second):
		t.Fatal("server did not start within 2s")
		return "", nil
	}
}

func TestServerSiteContentIsNeverRevalidated(t *testing.T) {
	tmp := t.TempDir()
	writeStaticFixture(t, tmp)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	addr, _ := startTestServer(t, ctx, tmp, NewGate(5*time.Second))

	url := "http://" + addr + "/posts/foo.html"
	first, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	first.Body.Close()
	lastModified := first.Header.Get("Last-Modified")
	if lastModified == "" {
		t.Fatal("first response has no Last-Modified to revalidate with")
	}
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("If-Modified-Since", lastModified)
	req.Header.Set("If-None-Match", `"anything"`)
	second, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(second.Body)
	second.Body.Close()
	for name, resp := range map[string]*http.Response{"first": first, "second": second} {
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: status %d, want 200", name, resp.StatusCode)
		}
		if got := resp.Header.Get("Cache-Control"); got != "no-store" {
			t.Fatalf("%s: Cache-Control %q, want no-store", name, got)
		}
	}
	if !strings.Contains(string(body), "post foo") {
		t.Fatalf("second body = %q", body)
	}
}

// A precondition header must never turn a site request into a 412 or a
// range of an older version: every conditional header is stripped.
func TestServerSiteContentIgnoresPreconditions(t *testing.T) {
	tmp := t.TempDir()
	writeStaticFixture(t, tmp)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	addr, _ := startTestServer(t, ctx, tmp, NewGate(5*time.Second))

	url := "http://" + addr + "/posts/foo.html"
	for name, header := range map[string][2]string{
		"If-Match":            {"If-Match", `"stale"`},
		"If-Unmodified-Since": {"If-Unmodified-Since", "Mon, 02 Jan 2006 15:04:05 GMT"},
		"If-Range":            {"If-Range", `"stale"`},
	} {
		req, err := http.NewRequest("GET", url, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set(header[0], header[1])
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: status %d, want 200", name, resp.StatusCode)
		}
		if !strings.Contains(string(body), "post foo") {
			t.Fatalf("%s: body = %q", name, body)
		}
	}
}

func TestServerShutdownReleasesGateWaiters(t *testing.T) {
	tmp := t.TempDir()
	writeStaticFixture(t, tmp)
	gate := NewGate(time.Minute)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	addr, runErr := startTestServer(t, ctx, tmp, gate)

	gate.Dirty()
	type result struct {
		code int
		body string
		err  error
	}
	done := make(chan result, 1)
	go func() {
		resp, err := http.Get("http://" + addr + "/")
		if err != nil {
			done <- result{err: err}
			return
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		done <- result{code: resp.StatusCode, body: string(body)}
	}()
	select {
	case res := <-done:
		t.Fatalf("request returned while the gate is closed: %+v", res)
	case <-time.After(50 * time.Millisecond):
	}

	cancel()
	select {
	case err := <-runErr:
		if err != nil {
			t.Fatalf("Run returned %v, want nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not return promptly with a gate waiter present")
	}
	select {
	case res := <-done:
		if res.err != nil {
			t.Fatalf("waiter: %v", res.err)
		}
		if res.code != http.StatusServiceUnavailable || !strings.Contains(res.body, "shutting down") {
			t.Fatalf("waiter: got %d %q", res.code, res.body)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waiter not released")
	}
}
