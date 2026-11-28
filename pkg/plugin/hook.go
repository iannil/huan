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
// to the outputDir passed alongside. See IncrementalPostBuildHook for the
// whole contract.
type OutputDelta struct {
	// Full means this is a full build: the publish directory was cleaned
	// first and every output file is new. Changed and Removed are empty and
	// the hook must process outputDir exactly as OnOutputWritten does.
	Full bool
	// Changed lists the files this build wrote (new or rewritten). They hold
	// fresh core output that this hook has not processed yet.
	Changed []string
	// Removed lists the files this build deleted because they are no longer
	// produced. Files the hook derived from them are the hook's to delete.
	Removed []string
}

// OutputReport is what an IncrementalPostBuildHook returns.
type OutputReport struct {
	// Unsettled lists output paths (relative to outputDir) whose result is not
	// final: processing failed, was skipped after an error, was degraded, or
	// depends on state outside the file (see IncrementalPostBuildHook). The
	// next build rewrites them and hands them back in Changed even when their
	// content did not change.
	Unsettled []string
}

// IncrementalPostBuildHook is a PostBuildHook that can process only the
// files that changed. The build calls ProcessOutput instead of
// OnOutputWritten, in full builds too (with OutputDelta.Full set).
//
// The build skips writing a file whose core output and on-disk bytes equal
// the previous build's, so after an incremental build the publish directory
// must still equal a clean full build. That holds only if the hook keeps
// this contract; a hook that cannot keep it must not implement this
// interface (its OnOutputWritten then runs as before and every build is
// full):
//
//  1. The result for a file may depend only on that file's bytes, its path
//     relative to outputDir, and the plugin's own configuration. A hook whose
//     result for one file depends on other output files does not qualify.
//  2. Environment variables, files outside outputDir, network state and
//     clocks are invisible to the build snapshot's header. Use them only if
//     every file whose result they affect is reported in
//     OutputReport.Unsettled.
//  3. Never touch a file that is not in delta.Changed. An unchanged file
//     already holds this hook's previous result, and processing is not
//     required to be idempotent: processing it again may corrupt it.
//  4. With delta.Full the result must be exactly what OnOutputWritten
//     produces. In a full build the publish directory was cleaned first
//     (unless the site disables cleanPublishDir, as it does today), so
//     walking outputDir is safe. In an incremental build outputDir may hold
//     other languages' subtrees (for the default language, the publish root
//     holds e.g. en/) and files left by the previous build: only
//     delta.Changed and delta.Removed are authoritative.
//  5. Report in OutputReport.Unsettled every file whose processing failed,
//     was skipped after an error, or was degraded (for example a fallback
//     written because a service was unreachable).
//  6. Files the hook creates (derived files) must live inside this
//     language's outputDir and be deterministic. The hook must delete them
//     when their source is in delta.Removed or no longer needs them: the core
//     never deletes derived files. A derived file that was modified or is
//     missing at the next build forces a full build.
//  7. Never delete or rename core output (files the build wrote, including
//     files not in delta.Changed). When a file the build produced is gone
//     after the hooks, no snapshot is saved, and an incremental build fails.
//  8. A returned error logs a warning and does not abort the build
//     (collection-not-interruption), but no build snapshot is saved, so the
//     next build is full.
type IncrementalPostBuildHook interface {
	PostBuildHook

	// ProcessOutput post-processes outputDir according to delta. In
	// incremental builds it must handle every path in delta.Changed and
	// delta.Removed and nothing else.
	ProcessOutput(ctx context.Context, outputDir string, delta OutputDelta) (OutputReport, error)
}
