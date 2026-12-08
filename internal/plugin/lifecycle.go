package plugin

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/iannil/huan/internal/daemon/eventbus"
)

var ErrPluginNotFound = fmt.Errorf("plugin: not found")

// PluginInfo is the metadata returned by LifecycleManager.List().
type PluginInfo struct {
	Name       string   `json:"name"`
	Version    string   `json:"version"`
	Source     string   `json:"source"`
	Capability string   `json:"capability,omitempty"`
	Status     string   `json:"status"`
	LoadedAt   string   `json:"loadedAt,omitempty"`
	Error      string   `json:"error,omitempty"`
	Author     string   `json:"author,omitempty"`
	RepoURL    string   `json:"repoURL,omitempty"`
	License    string   `json:"license,omitempty"`
	Tags       []string `json:"tags,omitempty"`
}

type loadedPlugin struct {
	plugin         Plugin
	source, soPath string
	loadedAt       time.Time
}

type subscriptionEntry struct {
	eventType eventbus.EventType
	handlerID string
}

// LifecycleManager manages plugin discovery, loading, unloading, reloading, and events.
type LifecycleManager struct {
	registry           *Registry
	loader             *Loader
	bus                eventbus.EventBus
	pluginDir          string
	OnWarnings         func([]LoadWarning)
	mu                 sync.Mutex
	loaded             map[string]*loadedPlugin
	watcher            *PluginWatcher
	watchCtx           context.Context
	watchCancel        context.CancelFunc
	detectCapabilityFn func(Plugin) string
	subscriptionIDs    map[string][]subscriptionEntry
}

// NewLifecycleManager creates a LifecycleManager.
func NewLifecycleManager(registry *Registry, loader *Loader, bus eventbus.EventBus) *LifecycleManager {
	return &LifecycleManager{
		registry: registry, loader: loader, bus: bus, pluginDir: loader.PluginDir(),
		loaded: make(map[string]*loadedPlugin), subscriptionIDs: make(map[string][]subscriptionEntry),
	}
}

// SetCapabilityDetector registers a callback returning capability labels for List().
func (m *LifecycleManager) SetCapabilityDetector(fn func(Plugin) string) {
	m.mu.Lock()
	m.detectCapabilityFn = fn
	m.mu.Unlock()
}

func (m *LifecycleManager) trackLoaded(ctx context.Context, p Plugin, source, soPath string) {
	name := p.Name()
	m.loaded[name] = &loadedPlugin{plugin: p, source: source, soPath: soPath, loadedAt: time.Now()}
	payload := map[string]any{"name": name, "source": source}
	if soPath != "" {
		payload["path"] = soPath
	}
	m.publishUnsafe(ctx, eventbus.EventPluginLoaded, payload)
}

// Start tracks compiled plugins, loads .so plugins, starts hot-reload watching, and subscribes events.
func (m *LifecycleManager) Start(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, p := range m.registry.All() {
		if _, exists := m.loaded[p.Name()]; !exists {
			m.trackLoaded(ctx, p, "compiled", "")
		}
	}
	results, err := m.loader.ScanAndLoad()
	if err != nil {
		m.publishUnsafe(ctx, eventbus.EventPluginError, map[string]any{"error": err.Error()})
		return fmt.Errorf("lifecycle: scan plugins: %w", err)
	}
	if len(m.loader.Warnings) > 0 {
		m.registry.Warnings = append(m.registry.Warnings, m.loader.Warnings...)
		if m.OnWarnings != nil {
			m.OnWarnings(m.loader.Warnings)
		}
	}
	for _, res := range results {
		name := res.Plugin.Name()
		if _, exists := m.registry.Get(name); exists {
			fmt.Fprintf(os.Stderr, "huan: plugin %q: name conflict with compiled plugin, skipping\n", name)
			m.publishUnsafe(ctx, eventbus.EventPluginError, map[string]any{"name": name, "error": "name conflict with compiled plugin"})
			continue
		}
		_ = m.registry.Register(res.Plugin)
		m.trackLoaded(ctx, res.Plugin, "loaded", res.Path)
	}
	m.watchCtx, m.watchCancel = context.WithCancel(ctx)
	stderr := os.Stderr
	m.watcher = NewPluginWatcher(m.pluginDir, m, func(f string, a ...any) { fmt.Fprintf(stderr, f, a...) })
	go func() {
		if err := m.watcher.Start(m.watchCtx); err != nil {
			fmt.Fprintf(stderr, "huan: plugin watcher: %v\n", err)
		}
	}()
	for _, p := range m.registry.All() {
		m.subscribePluginEvents(p)
	}
	return nil
}

// Stop cancels watching, unsubscribes handlers, and unloads runtime-loaded plugins.
func (m *LifecycleManager) Stop() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.watchCancel != nil {
		m.watchCancel()
	}
	for name := range m.subscriptionIDs {
		m.unsubscribePluginEvents(name)
	}
	for name, lp := range m.loaded {
		if lp.source != "compiled" {
			m.registry.Unregister(name)
			delete(m.loaded, name)
		}
	}
}

