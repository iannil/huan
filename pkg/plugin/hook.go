// Package plugin provides canonical type definitions for the huan plugin system.
package plugin

import "context"

// PostBuildHook is the .so-facing build hook. Only OnOutputWritten crosses a
// .so boundary usefully: page-mutating hooks would receive an opaque
// interface{} the plugin cannot inspect (content.Page is not importable from
// pkg/ or .so plugin modules). Rich page-level hooks stay in internal/build.Hook,
// which is compiled-in only.
type PostBuildHook interface {
	Plugin

	// OnOutputWritten is called after all output files are written, before the
	// build result is finalized. Receives the output directory for
	// post-processing (e.g. inject SEO meta, enhance sitemap, inject HTML).
	// Collection-not-interruption: a returned error logs a warning and does
	// not abort the build.
	OnOutputWritten(ctx context.Context, outputDir string) error
}

// OutputDelta tells an IncrementalPostBuildHook what changed in the output
// directory since the previous build. Paths are slash-separated and relative
// to the outputDir passed alongside.
type OutputDelta struct {
	// Full means every output file must be treated as new; Changed and
	// Removed are empty.
	Full bool
	// Changed lists the files this build wrote (new or rewritten).
	Changed []string
	// Removed lists the files this build deleted because they are no longer
	// produced.
	Removed []string
}

// OutputReport is what an IncrementalPostBuildHook returns.
type OutputReport struct {
	// Unsettled lists output paths (relative to outputDir) that the next
	// build must rewrite and hand back in Changed even when their content
	// did not change.
	Unsettled []string
}

// IncrementalPostBuildHook is a PostBuildHook that can process only the
// files that changed. The build calls ProcessOutput instead of
// OnOutputWritten, in full builds too (with OutputDelta.Full set).
// Collection-not-interruption: a returned error logs a warning and does not
// abort the build, but no build snapshot is saved, so the next build is full.
type IncrementalPostBuildHook interface {
	PostBuildHook

	// ProcessOutput post-processes outputDir. In incremental builds it must
	// handle every path in delta.Changed and delta.Removed; files it derived
	// from a removed path are its own to delete.
	//
	// In a multi-language build outputDir may contain other languages'
	// subtrees (for the default language, the publish root holds e.g. en/)
	// left by the previous build. Hooks must ignore them: only
	// delta.Changed and delta.Removed are authoritative.
	ProcessOutput(ctx context.Context, outputDir string, delta OutputDelta) (OutputReport, error)
}
