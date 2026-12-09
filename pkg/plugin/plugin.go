// Package plugin provides canonical type definitions for the huan plugin system.
package plugin

import (
	"context"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
)

type (
	Plugin      interface{ Name() string }
	LoadWarning struct {
		Name string
		Err  error
	}
	Registry struct {
		plugins        map[string]Plugin
		order          []string
		Warnings       []LoadWarning
		ConfigWarnings []string
	}
	PluginMeta struct {
		Version    string   `json:"version"`
		Author     string   `json:"author"`
		RepoURL    string   `json:"repoURL"`
		License    string   `json:"license"`
		Tags       []string `json:"tags"`
		IsOfficial bool     `json:"isOfficial"`
	}
	MetadataProvider interface{ PluginMetadata() PluginMeta }
	SchemaProvider   interface{ ConfigSchema() Schema }
	Schema           struct{ Fields []FieldSchema }
	FieldSchema      struct {
		Key, Type, Description, EnvVarHint string
		Required, Sensitive                bool
		Default                            any
	}
	PostBuildHook interface {
		Plugin
		OnOutputWritten(ctx context.Context, outputDir string) error
	}
	// HTMLTransformHook is an optional capability for post-build plugins that can
	// transform rendered HTML in-memory right before Writer.Write persists it,
	// eliminating a second full-directory disk read/write pass during full builds.
	HTMLTransformHook interface {
		Plugin
		TransformHTML(relPath, html string) (string, error)
	}
	OutputDelta struct {
		Full             bool
		Changed, Removed []string
	}
	OutputReport             struct{ Unsettled []string }
	IncrementalPostBuildHook interface {
		PostBuildHook
		ProcessOutput(ctx context.Context, outputDir string, delta OutputDelta) (OutputReport, error)
	}
	Exporter interface {
		Plugin
		Export(ctx context.Context, req ExportRequest) (ExportResult, error)
	}
	ExportRequest struct {
		SourceDir, Type, Format, Level, Slug string
		Volume, Jobs                         int
		Force                                bool
	}
	ExportItem    struct{ Path, Lang, Format, Slug string }
	ExportFailure struct {
		Item ExportItem
		Err  string
	}
	ExportResult struct {
		Succeeded, Skipped []ExportItem
		Failed             []ExportFailure
		Warnings           []string
	}
	ThemePlugin interface {
		Plugin
		Info() map[string]any
		Templates() []map[string]string
		FuncMap() template.FuncMap
		Assets() fs.FS
	}
	ThemeInfo struct {
		Name        string   `json:"name"`
		Version     string   `json:"version"`
		Author      string   `json:"author"`
		Description string   `json:"description"`
		Screenshot  string   `json:"screenshot,omitempty"`
		Tags        []string `json:"tags,omitempty"`
		MinHuanVer  string   `json:"minHuanVer,omitempty"`
	}
	TemplateEntry struct{ Path, Content string }
	ThemeHooks    interface {
		BeforeRender(ctx context.Context) error
		AfterRender(ctx context.Context) error
	}
	ShortcodeHandler func(ctx ShortcodeContext) (string, error)
	ShortcodeContext struct {
		Params map[string]string
		Inner  string
	}
	ShortcodeProvider interface {
		Shortcodes() map[string]ShortcodeHandler
	}
)

func NewRegistry() *Registry { return &Registry{plugins: make(map[string]Plugin)} }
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
	r.plugins[name], r.order = p, append(r.order, name)
	return nil
}
func (r *Registry) Get(name string) (Plugin, bool) {
	if r == nil {
		return nil, false
	}
	p, ok := r.plugins[name]
	return p, ok
}
func (r *Registry) All() []Plugin {
	if r == nil {
		return nil
	}
	out := make([]Plugin, 0, len(r.order))
	for _, name := range r.order {
		out = append(out, r.plugins[name])
	}
	return out
}
func (r *Registry) Unregister(name string) bool {
	if r == nil {
		return false
	}
	if _, exists := r.plugins[name]; !exists {
		return false
	}
	delete(r.plugins, name)
	r.order = slices.DeleteFunc(r.order, func(n string) bool { return n == name })
	return true
}
func (r *Registry) Names() []string { return slices.Clone(r.order) }
func (r *Registry) SortedNames() []string {
	out := r.Names()
	sort.Strings(out)
	return out
}
func Find[T any](r *Registry) (out []T) {
	for _, p := range r.All() {
		if t, ok := p.(T); ok {
			out = append(out, t)
		}
	}
	return out
}

// CollectHTMLFiles walks outputDir recursively and returns every .html file.
func CollectHTMLFiles(outputDir string) ([]string, error) {
	var files []string
	err := filepath.WalkDir(outputDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.HasSuffix(strings.ToLower(d.Name()), ".html") {
			files = append(files, p)
		}
		return nil
	})
	return files, err
}

// RunIncrementalHTML walks or selects changed .html files under outputDir and runs
// process(ctx, filePath, outputDir) across up to workers goroutines (1 = sequential).
// When process returns unsettled=true or err!=nil, the file's slash-relative path is
// recorded in OutputReport.Unsettled.
func RunIncrementalHTML(ctx context.Context, outputDir string, delta OutputDelta, workers int, logf func(string, ...any), tag string, process func(context.Context, string, string) (bool, error)) (OutputReport, error) {
	var files []string
	if delta.Full {
		var err error
		if files, err = CollectHTMLFiles(outputDir); err != nil {
			if logf != nil {
				logf("%s: scan %s: %v\n", tag, outputDir, err)
			}
			return OutputReport{}, fmt.Errorf("scan %s: %w", outputDir, err)
		}
	} else {
		for _, rel := range delta.Changed {
			if !strings.HasSuffix(strings.ToLower(path.Base(rel)), ".html") {
				continue
			}
			fp := filepath.Join(outputDir, filepath.FromSlash(rel))
			if info, err := os.Stat(fp); errors.Is(err, fs.ErrNotExist) || (err == nil && info.IsDir()) {
				continue
			}
			files = append(files, fp)
		}
	}
	relSlash := func(fp string) string {
		if rel, err := filepath.Rel(outputDir, fp); err == nil {
			return filepath.ToSlash(rel)
		}
		return filepath.ToSlash(fp)
	}
	if workers <= 0 {
		workers = min(max(runtime.GOMAXPROCS(0), 1), 6)
	}
	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		failed []string
		sem    = make(chan struct{}, workers)
	)
	for _, fp := range files {
		select {
		case <-ctx.Done():
			if logf != nil {
				logf("%s: cancelled\n", tag)
			}
			wg.Wait()
			sort.Strings(failed)
			return OutputReport{Unsettled: failed}, ctx.Err()
		default:
		}
		if workers == 1 {
			unsettled, err := process(ctx, fp, outputDir)
			if err != nil && logf != nil {
				logf("%s: %s: %v\n", tag, fp, err)
			}
			if err != nil || unsettled {
				failed = append(failed, relSlash(fp))
			}
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(filePath string) {
			defer wg.Done()
			defer func() { <-sem }()
			unsettled, err := process(ctx, filePath, outputDir)
			if err != nil && logf != nil {
				logf("%s: %s: %v\n", tag, filePath, err)
			}
			if err != nil || unsettled {
				mu.Lock()
				failed = append(failed, relSlash(filePath))
				mu.Unlock()
			}
		}(fp)
	}
	wg.Wait()
	sort.Strings(failed)
	return OutputReport{Unsettled: failed}, nil
}
