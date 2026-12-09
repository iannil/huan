package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/iannil/huan/internal/admin"
	"github.com/iannil/huan/internal/build"
	"github.com/iannil/huan/internal/config"
	"github.com/iannil/huan/internal/daemon/cache"
	"github.com/iannil/huan/internal/daemon/contentindex"
	"github.com/iannil/huan/internal/daemon/eventbus"
	"github.com/iannil/huan/internal/daemon/sse"
	"github.com/iannil/huan/internal/deploy"
	"github.com/iannil/huan/internal/dev"
	"github.com/iannil/huan/internal/image"
	"github.com/iannil/huan/internal/plugin"
	"github.com/iannil/huan/internal/theme"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

var (
	daemonVersion     = "0.6.0"
	daemonSkippedDirs = map[string]bool{"docs": true, "node_modules": true, ".git": true, "public": true, "resources": true, "assets": true}
)

type (
	Options struct {
		SourceDir, ConfigPath, Port, Bind, TLSCert, TLSKey, PluginDir string
		Systemd, BuildDrafts, DisableWatch, DisablePlugin             bool
		BuildInterval                                                 time.Duration
		PluginRegistry                                                *plugin.Registry
		ThemeManager                                                  *theme.Manager
	}
	Daemon struct {
		opts          Options
		cfg           *config.Config
		bus           eventbus.EventBus
		builder       *Builder
		serving       *Serving
		jitCache      *cache.JITCache
		health        *HealthChecker
		metrics       *MetricsCollector
		pluginManager *plugin.LifecycleManager
		themeManager  *theme.Manager
		tmpDir        string
	}
	BuilderOptions struct {
		SourceDir, OutputDir string
		Bus                  eventbus.EventBus
		JITCache             *cache.JITCache
		Metrics              *MetricsCollector
		BuildDrafts          bool
		Logf                 func(format string, args ...any)
		OnAfterBuild         func(*build.Result) error
		ContentIndex         *contentindex.ContentIndex
		ThemeManager         *theme.Manager
		PluginRegistry       *plugin.Registry
	}
	Builder struct {
		opts         BuilderOptions
		queueMu      sync.Mutex
		busy         bool
		pendingFn    func() error
		pendingFiles map[string]struct{}
		pendingFull  bool
		pendingCtx   context.Context
		themeManager *theme.Manager
		engine       *build.IncrementalEngine
	}
	ServingOptions struct {
		OutputDir, Bind, Port, TLSCert, TLSKey string
		AdminHandler, ContentAPI               http.Handler
		JITCache                               *cache.JITCache
		Builder                                *Builder
		Bus                                    eventbus.EventBus
		Logf                                   func(format string, args ...any)
		Health                                 *HealthChecker
		Metrics                                *MetricsCollector
		SSEHub                                 *sse.SSEHub
	}
	Serving struct {
		opts    ServingOptions
		mu      sync.Mutex
		httpSrv *http.Server
		stopped bool
	}
	WatcherOptions struct {
		SourceDir string
		Debounce  time.Duration
		OnChange  func(changedFiles []string)
		Logf      func(format string, args ...any)
	}
	Watcher struct {
		inner *dev.Watcher
		fsw   *fsnotify.Watcher
	}
	HealthChecker struct {
		startTime time.Time
		ready     atomic.Bool
	}
	SystemdNotifier struct {
		enabled bool
		socket  string
	}
	MetricsCollector struct {
		buildCount, buildFailures, cacheHits, cacheMisses prometheus.Counter
		buildDuration                                     prometheus.Histogram
		requestCount                                      *prometheus.CounterVec
		requestDuration                                   *prometheus.HistogramVec
		reg                                               *prometheus.Registry
	}
)

func goLog(label string, ignore error, fn func() error) {
	go func() {
		if err := fn(); err != nil && err != ignore {
			log.Printf("daemon: %s error: %v", label, err)
		}
	}()
}

