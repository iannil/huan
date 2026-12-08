// Package snapshot provides build header fingerprinting, snapshot locking/markers,
// decision logic, and byte-level output tree comparison for incremental builds.
package snapshot

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
)

const (
	FormatVersion  = 1
	markerFileName = "in-progress"
	lockFileName   = "lock"
	compareChunk   = 64 << 10
)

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
	ReasonForeignOutput        Reason = "foreign_output"
)

type (
	Hash     [32]byte
	Reason   string
	PluginID struct{ Name, Hash string }
	Params   struct {
		IncludeDrafts, IncludeFuture, IncludeExpired, InjectLiveReload bool
		BaseURLOverride, LiveReloadURL, StrictI18N, MinifyOverride     string
	}
	Header struct {
		Format     int
		Executable string
		Plugins    []PluginID
		ConfigHash Hash
		Params     Params
	}
	Snapshot struct{ Header Header }
	Blockers struct {
		ForceFull, NoCache, ParallelLanguages, CleanDisabled bool
		OutputIsSource, ImageProcessor, ThemeHooks           bool
		NonIncrementalPlugin                                 string
	}
	TreeDiff struct {
		OnlyInA, OnlyInB, Different, Exempt []string
		Compared                            int
	}
	treeEntry struct {
		full string
		kind uint8 // 0=file, 1=dir, 2=symlink, 3=other
	}
)

func (r Reason) DisablesSnapshot() bool {
	return r == ReasonNoClean || r == ReasonImageProcessor || r == ReasonThemeHooks || r == ReasonLocked
}

func when(cond bool, r Reason) Reason {
	if cond {
		return r
	}
	return ""
}

func Decide(prev *Snapshot, loadErr error, cur Header, b Blockers, inProgress, outputDirExists bool) Reason {
	if r := cmp.Or(
		when(b.CleanDisabled || b.OutputIsSource, ReasonNoClean),
		when(b.ImageProcessor, ReasonImageProcessor),
		when(b.ThemeHooks, ReasonThemeHooks),
		when(b.ForceFull || b.NoCache, ReasonForced),
		when(b.ParallelLanguages, ReasonParallelLanguages),
		when(b.NonIncrementalPlugin != "", ReasonPluginNotIncremental),
		when(loadErr != nil && errors.Is(loadErr, os.ErrNotExist), ReasonNoSnapshot),
		when(loadErr != nil, ReasonUnreadable),
		when(prev == nil, ReasonNoSnapshot),
	); r != "" {
		return r
	}
	return cmp.Or(
		when(prev.Header.Format != cur.Format, ReasonFormat),
		when(prev.Header.Executable != cur.Executable, ReasonExecutable),
		when(!slices.Equal(prev.Header.Plugins, cur.Plugins), ReasonPlugins),
		when(prev.Header.ConfigHash != cur.ConfigHash, ReasonConfig),
		when(prev.Header.Params != cur.Params, ReasonParams),
		when(inProgress, ReasonInProgress),
		when(!outputDirExists, ReasonNoOutputDir),
	)
}

func Dir(projectRoot, publishDir string) string {
	rawRoot, err := filepath.Abs(projectRoot)
	if err != nil {
		rawRoot = filepath.Clean(projectRoot)
	}
	pub := absClean(publishDir)
	rel, ok := relInside(absClean(projectRoot), pub)
	name := "root"
	if !ok {
		sum := sha256.Sum256([]byte(pub))
		name = "ext_" + hex.EncodeToString(sum[:])[:16]
	} else if rel != "." {
		name = strings.Map(func(r rune) rune {
			if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '.' || r == '-' || r == '_' {
				return r
			}
			return '_'
		}, strings.ReplaceAll(filepath.ToSlash(rel), "/", "_"))
	}
	return filepath.Join(rawRoot, ".huan", "snapshots", name)
}

func absClean(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		abs = filepath.Clean(p)
	}
	if r, err := filepath.EvalSymlinks(abs); err == nil {
		return r
	}
	var tail []string
	for cur := abs; ; {
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs
		}
		tail, cur = append(tail, filepath.Base(cur)), parent
		if r, err := filepath.EvalSymlinks(cur); err == nil {
			slices.Reverse(tail)
			return filepath.Join(append([]string{r}, tail...)...)
		}
	}
}

func relInside(base, target string) (string, bool) {
	rel, err := filepath.Rel(base, target)
	return rel, err == nil && !filepath.IsAbs(rel) && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func LockDir(dir string) (func(), bool, error) { return Lock(dir) }
func Lock(dir string) (func(), bool, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, false, err
	}
	return lockFile(filepath.Join(dir, lockFileName))
}
func MarkInProgress(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, markerFileName), nil, 0o644)
}
func ClearInProgress(dir string) error {
	if err := os.Remove(filepath.Join(dir, markerFileName)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
func InProgress(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, markerFileName))
	return err == nil
}

