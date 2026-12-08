package dev

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/coder/websocket"
	"github.com/fsnotify/fsnotify"
	"github.com/iannil/huan/internal/build"
)

//go:embed livereload.js
var livereloadJS []byte

// ServerOptions configures a dev Server.
type ServerOptions struct {
	OutputDir, Bind, Port string
	Hub                   *LiveReloadHub
	AdminHandler          http.Handler
	Gate                  *Gate
	Logf                  func(format string, args ...any)
}

// Server serves the built site over HTTP with LiveReload and optional admin/gate support.
type Server struct {
	opts   ServerOptions
	logf   func(string, ...any)
	addrCh chan string
	hub    *LiveReloadHub
}

func New(opts ServerOptions) *Server {
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	return &Server{opts: opts, logf: opts.Logf, hub: opts.Hub}
}

func (s *Server) Run(ctx context.Context) error {
	listener, err := net.Listen("tcp", net.JoinHostPort(s.opts.Bind, s.opts.Port))
	if err != nil {
		var sysErr *os.SyscallError
		if errors.As(err, &sysErr) && sysErr.Err == syscall.EADDRINUSE {
			return fmt.Errorf("port %s already in use on %s (try --port <other>): %w", s.opts.Port, s.opts.Bind, err)
		}
		return fmt.Errorf("listen: %w", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/livereload.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/javascript")
		w.Header().Set("Cache-Control", "public, max-age=3600")
		_, _ = w.Write(livereloadJS)
	})
	if s.hub != nil {
		mux.HandleFunc("/livereload", s.hub.AcceptHTTP)
	}
	if s.opts.AdminHandler != nil {
		mux.Handle("/admin/", s.opts.AdminHandler)
	}
	fileServer := http.FileServer(http.Dir(s.opts.OutputDir))
	var content http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = uncachedRequest(w, r)
		if PathResolvesToFile(s.opts.OutputDir, r.URL.Path) {
			fileServer.ServeHTTP(w, r)
			return
		}
		serveNotFoundHTML(w, r, s.opts.OutputDir)
	})
	if s.opts.Gate != nil {
		content = s.opts.Gate.Middleware(content, isGateBypass)
	}
	mux.Handle("/", content)
	httpSrv := &http.Server{Handler: mux}
	if s.addrCh != nil {
		select {
		case s.addrCh <- listener.Addr().String():
		default:
		}
	}
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		s.logf("Serving at: http://%s/\n", listener.Addr())
		if err := httpSrv.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.logf("serve error: %v\n", err)
		}
	}()
	select {
	case <-ctx.Done():
	case <-sigCh:
	}
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutdownCancel()
	go func() {
		select {
		case <-sigCh:
			s.logf("forced exit on second signal\n")
			os.Exit(1)
		case <-shutdownCtx.Done():
		}
	}()
	if s.opts.Gate != nil {
		s.opts.Gate.Close()
	}
	err = httpSrv.Shutdown(shutdownCtx)
	signal.Stop(sigCh)
	return err
}

var conditionalHeaders = []string{"If-Modified-Since", "If-None-Match", "If-Range", "If-Match", "If-Unmodified-Since"}

func uncachedRequest(w http.ResponseWriter, r *http.Request) *http.Request {
	w.Header().Set("Cache-Control", "no-store")
	var cloned *http.Request
	for _, name := range conditionalHeaders {
		if r.Header.Get(name) != "" {
			if cloned == nil {
				cloned = r.Clone(r.Context())
			}
			cloned.Header.Del(name)
		}
	}
	if cloned != nil {
		return cloned
	}
	return r
}

func isGateBypass(r *http.Request) bool {
	p := r.URL.Path
	return p == "/livereload.js" || p == "/livereload" || p == "/admin" || strings.HasPrefix(p, "/admin/")
}

// PathResolvesToFile reports whether urlPath resolves to a regular file or directory index.html under outputDir.
func PathResolvesToFile(outputDir, urlPath string) bool {
	if !strings.HasPrefix(urlPath, "/") {
		return false
	}
	clean := strings.TrimPrefix(path.Clean(urlPath), "/")
	if clean == "" {
		clean = "."
	}
	if clean == ".." || strings.HasPrefix(clean, "..") {
		return false
	}
	dir := http.Dir(outputDir)
	f, err := dir.Open(clean)
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return false
	}
	if !info.IsDir() {
		return true
	}
	idx, err := dir.Open(path.Join(clean, "index.html"))
	if err != nil {
		return false
	}
	idx.Close()
	return true
}

func pathResolvesToFile(outputDir, urlPath string) bool {
	return PathResolvesToFile(outputDir, urlPath)
}