func Run(opts Options) error {
	cfg, err := config.Load(opts.SourceDir)
	if err != nil {
		return fmt.Errorf("daemon: load config: %w", err)
	}
	tmpDir, err := os.MkdirTemp("", "huan-daemon-*")
	if err != nil {
		return fmt.Errorf("daemon: mkdtemp: %w", err)
	}
	defer os.RemoveAll(tmpDir)
	d := &Daemon{opts: opts, cfg: cfg, bus: eventbus.NewChannelBus(), jitCache: cache.NewJITCache(1000, 5*time.Minute), health: NewHealthChecker(), metrics: NewMetricsCollector(), tmpDir: tmpDir}
	var contentAPI http.Handler
	var contentIdx *contentindex.ContentIndex
	if cfg.AI.ContentAPI {
		contentIdx = contentindex.NewContentIndex(cfg.BaseURL)
		if err := contentIdx.LoadFromDir(tmpDir); err != nil {
			log.Printf("daemon: content index load: %v", err)
		}
		contentAPI = contentindex.NewHandler(contentIdx)
	}
	plugRegistry := opts.PluginRegistry
	if plugRegistry == nil {
		plugRegistry = plugin.NewRegistry()
	}
	if d.themeManager = opts.ThemeManager; d.themeManager == nil {
		d.themeManager = theme.NewManager(plugRegistry)
	}
	if cfg.Theme != "" {
		if err := d.themeManager.Activate(cfg.Theme); err != nil {
			log.Printf("daemon: theme activate %q: %v", cfg.Theme, err)
		}
	}
	if !opts.DisablePlugin {
		pluginDir := opts.PluginDir
		if pluginDir == "" {
			pluginDir = filepath.Join(opts.SourceDir, "plugins")
		}
		d.pluginManager = plugin.NewLifecycleManager(plugRegistry, plugin.NewLoader(pluginDir), d.bus)
		d.pluginManager.OnWarnings = func(ws []plugin.LoadWarning) { plugin.PrintWarnings(os.Stderr, ws) }
		d.pluginManager.SetCapabilityDetector(detectPluginCapabilities)
		if err := d.pluginManager.Start(context.Background()); err != nil {
			log.Printf("daemon: plugin manager start warning: %v", err)
		}
	}
	d.builder = NewBuilder(BuilderOptions{opts.SourceDir, tmpDir, d.bus, d.jitCache, d.metrics, opts.BuildDrafts, log.Printf, nil, contentIdx, d.themeManager, plugRegistry})
	adminToken, _, err := resolveAdminToken(opts.Bind, cfg.Admin.RequireTokenEnabled())
	if err != nil {
		return err
	}
	adminHandler := admin.NewHandler(admin.HandlerOptions{
		Cfg: cfg, SourceDir: opts.SourceDir, Rebuild: d.builder.TriggerRebuild,
		ServeURL: fmt.Sprintf("http://%s:%s/", opts.Bind, opts.Port), BindAddr: opts.Bind, Token: adminToken,
		RequireToken: cfg.Admin.RequireTokenEnabled(), MemoryDir: filepath.Join(opts.SourceDir, "memory", "daily"),
		PluginManager: d.pluginManager, ThemeManager: d.themeManager,
	})
	sseHub := sse.NewSSEHub(log.Printf)
	sseHub.SubscribeBus(d.bus)
	runCtx, runCancel := context.WithCancel(context.Background())
	defer runCancel()
	sseHub.Start(runCtx)
	d.serving = NewServing(ServingOptions{tmpDir, opts.Bind, opts.Port, opts.TLSCert, opts.TLSKey, adminHandler, contentAPI, d.jitCache, d.builder, d.bus, log.Printf, d.health, d.metrics, sseHub})
	d.bus.Subscribe(eventbus.EventContentChanged, d.builder.HandleContentChanged)
	d.bus.Subscribe(eventbus.EventCacheUpdated, d.serving.HandleCacheUpdated)
	if err := d.builder.FullBuild(context.Background()); err != nil {
		return fmt.Errorf("daemon: initial build failed: %w", err)
	}
	if opts.BuildInterval > 0 {
		go func() {
			ticker := time.NewTicker(opts.BuildInterval)
			defer ticker.Stop()
			for {
				select {
				case <-runCtx.Done():
					return
				case <-ticker.C:
					if err := d.builder.FullBuild(runCtx); err != nil {
						log.Printf("daemon: periodic rebuild failed: %v", err)
					}
				}
			}
		}()
	}
	d.health.SetReady(true)
	notifier := NewSystemdNotifier(opts.Systemd)
	notifier.Ready()
	if !opts.DisableWatch {
		if watcher, err := NewWatcher(WatcherOptions{SourceDir: opts.SourceDir, Logf: log.Printf, OnChange: func(files []string) {
			_ = d.bus.Publish(context.Background(), eventbus.Event{Type: eventbus.EventContentChanged, Timestamp: time.Now(), Payload: map[string]any{"changed_files": files}})
		}}); err != nil {
			log.Printf("daemon: watcher unavailable: %v", err)
		} else {
			goLog("watcher", context.Canceled, func() error { return watcher.Run(runCtx) })
		}
	}
	goLog("serving", http.ErrServerClosed, func() error { return d.serving.Start(runCtx) })
	<-WaitForShutdown()
	notifier.Stopping()
	runCancel()
	sseHub.Close()
	if d.pluginManager != nil {
		d.pluginManager.Stop()
	}
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer shutdownCancel()
	_ = d.serving.Shutdown(shutdownCtx)
	return d.bus.Close()
}
func detectPluginCapabilities(p plugin.Plugin) string {
	var caps []string
	if _, ok := p.(deploy.Deployer); ok {
		caps = append(caps, "deploy")
	}
	if _, ok := p.(image.ImageProcessor); ok {
		caps = append(caps, "image")
	}
	if _, ok := p.(theme.ThemePlugin); ok {
		caps = append(caps, "theme")
	}
	return strings.Join(caps, ",")
}
func resolveAdminToken(bind string, requireToken bool) (string, bool, error) {
	return admin.ResolveOrGenerateToken(bind, requireToken, true)
}

