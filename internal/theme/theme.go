// Package theme manages ThemePlugin plugins and metadata decoding.
package theme

import (
	"fmt"
	"sync"

	"github.com/iannil/huan/internal/plugin"
	pkgplugin "github.com/iannil/huan/pkg/plugin"
)

type (
	ThemePlugin       = pkgplugin.ThemePlugin
	ThemeHooks        = pkgplugin.ThemeHooks
	ShortcodeProvider = pkgplugin.ShortcodeProvider
)

// ThemeInfo carries decoded theme metadata.
type ThemeInfo struct {
	Name        string
	Version     string
	Author      string
	Description string
	Screenshot  string
	Tags        []string
	MinHuanVer  string
}

// TemplateEntry carries a decoded template path and content.
type TemplateEntry struct {
	Path    string
	Content string
}

// DecodeInfo parses a map returned by ThemePlugin.Info() into ThemeInfo.
func DecodeInfo(m map[string]any) ThemeInfo {
	str := func(k string) string { s, _ := m[k].(string); return s }
	return ThemeInfo{
		Name: str("Name"), Version: str("Version"), Author: str("Author"),
		Description: str("Description"), Screenshot: str("Screenshot"),
		Tags: toStringSlice(m["Tags"]), MinHuanVer: str("MinHuanVer"),
	}
}

// DecodeTemplates parses template entries returned by ThemePlugin.Templates().
func DecodeTemplates(entries []map[string]string) []TemplateEntry {
	out := make([]TemplateEntry, 0, len(entries))
	for _, e := range entries {
		out = append(out, TemplateEntry{Path: e["path"], Content: e["content"]})
	}
	return out
}

func toStringSlice(v any) []string {
	switch s := v.(type) {
	case []string:
		return s
	case []any:
		out := make([]string, 0, len(s))
		for _, item := range s {
			if str, ok := item.(string); ok {
				out = append(out, str)
			}
		}
		return out
	default:
		return nil
	}
}

// Manager tracks the active ThemePlugin from a plugin Registry.
type Manager struct {
	mu         sync.RWMutex
	registry   *plugin.Registry
	active     ThemePlugin
	activeName string
}

// NewManager creates a theme Manager backed by registry.
func NewManager(registry *plugin.Registry) *Manager { return &Manager{registry: registry} }

// Activate activates the named ThemePlugin from the registry.
func (m *Manager) Activate(name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.registry.Get(name)
	if !ok {
		return fmt.Errorf("theme: plugin %q not found", name)
	}
	tp, ok := p.(ThemePlugin)
	if !ok {
		return fmt.Errorf("theme: plugin %q does not implement ThemePlugin", name)
	}
	m.active, m.activeName = tp, name
	return nil
}

// Deactivate clears the active theme.
func (m *Manager) Deactivate() {
	m.mu.Lock()
	m.active, m.activeName = nil, ""
	m.mu.Unlock()
}

// Active returns the currently active ThemePlugin.
func (m *Manager) Active() ThemePlugin {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.active
}

// ActiveName returns the name of the currently active theme.
func (m *Manager) ActiveName() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.activeName
}

// ListAvailable returns all registered ThemePlugin instances.
func (m *Manager) ListAvailable() []ThemePlugin { return plugin.Find[ThemePlugin](m.registry) }
