package snapshot

import (
	"errors"
	"os"
)

// Reason explains why a build cannot run incrementally. The empty Reason
// means the build may run incrementally.
type Reason string

// Reason values.
const (
	ReasonNoSnapshot           Reason = "no_snapshot"
	ReasonUnreadable           Reason = "snapshot_unreadable"
	ReasonFormat               Reason = "format_changed"
	ReasonExecutable           Reason = "executable_changed"
	ReasonPlugins              Reason = "plugins_changed"
	ReasonConfig               Reason = "config_changed"
	ReasonParams               Reason = "params_changed"
	ReasonInProgress           Reason = "previous_build_incomplete"
	ReasonNoOutputDir          Reason = "output_dir_missing"
	ReasonPluginNotIncremental Reason = "plugin_not_incremental"
	ReasonForced               Reason = "forced_full"
	ReasonParallelLanguages    Reason = "parallel_languages"
	ReasonNoClean              Reason = "clean_disabled"
	ReasonImageProcessor       Reason = "image_processor"
	ReasonThemeHooks           Reason = "theme_hooks"
	ReasonDerivedUntrusted     Reason = "derived_untrusted"
	ReasonTooManyUntrusted     Reason = "too_many_untrusted"
	ReasonLocked               Reason = "snapshot_locked"
	// ReasonForeignOutput means the publish dir contains a symlink or irregular
	// file that no snapshot entry owns; a full build's clean removes it.
	ReasonForeignOutput        Reason = "foreign_output"
)

// DisablesSnapshot reports reasons under which no snapshot is saved either
// (spec 5.3 items 8-10 and a lock held by another process). A forced full
// build caused by --noCache is decided by the caller from Blockers.NoCache.
func (r Reason) DisablesSnapshot() bool {
	switch r {
	case ReasonNoClean, ReasonImageProcessor, ReasonThemeHooks, ReasonLocked:
		return true
	}
	return false
}

// Blockers are facts the caller gathers that rule out incremental builds.
type Blockers struct {
	ForceFull         bool
	NoCache           bool
	ParallelLanguages bool
	CleanDisabled     bool
	OutputIsSource    bool
	ImageProcessor    bool
	ThemeHooks        bool
	// NonIncrementalPlugin is the name of the first offending plugin, or "".
	NonIncrementalPlugin string
}

// Decide returns the reason the build must be a full build, or "" when it may
// run incrementally. prev and loadErr are the results of Load; cur describes
// the current environment.
func Decide(prev *Snapshot, loadErr error, cur Header, b Blockers, inProgress, outputDirExists bool) Reason {
	switch {
	case b.CleanDisabled || b.OutputIsSource:
		return ReasonNoClean
	case b.ImageProcessor:
		return ReasonImageProcessor
	case b.ThemeHooks:
		return ReasonThemeHooks
	case b.ForceFull || b.NoCache:
		return ReasonForced
	case b.ParallelLanguages:
		return ReasonParallelLanguages
	case b.NonIncrementalPlugin != "":
		return ReasonPluginNotIncremental
	}

	if loadErr != nil {
		if errors.Is(loadErr, os.ErrNotExist) {
			return ReasonNoSnapshot
		}
		return ReasonUnreadable
	}
	if prev == nil {
		return ReasonNoSnapshot
	}

	switch {
	case prev.Header.Format != cur.Format:
		return ReasonFormat
	case prev.Header.Executable != cur.Executable:
		return ReasonExecutable
	case !pluginsEqual(prev.Header.Plugins, cur.Plugins):
		return ReasonPlugins
	case prev.Header.ConfigHash != cur.ConfigHash:
		return ReasonConfig
	case prev.Header.Params != cur.Params:
		return ReasonParams
	}

	if inProgress {
		return ReasonInProgress
	}
	if !outputDirExists {
		return ReasonNoOutputDir
	}
	return ""
}

// pluginsEqual compares two plugin lists that are both sorted by Name.
func pluginsEqual(a, b []PluginID) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
