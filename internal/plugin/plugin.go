// Package plugin defines the unified plugin host, loader, and lifecycle manager for huan extensions.
package plugin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"plugin"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/iannil/huan/internal/config"
	"github.com/iannil/huan/internal/daemon/eventbus"
	pkgplugin "github.com/iannil/huan/pkg/plugin"
)

const (
	CategoryStatic  = "static"
	CategoryDynamic = "dynamic"
	CategoryMixed   = "mixed"
)

var (
	ErrMissingInitSymbol  = errors.New("plugin: missing InitPlugin symbol")
	ErrPluginNameConflict = errors.New("plugin: name already registered")
	ErrPluginNotFound     = fmt.Errorf("plugin: not found")
)

type (
	Plugin           = pkgplugin.Plugin
	PluginMeta       = pkgplugin.PluginMeta
	MetadataProvider = pkgplugin.MetadataProvider
	SchemaProvider   = pkgplugin.SchemaProvider
	PostBuildHook    = pkgplugin.PostBuildHook
	Schema           = pkgplugin.Schema
	FieldSchema      = pkgplugin.FieldSchema
	Registry         = pkgplugin.Registry
	LoadWarning      = pkgplugin.LoadWarning
	PluginInitFunc   func(cfg map[string]any) (interface{}, error)
	EventSubscriber  interface {
		SubscribedEvents() []eventbus.EventType
		HandleEvent(ctx context.Context, event eventbus.Event) error
	}
	GRPCPlugin interface {
		Plugin
		Capability() string
		Call(ctx context.Context, method string, payload []byte) ([]byte, error)
		Health(ctx context.Context) error
	}
	ScanAndLoadResult struct {
		Plugin Plugin
		Path   string
	}
	Loader struct {
		pluginDir string
		Warnings  []LoadWarning
	}
	PluginInfo struct {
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
	loadedPlugin struct {
		plugin         Plugin
		source, soPath string
		loadedAt       time.Time
	}
	subscriptionEntry struct {
		eventType eventbus.EventType
		handlerID string
	}
	LifecycleManager struct {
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
	PluginWatcher struct {
		dir     string
		logf    func(string, ...any)
		manager *LifecycleManager
	}
)

func NewRegistry() *Registry        { return pkgplugin.NewRegistry() }
func Find[T any](r *Registry) []T   { return pkgplugin.Find[T](r) }
func DirFromSource(s string) string { return s + "/plugins" }
func NewLoader(dir string) *Loader  { return &Loader{pluginDir: dir} }
func (l *Loader) PluginDir() string { return l.pluginDir }
func SoFileName(name string) string { return strings.ReplaceAll(name, "_", "-") + ".so" }
func PrintWarnings(w io.Writer, ws []LoadWarning) {
	for _, warning := range ws {
		fmt.Fprintf(w, "huan: plugin load warning: %s: %v\n", warning.Name, warning.Err)
	}
}
func PrintConfigWarnings(w io.Writer, ws []string) {
	for _, s := range ws {
		fmt.Fprintf(w, "huan: plugin config warning: %s\n", s)
	}
}
func ShouldLoadInCategory(cat, mode string) bool {
	return cat == CategoryMixed || (cat == CategoryStatic && mode == "build") || (cat != CategoryStatic && mode == "daemon")
}
func HuanHome() string {
	if h := strings.TrimSpace(os.Getenv("HUAN_HOME")); h != "" {
		return h
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".huan")
	}
	return ""
}
func (l *Loader) searchDirs() (dirs []string) {
	if hh := HuanHome(); hh != "" {
		dirs = append(dirs, filepath.Join(hh, "plugins"))
	}
	if l.pluginDir != "" && !slices.Contains(dirs, l.pluginDir) {
		dirs = append(dirs, l.pluginDir)
	}
	return dirs
}
func (l *Loader) Resolve(soFile string) string {
	for _, d := range l.searchDirs() {
		if p := filepath.Join(d, soFile); func() bool { fi, err := os.Stat(p); return err == nil && !fi.IsDir() }() {
			return p
		}
	}
	return ""
}
func (l *Loader) LoadPlugin(path string, pluginCfg map[string]any) (Plugin, error) {
	p, err := plugin.Open(path)
	if err != nil {
		return nil, fmt.Errorf("plugin: open %s: %w", path, err)
	}
	sym, err := p.Lookup("InitPlugin")
	if err != nil {
		return nil, fmt.Errorf("plugin: %s: %w", path, ErrMissingInitSymbol)
	}
	initFn, ok := sym.(func(map[string]any) (interface{}, error))
	if !ok {
		return nil, fmt.Errorf("plugin: %s: InitPlugin has wrong signature (got %T)", path, sym)
	}
	if pluginCfg == nil {
		pluginCfg = map[string]any{}
	}
	raw, err := initFn(pluginCfg)
	if err != nil {
		return nil, fmt.Errorf("plugin: %s init: %w", path, err)
	}
	if raw == nil {
		return nil, fmt.Errorf("plugin: %s: InitPlugin returned nil", path)
	}
	if inst, ok := raw.(Plugin); ok {
		return inst, nil
	}
	return nil, fmt.Errorf("plugin: %s: InitPlugin returned %T which does not implement Plugin", path, raw)
}
func (l *Loader) ScanAndLoad() ([]ScanAndLoadResult, error) {
	return l.scanSOFiles(func(name string) (string, map[string]any, bool) { return name, nil, true })
}
func (l *Loader) ScanAndLoadByCategory(pluginConfigs map[string]config.PluginConfig, categories ...string) ([]ScanAndLoadResult, error) {
	return l.scanSOFiles(func(fileName string) (string, map[string]any, bool) {
		key := strings.ReplaceAll(strings.TrimSuffix(fileName, ".so"), "-", "_")
		pc, ok := pluginConfigs[key]
		if !ok {
			return "", nil, false
		}
		cat := pc.Category
		if cat == "" {
			cat = CategoryDynamic
		}
		return key, pc.Config, slices.Contains(categories, cat)
	})
}
func (l *Loader) scanSOFiles(match func(string) (string, map[string]any, bool)) (results []ScanAndLoadResult, err error) {
	l.Warnings = nil
	seen := map[string]bool{}
	for _, dir := range l.searchDirs() {
		entries, err := os.ReadDir(dir)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, fmt.Errorf("plugin: scan dir %s: %w", dir, err)
		}
		for _, e := range entries {
			if e.IsDir() || filepath.Ext(e.Name()) != ".so" {
				continue
			}
			if key, cfg, ok := match(e.Name()); ok && !seen[key] {
				fullPath := filepath.Join(dir, e.Name())
				if p, err := l.LoadPlugin(fullPath, cfg); err != nil {
					l.Warnings = append(l.Warnings, LoadWarning{Name: e.Name(), Err: err})
				} else {
					seen[key] = true
					results = append(results, ScanAndLoadResult{Plugin: p, Path: fullPath})
				}
			}
		}
	}
	return results, nil
}
func NewRegistryFromConfig(cfg *config.Config, sourceDir, pluginDirOverride string) (*Registry, error) {
	r, dir := NewRegistry(), DirFromSource(sourceDir)
	if pluginDirOverride != "" {
		dir = pluginDirOverride
	}
	loader := NewLoader(dir)
	results, err := loader.ScanAndLoadByCategory(cfg.Plugins, CategoryStatic, CategoryMixed)
	if err != nil {
		return nil, fmt.Errorf("plugin: scan static plugins: %w", err)
	}
	r.Warnings = append(r.Warnings, loader.Warnings...)
	for _, res := range results {
		if name := res.Plugin.Name(); func() bool { _, ok := r.Get(name); return ok }() {
			fmt.Fprintf(os.Stderr, "huan: plugin %q: name conflict, skipping\n", name)
		} else if err := r.Register(res.Plugin); err != nil {
			fmt.Fprintf(os.Stderr, "huan: plugin %q: register error: %v\n", name, err)
		}
	}
	errs, warns := ValidateRawConfigs(r, cfg.Plugins, func(name string) bool { return loader.Resolve(SoFileName(name)) != "" })
	r.ConfigWarnings = append(r.ConfigWarnings, warns...)
	if len(errs) > 0 {
		return nil, fmt.Errorf("plugin config errors:\n  - %s", strings.Join(errs, "\n  - "))
	}
	return r, nil
}
func ValidateConfig(name string, schema Schema, raw map[string]any) (issues []string) {
	known := make(map[string]*FieldSchema, len(schema.Fields))
	for i := range schema.Fields {
		f := &schema.Fields[i]
		known[f.Key] = f
		if !f.Required {
			continue
		}
		if val, exists := raw[f.Key]; !exists {
			issues = append(issues, fmt.Sprintf("plugin %q: missing required field %q", name, f.Key))
		} else if val == nil || val == "" || val == 0 {
			issues = append(issues, fmt.Sprintf("plugin %q: required field %q is empty", name, f.Key))
		} else if err := checkType(name, f.Key, f.Type, val); err != "" {
			issues = append(issues, err)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(raw)) {
		if fs, ok := known[key]; !ok {
			issues = append(issues, fmt.Sprintf("WARN: plugin %q: unknown field %q", name, key))
		} else if !fs.Required {
			if err := checkType(name, key, fs.Type, raw[key]); err != "" {
				issues = append(issues, err)
			}
		}
	}
	return issues
}
func checkType(name, key, expected string, val any) string {
	if val == nil {
		return fmt.Sprintf("plugin %q: field %q is nil, want %s", name, key, expected)
	}
	actual := reflect.TypeOf(val).String()
	switch v := val.(type) {
	case int, int64:
		actual = "int"
	case float64:
		if v == float64(int64(v)) {
			actual = "int"
		}
	case []string:
		actual = "string_slice"
	case []any:
		if !slices.ContainsFunc(v, func(e any) bool { _, ok := e.(string); return !ok }) {
			actual = "string_slice"
		}
	case map[string]any:
		actual = "map"
	}
	if actual != expected {
		return fmt.Sprintf("plugin %q: field %q: got %s, want %s", name, key, actual, expected)
	}
	return ""
}
func ValidateRawConfigs(registry *Registry, rawConfigs map[string]config.PluginConfig, soExists func(name string) bool) (errs, warnings []string) {
	for name, pc := range rawConfigs {
		p, ok := registry.Get(name)
		if !ok {
			if soExists == nil || !soExists(name) {
				warnings = append(warnings, fmt.Sprintf("plugin %q: declared in yaml but no .so found in $HUAN_HOME or plugins/", name))
			}
		} else if sp, ok := p.(SchemaProvider); ok {
			raw := maps.Clone(pc.Config)
			delete(raw, "category")
			for _, issue := range ValidateConfig(name, sp.ConfigSchema(), raw) {
				if w, ok := strings.CutPrefix(issue, "WARN: "); ok {
					warnings = append(warnings, w)
				} else {
					errs = append(errs, issue)
				}
			}
		}
	}
	return errs, warnings
}

func NewLifecycleManager(registry *Registry, loader *Loader, bus eventbus.EventBus) *LifecycleManager {
	return &LifecycleManager{registry: registry, loader: loader, bus: bus, pluginDir: loader.PluginDir(), loaded: map[string]*loadedPlugin{}, subscriptionIDs: map[string][]subscriptionEntry{}}
}
func (m *LifecycleManager) SetCapabilityDetector(fn func(Plugin) string) {
	m.mu.Lock()
	m.detectCapabilityFn = fn
	m.mu.Unlock()
}

type pendingPluginEvent struct {
	topic   eventbus.EventType
	payload map[string]any
}

func (m *LifecycleManager) trackLoadedLocked(p Plugin, source, soPath string) pendingPluginEvent {
	name := p.Name()
	m.loaded[name] = &loadedPlugin{plugin: p, source: source, soPath: soPath, loadedAt: time.Now()}
	payload := map[string]any{"name": name, "source": source}
	if soPath != "" {
		payload["path"] = soPath
	}
	return pendingPluginEvent{topic: eventbus.EventPluginLoaded, payload: payload}
}
func (m *LifecycleManager) publishBatch(ctx context.Context, events []pendingPluginEvent) {
	for _, ev := range events {
		m.publish(ctx, ev.topic, ev.payload)
	}
}
func (m *LifecycleManager) removeLoadedLocked(name string) {
	m.unsubscribePluginEvents(name)
	m.registry.Unregister(name)
	delete(m.loaded, name)
}
func (m *LifecycleManager) Start(ctx context.Context) error {
	m.mu.Lock()
	var events []pendingPluginEvent
	for _, p := range m.registry.All() {
		if _, exists := m.loaded[p.Name()]; !exists {
			events = append(events, m.trackLoadedLocked(p, "compiled", ""))
		}
	}
	results, err := m.loader.ScanAndLoad()
	if err != nil {
		m.mu.Unlock()
		m.publishBatch(ctx, events)
		m.publish(ctx, eventbus.EventPluginError, map[string]any{"error": err.Error()})
		return fmt.Errorf("lifecycle: scan plugins: %w", err)
	}
	if len(m.loader.Warnings) > 0 {
		m.registry.Warnings = append(m.registry.Warnings, m.loader.Warnings...)
		if m.OnWarnings != nil {
			m.OnWarnings(m.loader.Warnings)
		}
	}
	for _, res := range results {
		if name := res.Plugin.Name(); func() bool { _, ok := m.registry.Get(name); return ok }() {
			fmt.Fprintf(os.Stderr, "huan: plugin %q: name conflict with compiled plugin, skipping\n", name)
			events = append(events, pendingPluginEvent{eventbus.EventPluginError, map[string]any{"name": name, "error": "name conflict with compiled plugin"}})
		} else {
			_ = m.registry.Register(res.Plugin)
			events = append(events, m.trackLoadedLocked(res.Plugin, "loaded", res.Path))
		}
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
	m.mu.Unlock()
	m.publishBatch(ctx, events)
	return nil
}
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
			m.removeLoadedLocked(name)
		}
	}
}
func (m *LifecycleManager) confineSOPath(soPath string) (string, error) {
	cleanPath, cleanDir := filepath.Clean(soPath), filepath.Clean(m.pluginDir)
	if !filepath.IsAbs(cleanPath) {
		cleanPath = filepath.Join(cleanDir, cleanPath)
	}
	resolve := func(p string) (string, error) {
		abs, err := filepath.Abs(p)
		if err == nil {
			if r, e := filepath.EvalSymlinks(abs); e == nil {
				return r, nil
			}
		}
		return abs, err
	}
	absDir, err := resolve(cleanDir)
	if err != nil {
		return "", err
	}
	absPath, err := resolve(cleanPath)
	if err != nil {
		return "", err
	}
	if rel, err := filepath.Rel(absDir, absPath); err != nil || filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("plugin: path %q is outside plugin directory %q", soPath, m.pluginDir)
	}
	return cleanPath, nil
}
func (m *LifecycleManager) registerLoaded(p Plugin, soPath string, checkConflict bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if checkConflict {
		if _, exists := m.registry.Get(p.Name()); exists {
			return ErrPluginNameConflict
		}
	}
	if err := m.registry.Register(p); err != nil {
		return err
	}
	m.loaded[p.Name()] = &loadedPlugin{plugin: p, source: "loaded", soPath: soPath, loadedAt: time.Now()}
	m.subscribePluginEvents(p)
	return nil
}
func (m *LifecycleManager) requireLoaded(name, action string) (*loadedPlugin, error) {
	lp, exists := m.loaded[name]
	if !exists {
		return nil, ErrPluginNotFound
	}
	if lp.source == "compiled" {
		return nil, fmt.Errorf("plugin %q: cannot %s compiled plugin", name, action)
	}
	return lp, nil
}
func (m *LifecycleManager) Load(soPath string, pluginCfg map[string]any) (Plugin, error) {
	cleanPath, err := m.confineSOPath(soPath)
	if err != nil {
		m.publish(context.Background(), eventbus.EventPluginError, map[string]any{"path": soPath, "error": "path is outside plugin directory"})
		return nil, err
	}
	p, err := m.loader.LoadPlugin(cleanPath, pluginCfg)
	if err != nil {
		m.publish(context.Background(), eventbus.EventPluginError, map[string]any{"path": soPath, "error": err.Error()})
		return nil, err
	}
	if err := m.registerLoaded(p, cleanPath, true); err != nil {
		return nil, err
	}
	m.publish(context.Background(), eventbus.EventPluginLoaded, map[string]any{"name": p.Name(), "source": "loaded", "path": cleanPath})
	return p, nil
}
func (m *LifecycleManager) Unload(name string) error {
	m.mu.Lock()
	if _, err := m.requireLoaded(name, "unload"); err != nil {
		m.mu.Unlock()
		return err
	}
	m.removeLoadedLocked(name)
	m.mu.Unlock()
	m.publish(context.Background(), eventbus.EventPluginUnloaded, map[string]any{"name": name})
	return nil
}
func (m *LifecycleManager) Reload(name, newSO string, pluginCfg map[string]any) (err error) {
	m.mu.Lock()
	lp, err := m.requireLoaded(name, "reload")
	if err != nil {
		m.mu.Unlock()
		return err
	}
	cleanPath, err := m.confineSOPath(newSO)
	if err != nil {
		m.mu.Unlock()
		return err
	}
	oldPlugin, oldSO, expectedLP := lp.plugin, lp.soPath, lp
	m.unsubscribePluginEvents(name)
	m.registry.Unregister(name)
	m.mu.Unlock()
	stillPresent := func() bool {
		return m.loaded[name] == expectedLP
	}
	defer func() {
		if err != nil {
			m.mu.Lock()
			if stillPresent() {
				_ = m.registry.Register(oldPlugin)
				m.loaded[oldPlugin.Name()] = &loadedPlugin{plugin: oldPlugin, source: "loaded", soPath: oldSO, loadedAt: time.Now()}
				m.subscribePluginEvents(oldPlugin)
			}
			m.mu.Unlock()
		}
	}()
	newPlugin, err := m.loader.LoadPlugin(cleanPath, pluginCfg)
	if err != nil {
		return fmt.Errorf("reload: %w (rolled back)", err)
	}
	if newName := newPlugin.Name(); newName != name {
		return fmt.Errorf("reload: plugin name changed from %q to %q (use Unload+Load instead)", name, newName)
	}
	m.mu.Lock()
	if !stillPresent() {
		m.mu.Unlock()
		return ErrPluginNotFound
	}
	if err = m.registry.Register(newPlugin); err != nil {
		m.mu.Unlock()
		return fmt.Errorf("reload: register %q: %w (rolled back)", newPlugin.Name(), err)
	}
	m.loaded[newPlugin.Name()] = &loadedPlugin{plugin: newPlugin, source: "loaded", soPath: cleanPath, loadedAt: time.Now()}
	m.subscribePluginEvents(newPlugin)
	m.mu.Unlock()
	m.publish(context.Background(), eventbus.EventPluginReloaded, map[string]any{"old_name": name, "new_name": newPlugin.Name(), "path": cleanPath})
	return nil
}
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
	if es, ok := p.(EventSubscriber); m.bus != nil && ok {
		if events := es.SubscribedEvents(); len(events) > 0 {
			entries := make([]subscriptionEntry, len(events))
			for i, evt := range events {
				entries[i] = subscriptionEntry{eventType: evt, handlerID: m.bus.Subscribe(evt, es.HandleEvent)}
			}
			m.subscriptionIDs[p.Name()] = entries
		}
	}
}
func (m *LifecycleManager) unsubscribePluginEvents(name string) {
	if m.bus != nil {
		for _, e := range m.subscriptionIDs[name] {
			m.bus.Unsubscribe(e.eventType, e.handlerID)
		}
		delete(m.subscriptionIDs, name)
	}
}
func (m *LifecycleManager) publish(ctx context.Context, eventType eventbus.EventType, payload map[string]any) {
	if m.bus != nil {
		_ = m.bus.Publish(ctx, eventbus.Event{Type: eventType, Timestamp: time.Now(), Payload: payload})
	}
}

