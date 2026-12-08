// Package plugin provides canonical type definitions for the huan plugin system.
package plugin

import (
	"context"
	"fmt"
	"html/template"
	"io/fs"
	"slices"
	"sort"
)

// Plugin is the base interface every plugin satisfies.
type Plugin interface{ Name() string }

// LoadWarning records one .so that failed to load during a directory scan.
type LoadWarning struct {
	Name string
	Err  error
}

// Registry holds plugins keyed by Name() in deterministic registration order.
type Registry struct {
	plugins        map[string]Plugin
	order          []string
	Warnings       []LoadWarning
	ConfigWarnings []string
}

// NewRegistry returns an empty Registry.
func NewRegistry() *Registry { return &Registry{plugins: make(map[string]Plugin)} }

// Register adds a plugin to the registry, rejecting nil, empty, or duplicate names.
func (r *Registry) Register(p Plugin) error {
	if p == nil {
		return fmt.Errorf("plugin: register nil")
	}
	name := p.Name()
	if name == "" {
		return fmt.Errorf("plugin: empty name")
	}
	if _, exists := r.plugins[name]; exists {
		return fmt.Errorf("plugin: duplicate registration %q", name)
	}
	r.plugins[name] = p
	r.order = append(r.order, name)
	return nil
}

// Get returns the plugin with the given name and a found flag.
func (r *Registry) Get(name string) (Plugin, bool) { p, ok := r.plugins[name]; return p, ok }

// All returns a copy of all registered plugins in registration order.
func (r *Registry) All() []Plugin {
	out := make([]Plugin, 0, len(r.order))
	for _, name := range r.order {
		out = append(out, r.plugins[name])
	}
	return out
}

// Unregister removes a plugin by name and reports whether it existed.
func (r *Registry) Unregister(name string) bool {
	if _, exists := r.plugins[name]; !exists {
		return false
	}
	delete(r.plugins, name)
	r.order = slices.DeleteFunc(r.order, func(n string) bool { return n == name })
	return true
}

// Names returns all registered plugin names in registration order.
func (r *Registry) Names() []string { return slices.Clone(r.order) }

// SortedNames returns registered plugin names in lexicographic order.
func (r *Registry) SortedNames() []string {
	out := r.Names()
	sort.Strings(out)
	return out
}

// Find returns all registered plugins implementing capability T in registration order.
func Find[T any](r *Registry) []T {
	var out []T
	for _, p := range r.All() {
		if t, ok := p.(T); ok {
			out = append(out, t)
		}
	}
	return out
}

// PluginMeta carries human-readable metadata for a plugin.
type PluginMeta struct {
	Version    string   `json:"version"`
	Author     string   `json:"author"`
	RepoURL    string   `json:"repoURL"`
	License    string   `json:"license"`
	Tags       []string `json:"tags"`
	IsOfficial bool     `json:"isOfficial"`
}

// MetadataProvider exposes plugin metadata.
type MetadataProvider interface{ PluginMetadata() PluginMeta }

// SchemaProvider declares a plugin's config schema.
type SchemaProvider interface{ ConfigSchema() Schema }

// Schema describes the full config shape a plugin expects.
type Schema struct{ Fields []FieldSchema }

// FieldSchema describes a single config field.
type FieldSchema struct {
	Key, Type, Description, EnvVarHint string
	Required, Sensitive                bool
	Default                            any
}

// PostBuildHook is invoked after build output files are written.
type PostBuildHook interface {
	Plugin
	OnOutputWritten(ctx context.Context, outputDir string) error
}

// OutputDelta tells an IncrementalPostBuildHook what changed since the previous build.
type OutputDelta struct {
	Full             bool
	Changed, Removed []string
}

// OutputReport is returned by IncrementalPostBuildHook.ProcessOutput.
type OutputReport struct{ Unsettled []string }

// IncrementalPostBuildHook processes only changed and removed output paths.
type IncrementalPostBuildHook interface {
	PostBuildHook
	ProcessOutput(ctx context.Context, outputDir string, delta OutputDelta) (OutputReport, error)
}

// Exporter exports site content into offline document formats.
type Exporter interface {
	Plugin
	Export(ctx context.Context, req ExportRequest) (ExportResult, error)
}

// ExportRequest carries invocation-time parameters for Exporter.Export.
type ExportRequest struct {
	SourceDir, Type, Format, Level, Slug string
	Volume, Jobs                         int
	Force                                bool
}

// ExportItem describes one generated export artifact.
type ExportItem struct{ Path, Lang, Format, Slug string }

// ExportFailure pairs a failed export item with its error message.
type ExportFailure struct {
	Item ExportItem
	Err  string
}

// ExportResult reports the outcome of an export batch.
type ExportResult struct {
	Succeeded, Skipped []ExportItem
	Failed             []ExportFailure
	Warnings           []string
}

// ThemePlugin provides templates, template functions, and static assets.
type ThemePlugin interface {
	Plugin
	Info() map[string]any
	Templates() []map[string]string
	FuncMap() template.FuncMap
	Assets() fs.FS
}

// ThemeInfo carries theme metadata.
type ThemeInfo struct {
	Name        string   `json:"name"`
	Version     string   `json:"version"`
	Author      string   `json:"author"`
	Description string   `json:"description"`
	Screenshot  string   `json:"screenshot,omitempty"`
	Tags        []string `json:"tags,omitempty"`
	MinHuanVer  string   `json:"minHuanVer,omitempty"`
}

// TemplateEntry describes a single template file.
type TemplateEntry struct{ Path, Content string }

// ThemeHooks injects optional lifecycle hooks into the render pipeline.
type ThemeHooks interface {
	BeforeRender(ctx context.Context) error
	AfterRender(ctx context.Context) error
}

// ShortcodeHandler renders a shortcode invocation.
type ShortcodeHandler func(ctx ShortcodeContext) (string, error)

// ShortcodeContext carries parameters and inner content for a shortcode.
type ShortcodeContext struct {
	Params map[string]string
	Inner  string
}

// ShortcodeProvider registers custom theme shortcodes.
type ShortcodeProvider interface {
	Shortcodes() map[string]ShortcodeHandler
}
