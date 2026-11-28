package build

// pipeline_write.go: stage 7 — copy static assets + finalize stats.

import (
	"io/fs"
	"os"
	"path/filepath"

	"github.com/iannil/huan/internal/output"
)

// copyStaticAndFinalize mirrors the theme + project static dirs into
// publishDir (project overrides theme) and captures writer.Stats into
// the result. This is the last stage — after it, BuildSite returns.
func (p *pipeline) copyStaticAndFinalize() error {
	p.measureVoid("static copy", p.copyStatic)
	// Snapshot order is fixed: stale files go before the hooks run, and the
	// final on-disk state is recorded after them (pipeline_incremental.go).
	if err := p.removeStaleOutput(); err != nil {
		return err
	}
	p.finalize()
	if err := p.scanOutputAfterHooks(); err != nil {
		return err
	}
	p.invalidateOnWriteFailures()

	// Integrity gates run once every file is on disk: a language may never
	// ship a page that references an asset it did not write, and the parallel
	// language outputs must carry the same shared static tree. Measured through
	// Measure so a failed gate is recorded as a failed stage.
	return p.opts.Timings.Measure(p.timingScope, "asset gates", func() error {
		if err := p.checkReferencedAssets(); err != nil {
			return err
		}
		if p.opts.CheckStaticParity {
			return p.checkStaticParity()
		}
		return nil
	})
}

func (p *pipeline) copyStatic() {
	themeName := DetectThemeName(p.opts.SourceDir)
	if themeName != "" {
		themeStatic := filepath.Join(p.opts.SourceDir, "themes", themeName, "static")
		if _, err := os.Stat(themeStatic); err == nil {
			if err := p.writer.CopyStatic(themeStatic, nil); err != nil {
				p.logf("  WARN: theme static: %v\n", err)
			}
		}
	}
	// .so theme plugins embed their assets (Assets() fs.FS) rather than
	// shipping a themes/<name>/static dir, so they need a separate write pass.
	p.writeThemePluginAssets()

	projectStatic := filepath.Join(p.opts.SourceDir, "static")
	// Plain copy skips the language-local staticRoot subtree (it is remapped
	// below) and any explicitly excluded prefixes. The shared tree is always
	// copied: canonify prefixes root-relative asset URLs with this language's
	// base, so every language output must be self-contained. Skipping it (the
	// removed skipProjectStatic option) shipped English pages with no styles.
	excludes := append([]string{}, p.opts.StaticExclude...)
	if p.opts.StaticRoot != "" {
		excludes = append(excludes, p.opts.StaticRoot+"/")
	}
	if err := p.writer.CopyStatic(projectStatic, excludes); err != nil {
		p.logf("  WARN: static: %v\n", err)
	}
	// Language-local static: copy static/<staticRoot>/ to this build's
	// output root (e.g. static/en/llms.txt → docs/en/llms.txt for the en
	// build). Runs for every language; sites without staticRoot are no-ops.
	if p.opts.StaticRoot != "" {
		langStatic := filepath.Join(projectStatic, p.opts.StaticRoot)
		if err := p.writer.CopyStatic(langStatic, nil); err != nil {
			p.logf("  WARN: lang static: %v\n", err)
		}
	}

}

func (p *pipeline) finalize() {
	files, bytes := p.writer.Stats()
	p.result.FilesWritten = files
	p.result.BytesWritten = bytes

	p.logf("  Rendered:     %d pages\n", p.result.PagesRendered)
	p.logf("  Output:       %d files, %.1f KB\n", files, float64(bytes)/1024)
	if p.result.Errors > 0 {
		p.logf("  Errors:       %d\n", p.result.Errors)
	}
	p.logf("Build complete.\n")

	// Invoke OnOutputWritten hooks
	p.runOnOutputWritten()
}

// writeThemePluginAssets writes the active .so theme plugin's embedded static
// assets — returned by ThemePlugin.Assets() — into publishDir under
// theme/<name>/, matching the "/theme/<name>/..." URLs the theme templates
// reference. Disk-based themes (themes/<name>/static) are handled by the
// caller; this covers plugin themes whose assets are embedded in the .so.
// A nil theme manager or no active theme is a no-op.
func (p *pipeline) writeThemePluginAssets() {
	if p.themeManager == nil {
		return
	}
	tp := p.themeManager.Active()
	if tp == nil {
		return
	}
	name := p.themeManager.ActiveName()
	if name == "" {
		return
	}
	assets := tp.Assets()
	if assets == nil {
		return
	}

	base := "theme/" + name
	err := fs.WalkDir(assets, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		data, err := fs.ReadFile(assets, path)
		if err != nil {
			return err
		}
		return p.writer.WriteBytesPath(base+"/"+path, data)
	})
	if err != nil {
		p.logf("  WARN: theme plugin assets: %v\n", err)
	}
}

// output import placeholder, same pattern as pipeline_feeds.go.
var _ = output.URLToFilePath