func NewBuilder(opts BuilderOptions) *Builder {
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	return &Builder{opts: opts, themeManager: opts.ThemeManager, engine: build.NewIncrementalEngine(build.Options{SourceDir: opts.SourceDir, OutputDir: opts.OutputDir, IncludeDrafts: opts.BuildDrafts})}
}
func (b *Builder) publish(ctx context.Context, et eventbus.EventType, payload any) {
	if b.opts.Bus != nil {
		_ = b.opts.Bus.Publish(ctx, eventbus.Event{Type: et, Timestamp: time.Now(), Payload: payload})
	}
}
func (b *Builder) reloadContentIndex() {
	if b.opts.ContentIndex != nil {
		if err := b.opts.ContentIndex.LoadFromDir(b.opts.OutputDir); err != nil {
			b.opts.Logf("builder: content index reload: %v", err)
		}
	}
}
func (b *Builder) recordFail(ctx context.Context, payload any) {
	b.engine.Reset()
	b.opts.Metrics.RecordBuildFailure()
	b.publish(ctx, eventbus.EventBuildFailed, payload)
}
func (b *Builder) FullBuild(ctx context.Context) error {
	return b.QueueBuild(ctx, func() error { return b.executeFullBuild(ctx) })
}
func (b *Builder) executeFullBuild(ctx context.Context) error {
	b.publish(ctx, eventbus.EventBuildStarted, nil)
	_ = os.MkdirAll(b.opts.OutputDir, 0o755)
	opts := build.Options{
		SourceDir: b.opts.SourceDir, OutputDir: b.opts.OutputDir, IncludeDrafts: b.opts.BuildDrafts,
		Logf: b.opts.Logf, ThemeManager: b.themeManager, PluginRegistry: b.opts.PluginRegistry, Engine: b.engine,
	}
	if b.opts.OnAfterBuild != nil {
		opts.AfterBuild = func(r *build.Result, _ build.RenderPageFunc) error { return b.opts.OnAfterBuild(r) }
	}
	start := time.Now()
	result, err := build.BuildSite(opts)
	if err != nil {
		b.recordFail(ctx, err.Error())
		return fmt.Errorf("full build: %w", err)
	}
	b.opts.Metrics.RecordBuild(time.Since(start))
	b.opts.Logf("builder: full build complete: %d pages, %d files, %d bytes", result.PagesRendered, result.FilesWritten, result.BytesWritten)
	if b.opts.JITCache != nil {
		b.opts.JITCache.Clear()
	}
	b.reloadContentIndex()
	b.publish(ctx, eventbus.EventBuildCompleted, result)
	return nil
}
func (b *Builder) QueueBuild(ctx context.Context, buildFn func() error) error {
	b.queueMu.Lock()
	if b.busy {
		b.pendingFn = buildFn
		b.queueMu.Unlock()
		return nil
	}
	b.busy = true
	b.queueMu.Unlock()
	return b.drainBuilds(buildFn)
}

