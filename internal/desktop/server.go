package desktop

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/iannil/huan/internal/admin"
	"github.com/iannil/huan/internal/build"
	"github.com/iannil/huan/internal/config"
	"github.com/iannil/huan/internal/content"
	"github.com/iannil/huan/internal/daemon/eventbus"
	"github.com/iannil/huan/internal/dev"
	"github.com/iannil/huan/internal/observability"
	"github.com/iannil/huan/internal/plugin"
)

const devMarkdownCacheBytes = 128 << 20

// ServeOptions configures an in-process huan dev server.
type ServeOptions struct {
	SourceDir        string
	Logf             func(format string, a ...any)
	Logger           *observability.Logger
	OnPluginWarnings func([]plugin.LoadWarning)
	OnConfigWarnings func([]string)
}

// ServeRuntime owns one in-process serve session (build, watcher, dev server).
type ServeRuntime struct {
	opts                                 ServeOptions
	log                                  *observability.Logger
	logf                                 func(format string, a ...any)
	mu                                   sync.Mutex
	starting, running, adminAuthRequired bool
	cancel                               context.CancelFunc
	done                                 chan struct{}
	cfg                                  *config.Config
	adminURL, siteURL, token             string
	OnServeExited                        func(err error)
	OnRebuildFailed                      func(err error)
}

// NewServeRuntime creates a runtime for the given site source directory.
func NewServeRuntime(opts ServeOptions) *ServeRuntime {
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	if opts.Logger == nil {
		opts.Logger = observability.NewLogger("")
	}
	return &ServeRuntime{opts: opts, logf: opts.Logf, log: opts.Logger, adminAuthRequired: true}
}

func loadLocked[T any](mu *sync.Mutex, p *T) T { mu.Lock(); defer mu.Unlock(); return *p }

// Config returns the loaded site config, or nil before Start.
func (r *ServeRuntime) Config() *config.Config { return loadLocked(&r.mu, &r.cfg) }

// AdminURL returns the admin panel base URL.
func (r *ServeRuntime) AdminURL() string { return loadLocked(&r.mu, &r.adminURL) }

// SiteURL returns the site home URL.
func (r *ServeRuntime) SiteURL() string { return loadLocked(&r.mu, &r.siteURL) }

// SourceDir returns the site source directory.
func (r *ServeRuntime) SourceDir() string { return r.opts.SourceDir }

// Running reports whether the server is currently serving.
func (r *ServeRuntime) Running() bool { return loadLocked(&r.mu, &r.running) }

// Token returns the in-memory admin API token for the active session.
func (r *ServeRuntime) Token() string { return loadLocked(&r.mu, &r.token) }

// AdminAuthRequired reports whether the active session requires an admin token.
func (r *ServeRuntime) AdminAuthRequired() bool { return loadLocked(&r.mu, &r.adminAuthRequired) }

func pickFreePort() (string, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", fmt.Errorf("pick free port: %w", err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	return fmt.Sprintf("%d", port), nil
}

