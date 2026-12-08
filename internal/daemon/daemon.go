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
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/iannil/huan/internal/admin"
	"github.com/iannil/huan/internal/build"
	"github.com/iannil/huan/internal/config"
	"github.com/iannil/huan/internal/daemon/cache"
	"github.com/iannil/huan/internal/daemon/contentindex"
	"github.com/iannil/huan/internal/daemon/dag"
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

var daemonVersion = "0.6.0"

// Options configures the daemon server.
type Options struct {
	SourceDir, ConfigPath, Port, Bind, TLSCert, TLSKey, PluginDir string
	Systemd, BuildDrafts, DisableWatch, DisablePlugin             bool
	BuildInterval                                                 time.Duration
	PluginRegistry                                                *plugin.Registry
	ThemeManager                                                  *theme.Manager
}

// Daemon holds the long-running server state.
type Daemon struct {
	opts          Options
	cfg           *config.Config
	bus           eventbus.EventBus
	builder       *Builder
	serving       *Serving
	dag           *dag.DependencyGraph
	jitCache      *cache.JITCache
	health        *HealthChecker
	metrics       *MetricsCollector
	pluginManager *plugin.LifecycleManager
	themeManager  *theme.Manager
	tmpDir        string
}

// Run starts the daemon and blocks until a shutdown signal arrives.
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

	d := &Daemon{
		opts: opts, cfg: cfg, bus: eventbus.NewChannelBus(),
		jitCache: cache.NewJITCache(1000, 5*time.Minute),
		health:   NewHealthChecker(), metrics: NewMetricsCollector(), dag: dag.NewDependencyGraph(), tmpDir: tmpDir,
	}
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
	d.themeManager = opts.ThemeManager
	if d.themeManager == nil {
		d.themeManager = theme.NewManager(plugRegistry)
	}
	if cfg.Theme != "" {
		if err := d.themeManager.Activate(cfg.Theme); err != nil {
			log.Printf("daemon: theme activate %q: %v", cfg.Theme, err)
		}
	}
	pluginDir := opts.PluginDir
	if pluginDir == "" {
		pluginDir = filepath.Join(opts.SourceDir, "plugins")
	}
	if !opts.DisablePlugin {
		d.pluginManager = plugin.NewLifecycleManager(plugRegistry, plugin.NewLoader(pluginDir), d.bus)
		d.pluginManager.OnWarnings = func(ws []plugin.LoadWarning) { plugin.PrintWarnings(os.Stderr, ws) }
		d.pluginManager.SetCapabilityDetector(detectPluginCapabilities)
	}
	d.builder = NewBuilder(BuilderOptions{
		SourceDir: opts.SourceDir, OutputDir: tmpDir, Bus: d.bus, DAG: d.dag,
		JITCache: d.jitCache, Metrics: d.metrics, BuildDrafts: opts.BuildDrafts, Logf: log.Printf,
		PipelineCache: build.NewPipelineCache(), ContentIndex: contentIdx, ThemeManager: d.themeManager, PluginRegistry: opts.PluginRegistry,
	})
	if d.pluginManager != nil {
		if err := d.pluginManager.Start(context.Background()); err != nil {
			log.Printf("daemon: plugin manager start warning: %v", err)
		}
	}
	adminToken, _, err := resolveAdminToken(opts.Bind, cfg.Admin.RequireTokenEnabled())
	if err != nil {
		return err
	}
	adminHandler := admin.NewHandler(admin.HandlerOptions{
		Cfg: cfg, SourceDir: opts.SourceDir, Rebuild: d.builder.TriggerRebuild,
		ServeURL: fmt.Sprintf("http://%s:%s/", opts.Bind, opts.Port), BindAddr: opts.Bind,
		Token: adminToken, RequireToken: cfg.Admin.RequireTokenEnabled(),
		MemoryDir: filepath.Join(opts.SourceDir, "memory", "daily"), PluginManager: d.pluginManager, ThemeManager: d.themeManager,
	})
	sseHub := sse.NewSSEHub(log.Printf)
	sseHub.SubscribeBus(d.bus)
	runCtx, runCancel := context.WithCancel(context.Background())
	defer runCancel()
	sseHub.Start(runCtx)

	d.serving = NewServing(ServingOptions{
		OutputDir: tmpDir, Bind: opts.Bind, Port: opts.Port, TLSCert: opts.TLSCert, TLSKey: opts.TLSKey,
		AdminHandler: adminHandler, JITCache: d.jitCache, Builder: d.builder, Bus: d.bus,
		Health: d.health, Metrics: d.metrics, ContentAPI: contentAPI, SSEHub: sseHub, Logf: log.Printf,
	})
	d.bus.Subscribe(eventbus.EventContentChanged, d.builder.HandleContentChanged)
	d.bus.Subscribe(eventbus.EventCacheUpdated, d.serving.HandleCacheUpdated)

	if err := d.builder.FullBuild(context.Background()); err != nil {
		return fmt.Errorf("daemon: initial build failed: %w", err)
	}
	if opts.BuildInterval > 0 {
		go func() {
			ticker := time.NewTicker(opts.BuildInterval)
			defer ticker.Stop()
			for range ticker.C {
				if err := d.builder.FullBuild(context.Background()); err != nil {
					log.Printf("daemon: periodic rebuild failed: %v", err)
				}
			}
		}()
	}
	d.health.SetReady(true)
	notifier := NewSystemdNotifier(opts.Systemd)
	notifier.Ready()

	if !opts.DisableWatch {
		if watcher, err := NewWatcher(WatcherOptions{
			SourceDir: opts.SourceDir, Logf: log.Printf,
			OnChange: func(changedFiles []string) {
				_ = d.bus.Publish(context.Background(), eventbus.Event{
					Type: eventbus.EventContentChanged, Timestamp: time.Now(), Payload: map[string]any{"changed_files": changedFiles},
				})
			},
		}); err != nil {
			log.Printf("daemon: watcher unavailable: %v", err)
		} else {
			go func() {
				if err := watcher.Run(runCtx); err != nil && err != context.Canceled {
					log.Printf("daemon: watcher error: %v", err)
				}
			}()
		}
	}
	go func() {
		if err := d.serving.Start(runCtx); err != nil && err != http.ErrServerClosed {
			log.Printf("daemon: serving error: %v", err)
		}
	}()
	<-WaitForShutdown()
	notifier.Stopping()
	if d.pluginManager != nil {
		d.pluginManager.Stop()
	}
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer shutdownCancel()
	_ = d.serving.Shutdown(shutdownCtx)
	_ = d.bus.Close()
	return nil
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
	token, fromEnv := admin.ResolveToken()
	if err := admin.CheckBindSafety(bind, token, requireToken); err != nil {
		return "", false, err
	}
	if !requireToken {
		admin.PrintAuthDisabledNotice()
		return token, fromEnv, nil
	}
	if !fromEnv {
		var err error
		if token, err = admin.GenerateToken(); err != nil {
			return "", false, fmt.Errorf("generate admin token: %w", err)
		}
		admin.MustPrintAutoGeneratedToken(token, true)
	}
	return token, fromEnv, nil
}