// Load validates soPath within pluginDir, loads and registers the .so plugin, and subscribes events.
func (m *LifecycleManager) Load(soPath string, pluginCfg map[string]any) (Plugin, error) {
	cleanPath, cleanDir := filepath.Clean(soPath), filepath.Clean(m.pluginDir)
	if !filepath.IsAbs(cleanPath) {
		cleanPath = filepath.Join(cleanDir, cleanPath)
	}
	if rel, err := filepath.Rel(cleanDir, cleanPath); err != nil || filepath.IsAbs(rel) || strings.HasPrefix(rel, "..") {
		m.publish(context.Background(), eventbus.EventPluginError, map[string]any{"path": soPath, "error": "path is outside plugin directory"})
		return nil, fmt.Errorf("plugin: path %q is outside plugin directory %q", soPath, m.pluginDir)
	}
	p, err := m.loader.LoadPlugin(cleanPath, pluginCfg)
	if err != nil {
		m.publish(context.Background(), eventbus.EventPluginError, map[string]any{"path": soPath, "error": err.Error()})
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.registry.Get(p.Name()); exists {
		return nil, ErrPluginNameConflict
	}
	if err := m.registry.Register(p); err != nil {
		return nil, err
	}
	m.trackLoaded(context.Background(), p, "loaded", cleanPath)
	m.subscribePluginEvents(p)
	return p, nil
}

// Unload removes a runtime-loaded plugin by name.
func (m *LifecycleManager) Unload(name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	lp, exists := m.loaded[name]
	if !exists {
		return ErrPluginNotFound
	}
	if lp.source == "compiled" {
		return fmt.Errorf("plugin %q: cannot unload compiled plugin", name)
	}
	m.unsubscribePluginEvents(name)
	m.registry.Unregister(name)
	delete(m.loaded, name)
	m.publishUnsafe(context.Background(), eventbus.EventPluginUnloaded, map[string]any{"name": name})
	return nil
}

// Reload replaces a loaded plugin with newSO, rolling back if loading fails.
func (m *LifecycleManager) Reload(name, newSO string, pluginCfg map[string]any) error {
	m.mu.Lock()
	lp, exists := m.loaded[name]
	if !exists || lp.source == "compiled" {
		m.mu.Unlock()
		if !exists {
			return ErrPluginNotFound
		}
		return fmt.Errorf("plugin %q: cannot reload compiled plugin", name)
	}
	oldPlugin, oldSO := lp.plugin, lp.soPath
	m.registry.Unregister(name)
	m.mu.Unlock()

	newPlugin, err := m.loader.LoadPlugin(newSO, pluginCfg)
	if err != nil {
		m.mu.Lock()
		_ = m.registry.Register(oldPlugin)
		m.loaded[name] = &loadedPlugin{plugin: oldPlugin, source: "loaded", soPath: oldSO, loadedAt: time.Now()}
		m.mu.Unlock()
		return fmt.Errorf("reload: %w (rolled back)", err)
	}
	m.mu.Lock()
	newName := newPlugin.Name()
	_ = m.registry.Register(newPlugin)
	delete(m.loaded, name)
	m.loaded[newName] = &loadedPlugin{plugin: newPlugin, source: "loaded", soPath: newSO, loadedAt: time.Now()}
	m.mu.Unlock()
	if newName != name {
		return fmt.Errorf("reload: plugin name changed from %q to %q (use Unload+Load instead)", name, newName)
	}
	m.publish(context.Background(), eventbus.EventPluginReloaded, map[string]any{"old_name": name, "new_name": newName, "path": newSO})
	return nil
}

// List returns metadata about all registered plugins.
func (m *LifecycleManager) List() []PluginInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, p := range m.registry.All() {
		if _, exists := m.loaded[p.Name()]; !exists {
			m.loaded[p.Name()] = &loadedPlugin{plugin: p, source: "compiled", loadedAt: time.Now()}
		}
	}
	out := make([]PluginInfo, 0, len(m.loaded))
	for name, lp := range m.loaded {
		info := PluginInfo{Name: name, Source: lp.source, Status: "active", LoadedAt: lp.loadedAt.Format(time.RFC3339)}
		if m.detectCapabilityFn != nil {
			info.Capability = m.detectCapabilityFn(lp.plugin)
		}
		if mp, ok := lp.plugin.(MetadataProvider); ok {
			meta := mp.PluginMetadata()
			info.Version, info.Author, info.RepoURL, info.License, info.Tags = meta.Version, meta.Author, meta.RepoURL, meta.License, meta.Tags
		}
		out = append(out, info)
	}
	return out
}

