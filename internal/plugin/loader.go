package plugin

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"plugin"
	"slices"
	"strings"

	"github.com/iannil/huan/internal/config"
)

var (
	ErrMissingInitSymbol  = errors.New("plugin: missing InitPlugin symbol")
	ErrPluginNameConflict = errors.New("plugin: name already registered")
)

const (
	CategoryStatic  = "static"
	CategoryDynamic = "dynamic"
	CategoryMixed   = "mixed"
)

// ShouldLoadInCategory reports whether a plugin category should load in mode ("build" or "daemon").
func ShouldLoadInCategory(pluginCategory, mode string) bool {
	switch pluginCategory {
	case CategoryStatic:
		return mode == "build"
	case CategoryMixed:
		return true
	default:
		return mode == "daemon"
	}
}

// PluginInitFunc is the exported symbol every .so plugin must define.
type PluginInitFunc func(cfg map[string]any) (interface{}, error)

// Loader discovers and loads .so plugin files from configured directories.
type Loader struct {
	pluginDir string
	Warnings  []LoadWarning
}

// NewLoader creates a Loader scanning pluginDir for .so files.
func NewLoader(pluginDir string) *Loader { return &Loader{pluginDir: pluginDir} }

// PluginDir returns the project-level plugin directory path.
func (l *Loader) PluginDir() string { return l.pluginDir }

// HuanHome returns $HUAN_HOME or ~/.huan, or "" if undetermined.
func HuanHome() string {
	if h := strings.TrimSpace(os.Getenv("HUAN_HOME")); h != "" {
		return h
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".huan")
	}
	return ""
}

// SoFileName maps a yaml plugin key (underscores) to its .so filename (hyphens).
func SoFileName(name string) string { return strings.ReplaceAll(name, "_", "-") + ".so" }

func (l *Loader) searchDirs() []string {
	var dirs []string
	if hh := HuanHome(); hh != "" {
		dirs = append(dirs, filepath.Join(hh, "plugins"))
	}
	if l.pluginDir != "" && !slices.Contains(dirs, l.pluginDir) {
		dirs = append(dirs, l.pluginDir)
	}
	return dirs
}

// Resolve locates soFile in $HUAN_HOME/plugins first, then project pluginDir.
func (l *Loader) Resolve(soFile string) string {
	for _, d := range l.searchDirs() {
		p := filepath.Join(d, soFile)
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p
		}
	}
	return ""
}

// LoadPlugin opens a .so file, looks up InitPlugin, and invokes it with pluginCfg.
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
		pluginCfg = make(map[string]any)
	}
	raw, err := initFn(pluginCfg)
	if err != nil {
		return nil, fmt.Errorf("plugin: %s init: %w", path, err)
	}
	if raw == nil {
		return nil, fmt.Errorf("plugin: %s: InitPlugin returned nil", path)
	}
	inst, ok := raw.(Plugin)
	if !ok {
		return nil, fmt.Errorf("plugin: %s: InitPlugin returned %T which does not implement Plugin", path, raw)
	}
	return inst, nil
}

// ScanAndLoadResult pairs a loaded plugin with its .so filesystem path.
type ScanAndLoadResult struct {
	Plugin Plugin
	Path   string
}

// ScanAndLoad loads all .so files from searchDirs, collecting failures in Warnings.
func (l *Loader) ScanAndLoad() ([]ScanAndLoadResult, error) {
	return l.scanSOFiles(func(name string) (string, map[string]any, bool) { return name, nil, true })
}

// ScanAndLoadByCategory loads .so files whose configured category matches categories.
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

func (l *Loader) scanSOFiles(match func(fileName string) (key string, cfg map[string]any, ok bool)) ([]ScanAndLoadResult, error) {
	var results []ScanAndLoadResult
	l.Warnings = nil
	seen := make(map[string]bool)
	for _, dir := range l.searchDirs() {
		entries, err := os.ReadDir(dir)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, fmt.Errorf("plugin: scan dir %s: %w", dir, err)
		}
		for _, entry := range entries {
			if entry.IsDir() || filepath.Ext(entry.Name()) != ".so" {
				continue
			}
			key, cfg, ok := match(entry.Name())
			if !ok || seen[key] {
				continue
			}
			fullPath := filepath.Join(dir, entry.Name())
			p, err := l.LoadPlugin(fullPath, cfg)
			if err != nil {
				l.Warnings = append(l.Warnings, LoadWarning{Name: entry.Name(), Err: err})
				continue
			}
			seen[key] = true
			results = append(results, ScanAndLoadResult{Plugin: p, Path: fullPath})
		}
	}
	return results, nil
}