// --- Serving ---

type ServingOptions struct {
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

type Serving struct {
	opts    ServingOptions
	httpSrv *http.Server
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
	if s.opts.Metrics != nil {
		mux.Handle("/metrics", s.opts.Metrics.Handler())
	}
	if s.opts.AdminHandler != nil {
		mux.Handle("/admin/", s.opts.AdminHandler)
	}
	if s.opts.ContentAPI != nil {
		mux.Handle("/api/v1/", s.opts.ContentAPI)
	}
	if s.opts.SSEHub != nil {
		mux.HandleFunc("/api/v1/events", s.opts.SSEHub.HandleSubscribe)
	}
	fileServer := http.FileServer(http.Dir(s.opts.OutputDir))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if dev.PathResolvesToFile(s.opts.OutputDir, r.URL.Path) {
			fileServer.ServeHTTP(w, r)
			return
		}
		s.jitFallback(w, r)
	})
	s.httpSrv = &http.Server{Addr: fmt.Sprintf("%s:%s", s.opts.Bind, s.opts.Port), Handler: mux}
	s.opts.Logf("serving: listening on %s", s.httpSrv.Addr)
	if s.opts.TLSCert != "" && s.opts.TLSKey != "" {
		return s.httpSrv.ListenAndServeTLS(s.opts.TLSCert, s.opts.TLSKey)
	}
	return s.httpSrv.ListenAndServe()
}

func (s *Serving) Shutdown(ctx context.Context) error {
	if s.httpSrv != nil {
		return s.httpSrv.Shutdown(ctx)
	}
	return nil
}

func (s *Serving) HandleCacheUpdated(ctx context.Context, event eventbus.Event) error {
	s.opts.Logf("serving: cache updated")
	return nil
}

func (s *Serving) jitFallback(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	if entry := s.opts.JITCache.Get(p); entry != nil {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("X-Huan-Cache", "jit")
		_, _ = w.Write(entry.HTML)
		return
	}
	if s.opts.Builder != nil {
		html, err := s.opts.Builder.RenderPageJIT(r.Context(), p)
		if err != nil {
			s.opts.Logf("serving: JIT render failed for %s: %v", p, err)
			http.NotFound(w, r)
			return
		}
		s.opts.JITCache.Set(p, &cache.JITEntry{Path: p, HTML: []byte(html), RenderedAt: time.Now(), TTL: 5 * time.Minute})
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("X-Huan-Cache", "jit-hit")
		_, _ = w.Write([]byte(html))
		return
	}
	http.NotFound(w, r)
}

// --- Watcher (delegates to internal/dev.Watcher) ---