func (b *Builder) drainBuilds(first func() error) error {
	cur := first
	var lastErr error
	defer func() {
		b.queueMu.Lock()
		b.busy, b.pendingFn, b.pendingFull, b.pendingFiles, b.pendingCtx = false, nil, false, nil, nil
		b.queueMu.Unlock()
	}()
	for {
		if err := cur(); err != nil {
			lastErr = err
		}
		b.queueMu.Lock()
		var next func() error
		if b.pendingFull {
			pctx := b.pendingCtx
			b.pendingFull, b.pendingFiles, b.pendingCtx = false, nil, nil
			next = func() error { return b.executeFullBuild(pctx) }
		} else if len(b.pendingFiles) > 0 {
			pctx := b.pendingCtx
			files := make([]string, 0, len(b.pendingFiles))
			for f := range b.pendingFiles {
				files = append(files, f)
			}
			slices.Sort(files)
			b.pendingFiles, b.pendingCtx = nil, nil
			next = func() error { return b.IncrementalBuild(pctx, files) }
		} else if b.pendingFn != nil {
			next = b.pendingFn
			b.pendingFn = nil
		}
		if next == nil {
			b.busy = false
			b.queueMu.Unlock()
			return lastErr
		}
		b.queueMu.Unlock()
		cur = next
	}
}

func (b *Builder) queueCoalesced(ctx context.Context, full bool, files []string) error {
	b.queueMu.Lock()
	if b.busy {
		if full || len(files) == 0 {
			b.pendingFull = true
		} else {
			if b.pendingFiles == nil {
				b.pendingFiles = make(map[string]struct{}, len(files))
			}
			for _, f := range files {
				b.pendingFiles[f] = struct{}{}
			}
		}
		b.pendingCtx = ctx
		b.queueMu.Unlock()
		return nil
	}
	b.busy = true
	b.queueMu.Unlock()
	if full || len(files) == 0 {
		return b.drainBuilds(func() error { return b.executeFullBuild(ctx) })
	}
	cp := slices.Clone(files)
	return b.drainBuilds(func() error { return b.IncrementalBuild(ctx, cp) })
}

func (b *Builder) HandleContentChanged(ctx context.Context, event eventbus.Event) error {
	if payload, ok := event.Payload.(map[string]any); ok {
		if files, _ := payload["changed_files"].([]string); len(files) > 0 {
			return b.queueCoalesced(ctx, false, files)
		}
	}
	return b.queueCoalesced(ctx, true, nil)
}
func (b *Builder) IncrementalBuild(ctx context.Context, changedFiles []string) error {
	if build.HasTemplateChanges(changedFiles, b.opts.SourceDir) || b.engine == nil || len(changedFiles) == 0 {
		return b.executeFullBuild(ctx)
	}
	handled, res, err := b.engine.TryIncremental(changedFiles)
	if !handled {
		return b.executeFullBuild(ctx)
	}
	if err != nil {
		b.recordFail(ctx, map[string]any{"error": err.Error()})
		return fmt.Errorf("incremental build: %w", err)
	}
	b.opts.Metrics.RecordBuild(res.Duration)
	if b.opts.JITCache != nil {
		for _, u := range res.AffectedURLs {
			b.opts.JITCache.Remove(u)
		}
	}
	if slices.ContainsFunc(res.WrittenFiles, func(f string) bool { return strings.HasPrefix(f, "api/") }) {
		b.reloadContentIndex()
	}
	b.publish(ctx, eventbus.EventBuildCompleted, map[string]any{"incremental": true, "pages": len(res.AffectedURLs)})
	return nil
}
func (b *Builder) TriggerRebuild() {
	b.publish(context.Background(), eventbus.EventContentChanged, map[string]any{"trigger": "admin"})
}
func (b *Builder) RenderPageJIT(_ context.Context, pageURL string) (string, error) {
	return b.engine.RenderPageJIT(pageURL)
}