func serveNotFoundHTML(w http.ResponseWriter, r *http.Request, outputDir string) {
	data, err := os.ReadFile(filepath.Join(outputDir, "404.html"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNotFound)
	_, _ = w.Write(data)
}

// MarkdownOnlyChanges reports whether every changed path is a .md file under source/content.
func MarkdownOnlyChanges(source string, paths []string) bool {
	if len(paths) == 0 {
		return false
	}
	root, err := filepath.Abs(filepath.Join(source, "content"))
	if err != nil {
		return false
	}
	for _, p := range paths {
		abs, err := filepath.Abs(p)
		if err != nil {
			return false
		}
		rel, err := filepath.Rel(root, abs)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.Ext(rel) != ".md" {
			return false
		}
	}
	return true
}

// NewAdminDevProxy proxies non-API /admin/ requests to devURL while routing /admin/api/ to apiHandler.
func NewAdminDevProxy(devURL string, apiHandler http.Handler) http.Handler {
	target, err := url.Parse(devURL)
	if err != nil {
		panic(fmt.Sprintf("admin dev proxy: invalid URL %q: %v", devURL, err))
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusBadGateway)
		fmt.Fprintf(w, "admin dev proxy: cannot reach %s\n\nMake sure the Vite dev server is running:\n\tcd web/admin && npm run dev\n", devURL)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/admin/api/") {
			apiHandler.ServeHTTP(w, r)
			return
		}
		proxy.ServeHTTP(w, r)
	})
}

// --- Gate ---

type gateState int

const (
	gateOpen gateState = iota
	gateClosed
	gateFailed
	gateShutdown
)

// Gate holds back site requests while a rebuild is pending or running.
type Gate struct {
	maxWait       time.Duration
	mu            sync.Mutex
	state         gateState
	gen           uint64
	err           error
	changed       chan struct{}
	liveReloadURL string
}

func NewGate(maxWait time.Duration) *Gate {
	return &Gate{maxWait: maxWait, changed: make(chan struct{})}
}
func (g *Gate) SetLiveReloadURL(wsURL string) { g.mu.Lock(); g.liveReloadURL = wsURL; g.mu.Unlock() }
func (g *Gate) Generation() uint64            { g.mu.Lock(); defer g.mu.Unlock(); return g.gen }
func (g *Gate) notifyLocked()                 { close(g.changed); g.changed = make(chan struct{}) }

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

func (g *Gate) Open(gen uint64) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if gen != g.gen || g.state == gateShutdown {
		return false
	}
	g.state, g.err = gateOpen, nil
	g.notifyLocked()
	return true
}

func (g *Gate) Fail(gen uint64, err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if gen != g.gen || g.state == gateShutdown {
		return
	}
	g.state, g.err = gateFailed, err
	g.notifyLocked()
}

func (g *Gate) Close() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.state == gateShutdown {
		return
	}
	g.state, g.err = gateShutdown, nil
	g.notifyLocked()
}

type gateOutcome int

const (
	outcomeOpen gateOutcome = iota
	outcomeFailed
	outcomeTimeout
	outcomeCanceled
	outcomeShutdown
)

func (g *Gate) wait(ctx context.Context) (gateOutcome, error) {
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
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
		if timer == nil {
			timer = time.NewTimer(g.maxWait)
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return outcomeCanceled, ctx.Err()
		case <-timer.C:
			return outcomeTimeout, nil
		}
	}
}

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
		}
	})
}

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
	et := html.EscapeString(title)
	page := "<!DOCTYPE html><html><head><meta charset=\"utf-8\"><title>" + et +
		"</title></head><body><h1>" + et + "</h1><pre>huan dev: " +
		html.EscapeString(msg) + "</pre><p>This page reloads when the next rebuild succeeds.</p></body></html>\n"
	if lrURL != "" {
		page = build.InjectLiveReload(page, lrURL)
	}
	h.Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusServiceUnavailable)
	_, _ = w.Write([]byte(page))
}

// --- LiveReloadHub ---

const (
	perClientSendBufferSize = 16
	writeTimeout            = 100 * time.Millisecond
)

type LiveReloadHub struct {
	mu      sync.RWMutex
	clients map[*websocket.Conn]chan []byte
}

func NewHub() *LiveReloadHub { return &LiveReloadHub{clients: map[*websocket.Conn]chan []byte{}} }

func writeWS(ctx context.Context, c *websocket.Conn, data []byte) error {
	wctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	return c.Write(wctx, websocket.MessageText, data)
}