type WatcherOptions struct {
	SourceDir string
	Debounce  time.Duration
	OnChange  func(changedFiles []string)
	Logf      func(format string, args ...any)
}

type Watcher struct {
	inner *dev.Watcher
	fsw   *fsnotify.Watcher
}

var daemonSkippedDirs = map[string]bool{
	"layouts": true, "static": true, "themes": true, "docs": true,
	"node_modules": true, ".git": true, "public": true, "resources": true, "assets": true,
}

func NewWatcher(opts WatcherOptions) (*Watcher, error) {
	w, err := dev.NewWatcher(dev.WatcherOptions{
		SourceDir:  opts.SourceDir,
		Debounce:   opts.Debounce,
		OnChanges:  opts.OnChange,
		Logf:       opts.Logf,
		IgnoreDirs: []string{"layouts", "static", "themes", "docs", "node_modules", ".git", "public", "resources", "assets"},
	})
	if err != nil {
		return nil, err
	}
	return &Watcher{inner: w, fsw: w.FSW()}, nil
}

func (w *Watcher) Run(ctx context.Context) error { return w.inner.Run(ctx) }
func (w *Watcher) isIgnored(p string) bool       { return w.inner.IsIgnored(p) }
func (w *Watcher) isSkippedDir(p string) bool {
	base := filepath.Base(p)
	return strings.HasPrefix(base, ".") || daemonSkippedDirs[base]
}

// --- Health, Lifecycle, Metrics ---

type HealthChecker struct {
	startTime time.Time
	ready     atomic.Bool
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

type SystemdNotifier struct {
	enabled bool
	socket  string
}

func NewSystemdNotifier(enabled bool) *SystemdNotifier {
	socket := os.Getenv("NOTIFY_SOCKET")
	return &SystemdNotifier{enabled: enabled && socket != "", socket: socket}
}
func (n *SystemdNotifier) Ready()            { n.send("READY=1") }
func (n *SystemdNotifier) Stopping()         { n.send("STOPPING=1") }
func (n *SystemdNotifier) Status(msg string) { n.send("STATUS=" + msg) }
func (n *SystemdNotifier) send(msg string) {
	if !n.enabled || n.socket == "" {
		return
	}
	if conn, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: n.socket, Net: "unixgram"}); err == nil {
		_, _ = conn.Write([]byte(msg))
		_ = conn.Close()
	}
}

func WaitForShutdown() <-chan os.Signal {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
	return ch
}

type MetricsCollector struct {
	buildCount, buildFailures, cacheHits, cacheMisses prometheus.Counter
	buildDuration                                     prometheus.Histogram
	requestCount                                      *prometheus.CounterVec
	requestDuration                                   *prometheus.HistogramVec
	reg                                               *prometheus.Registry
}

func NewMetricsCollector() *MetricsCollector {
	reg := prometheus.NewRegistry()
	f := promauto.With(reg)
	return &MetricsCollector{
		buildCount:      f.NewCounter(prometheus.CounterOpts{Name: "huan_build_total", Help: "Total number of builds."}),
		buildDuration:   f.NewHistogram(prometheus.HistogramOpts{Name: "huan_build_duration_seconds", Help: "Build duration in seconds.", Buckets: prometheus.DefBuckets}),
		buildFailures:   f.NewCounter(prometheus.CounterOpts{Name: "huan_build_failures_total", Help: "Total number of failed builds."}),
		requestCount:    f.NewCounterVec(prometheus.CounterOpts{Name: "huan_http_requests_total", Help: "Total number of HTTP requests."}, []string{"method", "path"}),
		requestDuration: f.NewHistogramVec(prometheus.HistogramOpts{Name: "huan_http_request_duration_seconds", Help: "HTTP request duration in seconds.", Buckets: prometheus.DefBuckets}, []string{"method"}),
		cacheHits:       f.NewCounter(prometheus.CounterOpts{Name: "huan_cache_hits_total", Help: "Total number of JIT cache hits."}),
		cacheMisses:     f.NewCounter(prometheus.CounterOpts{Name: "huan_cache_misses_total", Help: "Total number of JIT cache misses."}),
		reg:             reg,
	}
}

func (m *MetricsCollector) RecordBuild(d time.Duration) {
	m.buildCount.Inc()
	m.buildDuration.Observe(d.Seconds())
}
func (m *MetricsCollector) RecordBuildFailure() { m.buildFailures.Inc() }
func (m *MetricsCollector) RecordRequest(method, p string, d time.Duration) {
	m.requestCount.WithLabelValues(method, p).Inc()
	m.requestDuration.WithLabelValues(method).Observe(d.Seconds())
}
func (m *MetricsCollector) RecordCacheHit()  { m.cacheHits.Inc() }
func (m *MetricsCollector) RecordCacheMiss() { m.cacheMisses.Inc() }
func (m *MetricsCollector) Handler() http.Handler {
	return promhttp.HandlerFor(m.reg, promhttp.HandlerOpts{})
}