func (d TreeDiff) Empty() bool {
	return len(d.OnlyInA) == 0 && len(d.OnlyInB) == 0 && len(d.Different) == 0
}

func CompareTrees(a, b string, presenceOnly map[string]bool) (TreeDiff, error) {
	scan := func(root string) (map[string]treeEntry, error) {
		resolved, err := resolveDir(root, "compare trees")
		if err != nil {
			return nil, err
		}
		tree := map[string]treeEntry{}
		err = walkRel(resolved, func(rel, full string, d fs.DirEntry) error {
			kind := uint8(3)
			if t := d.Type(); t.IsDir() {
				kind = 1
			} else if t&fs.ModeSymlink != 0 {
				kind = 2
			} else if t.IsRegular() {
				kind = 0
			}
			tree[rel] = treeEntry{full, kind}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("compare trees: walk %s: %w", root, err)
		}
		return tree, nil
	}
	treeA, err := scan(a)
	if err != nil {
		return TreeDiff{}, err
	}
	treeB, err := scan(b)
	if err != nil {
		return TreeDiff{}, err
	}
	all := maps.Clone(treeA)
	maps.Copy(all, treeB)
	bufA, bufB := make([]byte, compareChunk), make([]byte, compareChunk)
	var d TreeDiff
	for _, key := range slices.Sorted(maps.Keys(all)) {
		ea, okA := treeA[key]
		eb, okB := treeB[key]
		switch {
		case okA && okB:
			if ea.kind == 1 && eb.kind == 1 {
				continue
			}
			if ea.kind != eb.kind || (presenceOnly[key] && ea.kind != 0) {
				d.Different = append(d.Different, key)
			} else if presenceOnly[key] {
				d.Exempt = append(d.Exempt, key)
			} else {
				d.Compared++
				if same, err := sameEntry(ea, eb, bufA, bufB); err != nil {
					return TreeDiff{}, fmt.Errorf("compare trees: %s: %w", key, err)
				} else if !same {
					d.Different = append(d.Different, key)
				}
			}
		case okA && ea.kind != 1:
			d.OnlyInA = append(d.OnlyInA, key)
		case okB && eb.kind != 1:
			d.OnlyInB = append(d.OnlyInB, key)
		}
	}
	return d, nil
}

func sameEntry(ea, eb treeEntry, bufA, bufB []byte) (bool, error) {
	if ea.kind == 2 {
		ta, errA := os.Readlink(ea.full)
		tb, errB := os.Readlink(eb.full)
		return ta == tb, cmp.Or(errA, errB)
	}
	if ea.kind != 0 {
		return false, nil
	}
	ia, errA := os.Lstat(ea.full)
	ib, errB := os.Lstat(eb.full)
	if err := cmp.Or(errA, errB); err != nil || !ia.Mode().IsRegular() || !ib.Mode().IsRegular() || ia.Size() != ib.Size() {
		return false, err
	}
	fa, errA := os.Open(ea.full)
	if errA != nil {
		return false, errA
	}
	defer fa.Close()
	fb, errB := os.Open(eb.full)
	if errB != nil {
		return false, errB
	}
	defer fb.Close()
	for {
		na, eA := io.ReadFull(fa, bufA)
		nb, eB := io.ReadFull(fb, bufB)
		doneA, doneB := errors.Is(eA, io.EOF) || errors.Is(eA, io.ErrUnexpectedEOF), errors.Is(eB, io.EOF) || errors.Is(eB, io.ErrUnexpectedEOF)
		if (eA != nil && !doneA) || (eB != nil && !doneB) {
			if eA != nil && !doneA {
				return false, eA
			}
			return false, eB
		}
		if !bytes.Equal(bufA[:na], bufB[:nb]) {
			return false, nil
		}
		if doneA || doneB {
			return doneA == doneB, nil
		}
	}
}

func resolveDir(dir, errPrefix string) (string, error) {
	if info, err := os.Stat(dir); err != nil {
		return "", fmt.Errorf("%s: %w", errPrefix, err)
	} else if !info.IsDir() {
		return "", fmt.Errorf("%s: %s is not a directory", errPrefix, dir)
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", fmt.Errorf("%s: %w", errPrefix, err)
	}
	return resolved, nil
}

func walkRel(root string, fn func(rel, full string, d fs.DirEntry) error) error {
	return filepath.WalkDir(root, func(full string, d fs.DirEntry, err error) error {
		if err != nil || full == root {
			return err
		}
		rel, err := filepath.Rel(root, full)
		if err != nil {
			return err
		}
		return fn(filepath.ToSlash(rel), full, d)
	})
}