func (h *LiveReloadHub) HandleConn(ctx context.Context, c *websocket.Conn) {
	send := make(chan []byte, perClientSendBufferSize)
	h.mu.Lock()
	h.clients[c] = send
	h.mu.Unlock()
	defer h.remove(c)
	hello, _ := json.Marshal(map[string]any{"command": "hello", "protocols": []string{"http://livereload.com/protocols/official-7"}, "serverName": "huan"})
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		if writeWS(ctx, c, hello) != nil {
			return
		}
		for msg := range send {
			if writeWS(ctx, c, msg) != nil {
				return
			}
		}
	}()
	for {
		if _, _, err := c.Read(ctx); err != nil {
			break
		}
	}
	h.remove(c)
	<-writerDone
}

func (h *LiveReloadHub) BroadcastReload() {
	h.broadcast(map[string]any{"command": "reload", "path": "/", "liveCSS": true})
}
func (h *LiveReloadHub) BroadcastAlert(msg string) {
	h.broadcast(map[string]any{"command": "alert", "message": msg})
}
func (h *LiveReloadHub) ClientCount() int { h.mu.RLock(); defer h.mu.RUnlock(); return len(h.clients) }

func (h *LiveReloadHub) broadcast(msg map[string]any) {
	data, _ := json.Marshal(msg)
	h.mu.RLock()
	defer h.mu.RUnlock()
	for _, ch := range h.clients {
		select {
		case ch <- data:
		default:
		}
	}
}

func (h *LiveReloadHub) remove(c *websocket.Conn) {
	h.mu.Lock()
	send, ok := h.clients[c]
	if ok {
		delete(h.clients, c)
	}
	h.mu.Unlock()
	if ok {
		func() { defer func() { _ = recover() }(); close(send) }()
	}
	_ = c.CloseNow()
}

func (h *LiveReloadHub) AcceptHTTP(w http.ResponseWriter, r *http.Request) {
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	defer c.CloseNow()
	h.HandleConn(r.Context(), c)
}

// --- RebuildQueue ---

type RebuildQueue struct {
	mu                    sync.Mutex
	idle                  *sync.Cond
	rebuild               func([]string)
	running, closed, full bool
	pending               []string
	seen                  map[string]bool
}

func NewRebuildQueue(rebuild func([]string)) *RebuildQueue {
	q := &RebuildQueue{rebuild: rebuild}
	q.idle = sync.NewCond(&q.mu)
	return q
}

func (q *RebuildQueue) Submit(paths []string) {
	q.mu.Lock()
	if q.closed || (paths != nil && len(paths) == 0) {
		q.mu.Unlock()
		return
	}
	if paths == nil {
		q.full, q.pending, q.seen = true, nil, nil
	} else if !q.full {
		if q.seen == nil {
			q.seen = map[string]bool{}
		}
		for _, p := range paths {
			if !q.seen[p] {
				q.seen[p] = true
				q.pending = append(q.pending, p)
			}
		}
	}
	if q.running {
		q.mu.Unlock()
		return
	}
	q.running = true
	for {
		batch := q.pending
		q.full, q.pending, q.seen = false, nil, nil
		q.mu.Unlock()
		q.rebuild(batch)
		q.mu.Lock()
		if !q.full && len(q.pending) == 0 {
			q.running = false
			q.idle.Broadcast()
			q.mu.Unlock()
			return
		}
	}
}

func (q *RebuildQueue) Close() { q.mu.Lock(); q.closed = true; q.mu.Unlock() }
func (q *RebuildQueue) Wait() {
	q.mu.Lock()
	defer q.mu.Unlock()
	for q.running {
		q.idle.Wait()
	}
}

// --- Watcher ---

type WatcherOptions struct {
	SourceDir  string
	Debounce   time.Duration
	OnChange   func()
	OnChanges  func([]string)
	Logf       func(format string, args ...any)
	IgnoreDirs []string
	OnDirty    func()
}

type Watcher struct {
	opts       WatcherOptions
	fsw        *fsnotify.Watcher
	mu         sync.Mutex
	timer      *time.Timer
	logf       func(string, ...any)
	ignoreAbs  map[string]bool
	pending    []string
	seen       map[string]bool
	generation uint64
	stopped    bool
	ctx        context.Context
	callbacks  sync.WaitGroup
}

func NewWatcher(opts WatcherOptions) (*Watcher, error) {
	if opts.Debounce == 0 {
		opts.Debounce = 400 * time.Millisecond
	}
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	fsw, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	w := &Watcher{opts: opts, fsw: fsw, logf: opts.Logf, ignoreAbs: map[string]bool{}}
	rootAbs, err := filepath.Abs(opts.SourceDir)
	if err != nil {
		_ = fsw.Close()
		return nil, err
	}
	rootReal := resolveWatcherDirectory(rootAbs)
	for _, d := range opts.IgnoreDirs {
		if !filepath.IsAbs(d) {
			d = filepath.Join(rootAbs, d)
		}
		real := resolveWatcherDirectory(d)
		w.ignoreAbs[filepath.Clean(d)], w.ignoreAbs[real] = true, true
		if rel, ok := watcherRelativeWithin(rootReal, real); ok {
			w.ignoreAbs[filepath.Join(rootAbs, rel)] = true
		} else if _, ok := watcherRelativeWithin(real, rootReal); ok {
			w.ignoreAbs[rootAbs] = true
		}
	}
	if err := w.addRecursive(opts.SourceDir); err != nil {
		_ = fsw.Close()
		return nil, err
	}
	return w, nil
}