func NewServing(opts ServingOptions) *Serving { return &Serving{opts: opts} }
func (s *Serving) Start(ctx context.Context) error {
	mux := http.NewServeMux()
	if s.opts.Health != nil {
		mux.Handle("/health", s.opts.Health.Handler())
	} else {
		mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ok","uptime":"0s"}`))
		})
	}
	for _, r := range []struct {
		p string
		h http.Handler
	}{{"/metrics", nil}, {"/admin/", s.opts.AdminHandler}, {"/api/v1/", s.opts.ContentAPI}} {
		if r.p == "/metrics" && s.opts.Metrics != nil {
			r.h = s.opts.Metrics.Handler()
		}
		if r.h != nil {
			mux.Handle(r.p, r.h)
		}
	}
	if s.opts.SSEHub != nil {
		mux.HandleFunc("/api/v1/events", s.opts.SSEHub.HandleSubscribe)
	}
	fileServer := http.FileServer(http.Dir(s.opts.OutputDir))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if dev.PathResolvesToFile(s.opts.OutputDir, r.URL.Path) {
			fileServer.ServeHTTP(w, r)
		} else {
			s.jitFallback(w, r)
		}
	})
	srv := &http.Server{Addr: fmt.Sprintf("%s:%s", s.opts.Bind, s.opts.Port), Handler: mux}
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return http.ErrServerClosed
	}
	s.httpSrv = srv
	s.mu.Unlock()
	s.opts.Logf("serving: listening on %s", srv.Addr)
	if s.opts.TLSCert != "" && s.opts.TLSKey != "" {
		return srv.ListenAndServeTLS(s.opts.TLSCert, s.opts.TLSKey)
	}
	return srv.ListenAndServe()
}
func (s *Serving) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	s.stopped = true
	srv := s.httpSrv
	s.mu.Unlock()
	if srv != nil {
		return srv.Shutdown(ctx)
	}
	return nil
}
func (s *Serving) HandleCacheUpdated(ctx context.Context, event eventbus.Event) error {
	s.opts.Logf("serving: cache updated")
	return nil
}
func (s *Serving) jitFallback(w http.ResponseWriter, r *http.Request) {
	p, cacheKey := r.URL.Path, strings.TrimSuffix(r.URL.Path, "/")+"/"
	if entry := s.opts.JITCache.Get(cacheKey); entry != nil {
		writeJITHTML(w, "jit", entry.HTML)
		return
	}
	if s.opts.Builder != nil {
		if html, err := s.opts.Builder.RenderPageJIT(r.Context(), p); err == nil {
			b := []byte(html)
			s.opts.JITCache.Set(cacheKey, &cache.JITEntry{Path: cacheKey, HTML: b, RenderedAt: time.Now(), TTL: 5 * time.Minute})
			writeJITHTML(w, "jit-hit", b)
			return
		} else {
			s.opts.Logf("serving: JIT render failed for %s: %v", p, err)
		}
	}
	http.NotFound(w, r)
}
func writeJITHTML(w http.ResponseWriter, status string, body []byte) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Huan-Cache", status)
	_, _ = w.Write(body)
}