// Start launches the in-process dev server and waits until it answers HTTP requests.
func (r *ServeRuntime) Start() (string, error) {
	r.mu.Lock()
	if r.running {
		url := r.adminURL
		r.mu.Unlock()
		return url, nil
	}
	if r.starting {
		r.mu.Unlock()
		return "", fmt.Errorf("start already in progress")
	}
	r.starting = true
	defer func() { r.mu.Lock(); r.starting = false; r.mu.Unlock() }()
	startLog, startTime := r.log.LogFunctionStart("serve-start", map[string]any{"source": r.opts.SourceDir}), time.Now()
	r.mu.Unlock()

	cfg, err := config.Load(r.opts.SourceDir)
	if err != nil {
		r.log.LogError(startLog, err, nil)
		return "", fmt.Errorf("load config: %w", err)
	}
	requireToken := cfg.Admin.RequireTokenEnabled()
	r.mu.Lock()
	r.adminAuthRequired = requireToken
	r.mu.Unlock()
	token, fromEnv := admin.ResolveToken()
	if err := admin.CheckBindSafety("127.0.0.1", token, requireToken); err != nil {
		return "", err
	}
	if requireToken && !fromEnv {
		if token, err = admin.GenerateToken(); err != nil {
			return "", fmt.Errorf("generate admin token: %w", err)
		}
	}
	port, err := pickFreePort()
	if err != nil {
		return "", err
	}
	devBaseURL := "http://127.0.0.1:" + port + "/"
	tmpDir, err := os.MkdirTemp("", "huan-desktop-*")
	if err != nil {
		return "", fmt.Errorf("mkdtemp: %w", err)
	}
	buildOpts := build.Options{
		Timings: build.NewTimings(), MarkdownCache: build.NewMarkdownCache(devMarkdownCacheBytes),
		ParseCache: content.NewParseCache(devMarkdownCacheBytes), SourceDir: r.opts.SourceDir,
		OutputDir: tmpDir, InjectLiveReload: true,
		LiveReloadURL: "ws://127.0.0.1:" + port + "/livereload", BaseURLOverride: devBaseURL, Logf: r.logf,
	}
	defer buildOpts.MarkdownCache.Close()

	reg, themeMgr, err := initRegistryAndTheme(cfg, r.opts.SourceDir, r.logf, r.opts.OnPluginWarnings, r.opts.OnConfigWarnings)
	if err != nil {
		_ = os.RemoveAll(tmpDir)
		return "", err
	}
	buildOpts.PluginRegistry, buildOpts.ThemeManager = reg, themeMgr
	if err := runSiteBuild(cfg, buildOpts, reg); err != nil {
		_ = os.RemoveAll(tmpDir)
		r.log.LogError(startLog, err, map[string]any{"phase": "initial-build"})
		return "", fmt.Errorf("initial build: %w", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	var swapper build.BuildDirSwapper
	nextDir, hub := tmpDir+".next", dev.NewHub()
	queue := dev.NewRebuildQueue(func(paths []string) {
		if !dev.MarkdownOnlyChanges(r.opts.SourceDir, paths) {
			buildOpts.MarkdownCache.Clear()
		}
		r.logf("[watch] change detected, rebuilding...")
		_ = os.RemoveAll(nextDir)
		opts := buildOpts
		opts.OutputDir, opts.Timings = nextDir, build.NewTimings()
		rebuildErr := runSiteBuild(cfg, opts, reg)
		if rebuildErr == nil {
			rebuildErr = swapper.Swap(tmpDir, nextDir)
		}
		if rebuildErr != nil {
			_ = os.RemoveAll(nextDir)
			r.logf("[watch] rebuild error: %v", rebuildErr)
			hub.BroadcastAlert(fmt.Sprintf("huan rebuild error: %v", rebuildErr))
			if r.OnRebuildFailed != nil {
				r.OnRebuildFailed(rebuildErr)
			}
			return
		}
		r.logf("[watch] rebuild complete")
		hub.BroadcastReload()
	})

	watcherOpts := dev.WatcherOptions{SourceDir: r.opts.SourceDir, Debounce: 400 * time.Millisecond, OnChanges: queue.Submit, Logf: r.logf}
	if dir := filepath.Clean(cfg.PublishDir); dir != "" && dir != "." && !filepath.IsAbs(dir) {
		watcherOpts.IgnoreDirs = append(watcherOpts.IgnoreDirs, dir)
	}
	watcher, err := dev.NewWatcher(watcherOpts)
	if err != nil {
		cancel()
		queue.Close()
		_ = os.RemoveAll(tmpDir)
		return "", fmt.Errorf("watcher: %w", err)
	}
	wg.Add(1)
	go func() { defer wg.Done(); _ = watcher.Run(ctx) }()

	adminPluginMgr := plugin.NewLifecycleManager(reg, plugin.NewLoader(plugin.DirFromSource(r.opts.SourceDir)), eventbus.NewChannelBus())
	adminPluginMgr.OnWarnings = r.opts.OnPluginWarnings
	adminHandler := admin.NewHandler(admin.HandlerOptions{
		Cfg: cfg, SourceDir: r.opts.SourceDir, Rebuild: func() { queue.Submit(nil) },
		ServeURL: devBaseURL, BindAddr: "127.0.0.1", Token: token, RequireToken: requireToken,
		MemoryDir: filepath.Join(r.opts.SourceDir, "memory", "daily"), PluginManager: adminPluginMgr, ThemeManager: themeMgr,
	})
	srv := dev.New(dev.ServerOptions{OutputDir: tmpDir, Bind: "127.0.0.1", Port: port, Hub: hub, AdminHandler: adminHandler, Logf: r.logf})

	done, adminURL := make(chan struct{}), devBaseURL+"admin/"
	r.mu.Lock()
	r.cancel, r.done, r.cfg, r.adminURL, r.siteURL, r.token = cancel, done, cfg, adminURL, devBaseURL, token
	r.mu.Unlock()

	go func() {
		defer close(done)
		defer func() {
			if rec := recover(); rec != nil {
				r.log.LogError("serve-goroutine", fmt.Errorf("panic: %v", rec), nil)
				r.mu.Lock()
				r.running = false
				r.mu.Unlock()
				if r.OnServeExited != nil {
					r.OnServeExited(fmt.Errorf("serve panic: %v", rec))
				}
				cancel()
			}
		}()
		err := srv.Run(ctx)
		wg.Wait()
		queue.Close()
		queue.Wait()
		swapper.Wait()
		_ = os.RemoveAll(tmpDir)
		_ = os.RemoveAll(nextDir)
		r.mu.Lock()
		wasRunning := r.running
		r.running = false
		r.mu.Unlock()
		if wasRunning && r.OnServeExited != nil {
			r.OnServeExited(err)
		}
	}()

	probe, deadline := &http.Client{Timeout: 2 * time.Second}, time.Now().Add(10*time.Second)
	for {
		if resp, err := probe.Get(devBaseURL); err == nil {
			_ = resp.Body.Close()
			break
		} else if time.Now().After(deadline) {
			cancel()
			<-done
			r.log.LogError(startLog, err, map[string]any{"phase": "listen-wait"})
			return "", fmt.Errorf("server did not become ready: %w", err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	r.mu.Lock()
	r.running = true
	r.mu.Unlock()
	r.log.LogFunctionEnd(startLog, time.Since(startTime), map[string]any{"admin_url": adminURL})
	return adminURL, nil
}

// Stop shuts the server down gracefully; safe to call when not running.
func (r *ServeRuntime) Stop(timeout time.Duration) error {
	r.mu.Lock()
	cancel, done, running := r.cancel, r.done, r.running
	r.mu.Unlock()
	if !running {
		return nil
	}
	stopLog, stopStart := r.log.LogFunctionStart("serve-stop", nil), time.Now()
	cancel()
	select {
	case <-done:
	case <-time.After(timeout):
		err := fmt.Errorf("serve stop timed out after %v", timeout)
		r.log.LogError(stopLog, err, nil)
		return err
	}
	r.mu.Lock()
	r.cancel, r.done, r.cfg, r.adminURL, r.siteURL, r.token = nil, nil, nil, "", "", ""
	r.mu.Unlock()
	r.log.LogFunctionEnd(stopLog, time.Since(stopStart), nil)
	return nil
}
