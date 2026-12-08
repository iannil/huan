// Package plugin defines the unified plugin host for huan extensions.
package plugin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"strings"

	"github.com/iannil/huan/internal/config"
	"github.com/iannil/huan/internal/daemon/eventbus"
	pkgplugin "github.com/iannil/huan/pkg/plugin"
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
)

// NewRegistry returns an empty Registry.
func NewRegistry() *Registry { return pkgplugin.NewRegistry() }

// Find returns all registered plugins implementing capability T in registration order.
func Find[T any](r *Registry) []T { return pkgplugin.Find[T](r) }

// EventSubscriber is an optional interface for plugins subscribing to eventbus events.
type EventSubscriber interface {
	SubscribedEvents() []eventbus.EventType
	HandleEvent(ctx context.Context, event eventbus.Event) error
}

// ErrGRPCNotImplemented is returned until the gRPC transport layer is implemented.
var ErrGRPCNotImplemented = errors.New("plugin: gRPC not implemented yet")

// GRPCPlugin defines the reserved interface for remote gRPC plugins.
type GRPCPlugin interface {
	Plugin
	Capability() string
	Call(ctx context.Context, method string, payload []byte) ([]byte, error)
	Health(ctx context.Context) error
}

// GRPCStub is a placeholder GRPCPlugin returning ErrGRPCNotImplemented on Call.
type GRPCStub struct{ name, capability, address string }

// NewGRPCStub creates a placeholder GRPCStub.
func NewGRPCStub(name, capability, address string) *GRPCStub {
	return &GRPCStub{name: name, capability: capability, address: address}
}

func (s *GRPCStub) Name() string       { return s.name }
func (s *GRPCStub) Capability() string { return s.capability }
func (s *GRPCStub) Call(_ context.Context, _ string, _ []byte) ([]byte, error) {
	return nil, ErrGRPCNotImplemented
}
func (s *GRPCStub) Health(_ context.Context) error { return nil }

// PrintWarnings writes load warnings in canonical CLI format.
func PrintWarnings(w io.Writer, ws []LoadWarning) {
	for _, warning := range ws {
		fmt.Fprintf(w, "huan: plugin load warning: %s: %v\n", warning.Name, warning.Err)
	}
}

// PrintConfigWarnings writes config-level plugin warnings in canonical CLI format.
func PrintConfigWarnings(w io.Writer, ws []string) {
	for _, s := range ws {
		fmt.Fprintf(w, "huan: plugin config warning: %s\n", s)
	}
}

// DirFromSource returns the plugins directory path relative to sourceDir.
func DirFromSource(sourceDir string) string { return sourceDir + "/plugins" }

// NewRegistryFromConfig loads static/mixed .so plugins declared in cfg and validates configs.
func NewRegistryFromConfig(cfg *config.Config, sourceDir, pluginDirOverride string) (*Registry, error) {
	r := NewRegistry()
	pluginDir := DirFromSource(sourceDir)
	if pluginDirOverride != "" {
		pluginDir = pluginDirOverride
	}
	loader := NewLoader(pluginDir)
	results, err := loader.ScanAndLoadByCategory(cfg.Plugins, CategoryStatic, CategoryMixed)
	if err != nil {
		return nil, fmt.Errorf("plugin: scan static plugins: %w", err)
	}
	r.Warnings = append(r.Warnings, loader.Warnings...)
	for _, res := range results {
		name := res.Plugin.Name()
		if _, exists := r.Get(name); exists {
			fmt.Fprintf(os.Stderr, "huan: plugin %q: name conflict, skipping\n", name)
			continue
		}
		if err := r.Register(res.Plugin); err != nil {
			fmt.Fprintf(os.Stderr, "huan: plugin %q: register error: %v\n", name, err)
		}
	}
	soExists := func(name string) bool { return loader.Resolve(SoFileName(name)) != "" }
	if errs, warns := ValidateRawConfigs(r, cfg.Plugins, soExists); len(errs) > 0 || len(warns) > 0 {
		r.ConfigWarnings = append(r.ConfigWarnings, warns...)
		if len(errs) > 0 {
			return nil, fmt.Errorf("plugin config errors:\n  - %s", strings.Join(errs, "\n  - "))
		}
	}
	return r, nil
}

// ValidateConfig checks raw config against schema and returns errors/warnings.
func ValidateConfig(name string, schema Schema, raw map[string]any) []string {
	var issues []string
	known := make(map[string]*FieldSchema, len(schema.Fields))
	for i := range schema.Fields {
		f := &schema.Fields[i]
		known[f.Key] = f
		if !f.Required {
			continue
		}
		val, exists := raw[f.Key]
		if !exists {
			issues = append(issues, fmt.Sprintf("plugin %q: missing required field %q", name, f.Key))
		} else if val == nil || val == "" || val == 0 || val == false {
			issues = append(issues, fmt.Sprintf("plugin %q: required field %q is empty", name, f.Key))
		} else if err := checkType(name, f.Key, f.Type, val); err != "" {
			issues = append(issues, err)
		}
	}
	for key, val := range raw {
		if fs, ok := known[key]; !ok {
			issues = append(issues, fmt.Sprintf("WARN: plugin %q: unknown field %q", name, key))
		} else if !fs.Required {
			if err := checkType(name, key, fs.Type, val); err != "" {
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
	var actual string
	switch v := val.(type) {
	case string:
		actual = "string"
	case int, int64:
		actual = "int"
	case float64:
		if v == float64(int64(v)) {
			actual = "int"
		} else {
			actual = "float64"
		}
	case bool:
		actual = "bool"
	case []any:
		actual = "string_slice"
	case map[string]any:
		actual = "map"
	default:
		actual = reflect.TypeOf(val).String()
	}
	if actual != expected {
		return fmt.Sprintf("plugin %q: field %q: got %s, want %s", name, key, actual, expected)
	}
	return ""
}

// ValidateRawConfigs validates all plugin configs in rawConfigs against registered schemas.
func ValidateRawConfigs(registry *Registry, rawConfigs map[string]config.PluginConfig, soExists func(name string) bool) (errs, warnings []string) {
	for name, pc := range rawConfigs {
		p, ok := registry.Get(name)
		if !ok {
			if soExists == nil || !soExists(name) {
				warnings = append(warnings, fmt.Sprintf("plugin %q: declared in yaml but no .so found in $HUAN_HOME or plugins/", name))
			}
			continue
		}
		sp, ok := p.(SchemaProvider)
		if !ok {
			continue
		}
		raw := make(map[string]any, len(pc.Config))
		for k, v := range pc.Config {
			if k != "category" {
				raw[k] = v
			}
		}
		for _, issue := range ValidateConfig(name, sp.ConfigSchema(), raw) {
			if w, ok := strings.CutPrefix(issue, "WARN: "); ok {
				warnings = append(warnings, w)
			} else {
				errs = append(errs, issue)
			}
		}
	}
	return errs, warnings
}