func NewWatcher(opts WatcherOptions) (*Watcher, error) {
	w, err := dev.NewWatcher(dev.WatcherOptions{
		SourceDir: opts.SourceDir, Debounce: opts.Debounce, OnChanges: opts.OnChange, Logf: opts.Logf,
		IgnoreDirs: []string{"docs", "node_modules", ".git", "public", "resources", "assets"},
	})
	if err != nil {
		return nil, err
	}
	return &Watcher{w, w.FSW()}, nil
}
func (w *Watcher) Run(ctx context.Context) error { return w.inner.Run(ctx) }
func (w *Watcher) isIgnored(p string) bool       { return w.inner.IsIgnored(p) }
func (w *Watcher) isSkippedDir(p string) bool {
	base := filepath.Base(p)
	return strings.HasPrefix(base, ".") || daemonSkippedDirs[base]
}

func NewHealthChecker() *HealthChecker       { return &HealthChecker{startTime: time.Now()} }
func (h *HealthChecker) SetReady(ready bool) { h.ready.Store(ready) }
func (h *HealthChecker) Handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !h.ready.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"status":"not_ready"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "uptime": time.Since(h.startTime).String(), "version": daemonVersion})
	}
}
func NewSystemdNotifier(enabled bool) *SystemdNotifier {
	socket := os.Getenv("NOTIFY_SOCKET")
	return &SystemdNotifier{enabled && socket != "", socket}
}
func (n *SystemdNotifier) Ready()            { n.send("READY=1") }
func (n *SystemdNotifier) Stopping()         { n.send("STOPPING=1") }
func (n *SystemdNotifier) Status(msg string) { n.send("STATUS=" + msg) }
func (n *SystemdNotifier) send(msg string) {
	if n.enabled && n.socket != "" {
		if conn, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: n.socket, Net: "unixgram"}); err == nil {
			_, _ = conn.Write([]byte(msg))
			_ = conn.Close()
		}
	}
}
func WaitForShutdown() <-chan os.Signal {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
	return ch
}
func NewMetricsCollector() *MetricsCollector {
	reg := prometheus.NewRegistry()
	f := promauto.With(reg)
	cnt := func(n, h string) prometheus.Counter { return f.NewCounter(prometheus.CounterOpts{Name: n, Help: h}) }
	return &MetricsCollector{
		buildCount:      cnt("huan_build_total", "Total number of builds."),
		buildDuration:   f.NewHistogram(prometheus.HistogramOpts{Name: "huan_build_duration_seconds", Help: "Build duration in seconds.", Buckets: prometheus.DefBuckets}),
		buildFailures:   cnt("huan_build_failures_total", "Total number of failed builds."),
		requestCount:    f.NewCounterVec(prometheus.CounterOpts{Name: "huan_http_requests_total", Help: "Total number of HTTP requests."}, []string{"method", "path"}),
		requestDuration: f.NewHistogramVec(prometheus.HistogramOpts{Name: "huan_http_request_duration_seconds", Help: "HTTP request duration in seconds.", Buckets: prometheus.DefBuckets}, []string{"method"}),
		cacheHits:       cnt("huan_cache_hits_total", "Total number of JIT cache hits."),
		cacheMisses:     cnt("huan_cache_misses_total", "Total number of JIT cache misses."),
		reg:             reg,
	}
}
func (m *MetricsCollector) RecordBuild(d time.Duration) {
	if m != nil {
		m.buildCount.Inc()
		m.buildDuration.Observe(d.Seconds())
	}
}
func (m *MetricsCollector) RecordBuildFailure() {
	if m != nil {
		m.buildFailures.Inc()
	}
}
func (m *MetricsCollector) RecordCacheHit() {
	if m != nil {
		m.cacheHits.Inc()
	}
}
func (m *MetricsCollector) RecordCacheMiss() {
	if m != nil {
		m.cacheMisses.Inc()
	}
}
func (m *MetricsCollector) RecordRequest(method, p string, d time.Duration) {
	if m != nil {
		m.requestCount.WithLabelValues(method, p).Inc()
		m.requestDuration.WithLabelValues(method).Observe(d.Seconds())
	}
}
func (m *MetricsCollector) Handler() http.Handler {
	return promhttp.HandlerFor(m.reg, promhttp.HandlerOpts{})
}
