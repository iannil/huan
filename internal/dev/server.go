package dev

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// ServerOptions configures a Server.
type ServerOptions struct {
	OutputDir    string
	Bind         string
	Port         string         // ":0" or "0" makes the OS pick a free port
	Hub          *LiveReloadHub // optional; if nil, /livereload route returns 404
	AdminHandler http.Handler   // optional; if non-nil, mounted at /admin/
	// Gate, when non-nil, holds back site content requests while a rebuild
	// is pending or running; the routes isGateBypass names never wait.
	Gate *Gate
	Logf func(format string, args ...any)
}

// Server serves the built site over HTTP.
type Server struct {
	opts   ServerOptions
	logf   func(string, ...any)
	addrCh chan string // optional: tests read actual listen addr from here
	hub    *LiveReloadHub
}

func New(opts ServerOptions) *Server {
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	return &Server{opts: opts, logf: opts.Logf, hub: opts.Hub}
}

// isPortInUseError returns true if err looks like a "bind: address already in use" error.
// Unfortunately Go's net package doesn't expose this as a typed error, so we check the
// underlying syscall error. On POSIX systems this is EADDRINUSE.
func isPortInUseError(err error) bool {
	var sysErr *os.SyscallError
	if errors.As(err, &sysErr) {
		return sysErr.Err == syscall.EADDRINUSE
	}
	return false
}

// Run blocks until ctx is cancelled or a SIGINT/SIGTERM arrives.
func (s *Server) Run(ctx context.Context) error {
	listener, err := net.Listen("tcp", net.JoinHostPort(s.opts.Bind, s.opts.Port))
	if err != nil {
		if isPortInUseError(err) {
			return fmt.Errorf("port %s already in use on %s (try --port <other>): %w",
				s.opts.Port, s.opts.Bind, err)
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
		hub := s.hub // capture for closure
		mux.HandleFunc("/livereload", hub.AcceptHTTP)
	}
	if s.opts.AdminHandler != nil {
		mux.Handle("/admin/", s.opts.AdminHandler)
	}
	// Static file server with custom 404.html fallback: if the requested
	// path doesn't resolve to a file or directory index, and 404.html
	// exists in OutputDir, serve that with status 404. Mirrors Hugo's
	// behavior.
	fileServer := http.FileServer(http.Dir(s.opts.OutputDir))
	var content http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = uncachedRequest(w, r)
		if pathResolvesToFile(s.opts.OutputDir, r.URL.Path) {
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
		// Non-blocking send: if the test consumer isn't reading (or the channel
		// is unbuffered), drop the address instead of deadlocking Run. Real
		// callers don't use addrCh at all — it's a test hook only.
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

	// Second signal cancels the 5s shutdown context immediately, forcing
	// http.Server.Shutdown to return early. Also ensures the process exits
	// even if Shutdown isn't the one blocking.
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

	// Shutdown waits for active requests but does not cancel their
	// contexts: release the requests waiting for a rebuild first.
	if s.opts.Gate != nil {
		s.opts.Gate.Close()
	}
	err = httpSrv.Shutdown(shutdownCtx)
	signal.Stop(sigCh)
	return err
}

// conditionalHeaders are the request headers http.ServeContent evaluates
// against the file's mtime or ETag. Any of them can turn a full response
// into a 304, a 412 or a partial range of an older version.
var conditionalHeaders = []string{
	"If-Modified-Since",
	"If-None-Match",
	"If-Range",
	"If-Match",
	"If-Unmodified-Since",
}

// uncachedRequest makes a site content response uncacheable: it sets
// Cache-Control: no-store and returns r without the conditional headers, so
// the file server always answers with the current bytes. File mtimes have
// one-second precision in Last-Modified; a page rewritten within the same
// second as the copy a browser holds would otherwise revalidate as unchanged.
func uncachedRequest(w http.ResponseWriter, r *http.Request) *http.Request {
	w.Header().Set("Cache-Control", "no-store")
	conditional := false
	for _, name := range conditionalHeaders {
		if r.Header.Get(name) != "" {
			conditional = true
			break
		}
	}
	if !conditional {
		return r
	}
	r = r.Clone(r.Context())
	for _, name := range conditionalHeaders {
		r.Header.Del(name)
	}
	return r
}

// isGateBypass reports whether r targets a dev route that must never wait
// for a rebuild: the LiveReload script and endpoint registered in Run, and
// the admin UI, its API and the admin dev proxy, all mounted under /admin/.
// The mux sends those routes to their own handlers, so only the site content
// handler is gated; the predicate also covers them when they reach it, e.g.
// /livereload without a hub or /admin without the trailing slash.
func isGateBypass(r *http.Request) bool {
	p := r.URL.Path
	switch {
	case p == "/livereload.js", p == "/livereload":
		return true
	case p == "/admin", strings.HasPrefix(p, "/admin/"):
		return true
	}
	return false
}

// pathResolvesToFile reports whether a request for urlPath under outputDir
// would be served as a real file (including directory index resolution).
// Returns false for missing files, missing directory indices, or paths
// that escape outputDir.
func pathResolvesToFile(outputDir, urlPath string) bool {
	if !strings.HasPrefix(urlPath, "/") {
		return false
	}
	clean := path.Clean(urlPath)
	if clean == "/" {
		clean = "."
	} else {
		clean = strings.TrimPrefix(clean, "/")
	}
	// Reject anything that escapes the root (path.Clean already normalizes
	// "..", but be defensive).
	if strings.HasPrefix(clean, "..") || clean == ".." {
		return false
	}
	fs := http.Dir(outputDir)
	f, err := fs.Open(clean)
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
	// Directory — check for index.html (matches http.FileServer behavior).
	idx, err := fs.Open(path.Join(clean, "index.html"))
	if err != nil {
		return false
	}
	idx.Close()
	return true
}

// serveNotFoundHTML writes a 404 response: if 404.html exists in outputDir,
// serve it; otherwise fall back to Go's default "404 page not found".
func serveNotFoundHTML(w http.ResponseWriter, r *http.Request, outputDir string) {
	fs := http.Dir(outputDir)
	f, err := fs.Open("404.html")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.IsDir() {
		http.NotFound(w, r)
		return
	}
	rs, ok := f.(io.ReadSeeker)
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNotFound)
	_, _ = io.Copy(w, rs)
}

// MarkdownOnlyChanges keeps pure Markdown results for content edits. Unknown
// inputs conservatively invalidate them; no filesystem stat is needed, so
// deletions and editor atomic-save renames are classified the same as writes.
func MarkdownOnlyChanges(source string, paths []string) bool {
	if len(paths) == 0 {
		return false
	}
	root, err := filepath.Abs(filepath.Join(source, "content"))
	if err != nil {
		return false
	}
	for _, path := range paths {
		abs, err := filepath.Abs(path)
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