func watcherRelativeWithin(root, p string) (string, bool) {
	rel, err := filepath.Rel(root, p)
	return rel, err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func resolveWatcherDirectory(p string) string {
	orig := filepath.Clean(p)
	for cur, tail := orig, ""; ; {
		if real, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(real, tail)
		} else if !os.IsNotExist(err) {
			return orig
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return orig
		}
		tail, cur = filepath.Join(filepath.Base(cur), tail), parent
	}
}

func (w *Watcher) addRecursive(root string) error {
	return filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil || !info.IsDir() {
			return err
		}
		if p != root && (w.isIgnored(p) || w.isIgnoredDir(p)) {
			return filepath.SkipDir
		}
		return w.fsw.Add(p)
	})
}

func (w *Watcher) FSW() *fsnotify.Watcher  { return w.fsw }
func (w *Watcher) IsIgnored(p string) bool { return w.isIgnored(p) }

func (w *Watcher) isIgnored(p string) bool {
	base := filepath.Base(p)
	if strings.HasPrefix(base, ".") || base == "4913" || (strings.HasPrefix(base, "#") && strings.HasSuffix(base, "#")) {
		return true
	}
	for _, suf := range []string{".swp", ".swo", ".swn", "~", ".orig", ".rej", ".bak"} {
		if strings.HasSuffix(base, suf) {
			return true
		}
	}
	return false
}

func (w *Watcher) isIgnoredDir(p string) bool {
	if len(w.ignoreAbs) == 0 {
		return false
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return false
	}
	for d := filepath.Clean(abs); ; {
		if w.ignoreAbs[d] {
			return true
		}
		parent := filepath.Dir(d)
		if parent == d {
			return false
		}
		d = parent
	}
}

func (w *Watcher) Run(ctx context.Context) error {
	defer w.fsw.Close()
	w.mu.Lock()
	w.ctx = ctx
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		w.stopped = true
		if w.timer != nil {
			w.timer.Stop()
		}
		w.pending, w.seen = nil, nil
		w.mu.Unlock()
		w.callbacks.Wait()
	}()
	const watchOps = fsnotify.Write | fsnotify.Create | fsnotify.Remove | fsnotify.Rename
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case ev, ok := <-w.fsw.Events:
			if !ok {
				return nil
			}
			if ev.Op&watchOps == 0 || w.isIgnored(ev.Name) || w.isIgnoredDir(ev.Name) {
				continue
			}
			if ev.Op&fsnotify.Create != 0 {
				if info, err := os.Stat(ev.Name); err == nil && info.IsDir() {
					_ = w.addRecursive(ev.Name)
				}
			}
			w.schedule(ev.Name)
		case err, ok := <-w.fsw.Errors:
			if !ok {
				return nil
			}
			w.logf("watcher error: %v\n", err)
		}
	}
}

func (w *Watcher) schedule(changedPath string) {
	w.mu.Lock()
	if w.stopped {
		w.mu.Unlock()
		return
	}
	if w.opts.OnDirty != nil {
		w.opts.OnDirty()
	}
	if w.seen == nil {
		w.seen = map[string]bool{}
	}
	if changedPath != "" && !w.seen[changedPath] {
		w.seen[changedPath] = true
		w.pending = append(w.pending, changedPath)
	}
	if w.timer != nil {
		w.timer.Stop()
	}
	w.generation++
	gen := w.generation
	w.timer = time.AfterFunc(w.opts.Debounce, func() {
		w.mu.Lock()
		if w.stopped || gen != w.generation || (w.ctx != nil && w.ctx.Err() != nil) {
			w.mu.Unlock()
			return
		}
		paths := w.pending
		w.pending, w.seen = nil, nil
		w.callbacks.Add(1)
		w.mu.Unlock()
		defer w.callbacks.Done()
		if len(paths) > 0 {
			w.logf("[watch] changed (%d): %s\n", len(paths), strings.Join(paths[:min(len(paths), 5)], ", "))
		}
		if w.opts.OnChanges != nil {
			w.opts.OnChanges(paths)
		} else if w.opts.OnChange != nil {
			w.opts.OnChange()
		}
	})
	w.mu.Unlock()
}