func (m *LifecycleManager) subscribePluginEvents(p Plugin) {
	es, ok := p.(EventSubscriber)
	if !ok {
		return
	}
	events := es.SubscribedEvents()
	if len(events) == 0 {
		return
	}
	entries := make([]subscriptionEntry, len(events))
	for i, evt := range events {
		entries[i] = subscriptionEntry{eventType: evt, handlerID: m.bus.Subscribe(evt, es.HandleEvent)}
	}
	m.subscriptionIDs[p.Name()] = entries
}

func (m *LifecycleManager) unsubscribePluginEvents(name string) {
	for _, e := range m.subscriptionIDs[name] {
		m.bus.Unsubscribe(e.eventType, e.handlerID)
	}
	delete(m.subscriptionIDs, name)
}

func (m *LifecycleManager) publish(ctx context.Context, eventType eventbus.EventType, payload map[string]any) {
	m.mu.Lock()
	m.publishUnsafe(ctx, eventType, payload)
	m.mu.Unlock()
}

func (m *LifecycleManager) publishUnsafe(ctx context.Context, eventType eventbus.EventType, payload map[string]any) {
	_ = m.bus.Publish(ctx, eventbus.Event{Type: eventType, Timestamp: time.Now(), Payload: payload})
}

// PluginWatcher watches the plugin directory for .so changes and hot-reloads via LifecycleManager.
type PluginWatcher struct {
	dir     string
	logf    func(string, ...any)
	manager *LifecycleManager
}

// NewPluginWatcher creates a PluginWatcher for dir.
func NewPluginWatcher(dir string, manager *LifecycleManager, logf func(string, ...any)) *PluginWatcher {
	if logf == nil {
		stderr := os.Stderr
		logf = func(format string, a ...any) { fmt.Fprintf(stderr, format, a...) }
	}
	return &PluginWatcher{dir: dir, logf: logf, manager: manager}
}

// Start watches dir for .so file changes with 500ms debouncing until ctx is cancelled.
func (w *PluginWatcher) Start(ctx context.Context) error {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return fmt.Errorf("plugin watcher: create fsnotify: %w", err)
	}
	defer watcher.Close()
	if fi, err := os.Stat(w.dir); err == nil && fi.IsDir() {
		if err := watcher.Add(w.dir); err != nil {
			return fmt.Errorf("plugin watcher: watch %s: %w", w.dir, err)
		}
		w.logf("plugin watcher: watching %s\n", w.dir)
	} else {
		w.logf("plugin watcher: directory %s does not exist, watching skipped\n", w.dir)
	}
	var debounce *time.Timer
	for {
		select {
		case <-ctx.Done():
			if debounce != nil {
				debounce.Stop()
			}
			return nil
		case event, ok := <-watcher.Events:
			if !ok {
				return nil
			}
			if filepath.Ext(event.Name) != ".so" {
				continue
			}
			var fn func()
			switch {
			case event.Has(fsnotify.Create), event.Has(fsnotify.Write):
				fn = w.handleCreateOrModify
			case event.Has(fsnotify.Remove):
				fn = w.handleRemove
			default:
				continue
			}
			if debounce != nil {
				debounce.Stop()
			}
			debounce = time.AfterFunc(500*time.Millisecond, fn)
		case err, ok := <-watcher.Errors:
			if !ok {
				return nil
			}
			w.logf("plugin watcher: error: %v\n", err)
		}
	}
}

func (w *PluginWatcher) handleCreateOrModify() {
	w.manager.mu.Lock()
	defer w.manager.mu.Unlock()
	entries, err := os.ReadDir(w.dir)
	if err != nil {
		w.logf("plugin watcher: read dir: %v\n", err)
		return
	}
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".so" {
			continue
		}
		if _, exists := w.manager.loaded[strings.TrimSuffix(entry.Name(), ".so")]; exists {
			continue
		}
		soPath := filepath.Join(w.dir, entry.Name())
		w.manager.mu.Unlock()
		p, err := w.manager.loader.LoadPlugin(soPath, nil)
		w.manager.mu.Lock()
		if err != nil {
			w.logf("plugin watcher: load %s: %v\n", soPath, err)
			continue
		}
		if _, exists := w.manager.registry.Get(p.Name()); exists {
			w.logf("plugin watcher: %q: name conflict, skipping\n", p.Name())
			continue
		}
		_ = w.manager.registry.Register(p)
		w.manager.trackLoaded(context.Background(), p, "loaded", soPath)
		w.logf("plugin watcher: loaded %q from %s\n", p.Name(), soPath)
	}
}

func (w *PluginWatcher) handleRemove() {
	w.manager.mu.Lock()
	defer w.manager.mu.Unlock()
	for name, lp := range w.manager.loaded {
		if lp.source == "loaded" {
			if _, err := os.Stat(lp.soPath); err != nil {
				w.manager.registry.Unregister(name)
				delete(w.manager.loaded, name)
				w.manager.publishUnsafe(context.Background(), eventbus.EventPluginUnloaded, map[string]any{"name": name})
				w.logf("plugin watcher: unloaded %q (%s removed)\n", name, lp.soPath)
			}
		}
	}
}