func NewPluginWatcher(dir string, manager *LifecycleManager, logf func(string, ...any)) *PluginWatcher {
	if logf == nil {
		stderr := os.Stderr
		logf = func(format string, a ...any) { fmt.Fprintf(stderr, format, a...) }
	}
	return &PluginWatcher{dir: dir, logf: logf, manager: manager}
}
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
			fn := map[bool]func(){true: w.handleCreateOrModify}[event.Has(fsnotify.Create) || event.Has(fsnotify.Write)]
			if fn == nil && event.Has(fsnotify.Remove) {
				fn = w.handleRemove
			}
			if fn != nil {
				if debounce != nil {
					debounce.Stop()
				}
				debounce = time.AfterFunc(500*time.Millisecond, fn)
			}
		case err, ok := <-watcher.Errors:
			if !ok {
				return nil
			}
			w.logf("plugin watcher: error: %v\n", err)
		}
	}
}
func (w *PluginWatcher) handleCreateOrModify() {
	var events []pendingPluginEvent
	w.manager.mu.Lock()
	entries, err := os.ReadDir(w.dir)
	if err != nil {
		w.manager.mu.Unlock()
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
		} else if _, exists := w.manager.registry.Get(p.Name()); exists {
			w.logf("plugin watcher: %q: name conflict, skipping\n", p.Name())
		} else {
			_ = w.manager.registry.Register(p)
			events = append(events, w.manager.trackLoadedLocked(p, "loaded", soPath))
			w.manager.subscribePluginEvents(p)
			w.logf("plugin watcher: loaded %q from %s\n", p.Name(), soPath)
		}
	}
	w.manager.mu.Unlock()
	w.manager.publishBatch(context.Background(), events)
}
func (w *PluginWatcher) handleRemove() {
	var events []pendingPluginEvent
	w.manager.mu.Lock()
	for name, lp := range w.manager.loaded {
		if lp.source == "loaded" {
			if _, err := os.Stat(lp.soPath); err != nil {
				w.manager.removeLoadedLocked(name)
				events = append(events, pendingPluginEvent{eventbus.EventPluginUnloaded, map[string]any{"name": name}})
				w.logf("plugin watcher: unloaded %q (%s removed)\n", name, lp.soPath)
			}
		}
	}
	w.manager.mu.Unlock()
	w.manager.publishBatch(context.Background(), events)
}
