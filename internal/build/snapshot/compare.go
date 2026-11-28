package snapshot

// compare.go: CompareTrees, the file-by-file comparison behind
// `build --verify`. It proves an incremental output tree equals a clean full
// build, so every uncertainty (unreadable file, type mismatch, special file)
// counts as a difference or an error, never as equal.

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
)

// compareChunk is the read size of the streaming content comparison.
const compareChunk = 64 << 10

// TreeDiff is the outcome of CompareTrees. All path lists are sorted and
// slash-separated, relative to the compared roots.
type TreeDiff struct {
	OnlyInA, OnlyInB, Different []string // sorted, slash-separated
	Exempt                      []string // present in both, content not compared

	// Compared counts the paths present on both sides whose content (or
	// link target) was compared, equal or not; Exempt paths are not in it.
	Compared int
}

// Empty reports whether the trees are equal apart from Exempt paths.
func (d TreeDiff) Empty() bool {
	return len(d.OnlyInA) == 0 && len(d.OnlyInB) == 0 && len(d.Different) == 0
}

// treeKind classifies one entry below a compared root.
type treeKind uint8

const (
	kindFile treeKind = iota
	kindDir
	kindSymlink
	kindOther // device, socket, pipe: never compared as equal
)

// treeEntry is one path below a compared root.
type treeEntry struct {
	full string
	kind treeKind
}

// CompareTrees compares two directories file by file. Paths in presenceOnly
// are checked for existence only.
//
// Regular files are compared by size, then by streamed content. Symlinks are
// compared by link target and never followed. A path that is a directory on
// one side and anything else on the other is Different. Directories present
// on only one side are not reported themselves (empty directories are
// ignored; the files below them are reported). A presenceOnly path present on
// both sides goes to Exempt; missing on one side it is still OnlyInA/OnlyInB.
// A missing root or a root that is not a directory is an error.
func CompareTrees(a, b string, presenceOnly map[string]bool) (TreeDiff, error) {
	treeA, err := scanCompareTree(a)
	if err != nil {
		return TreeDiff{}, err
	}
	treeB, err := scanCompareTree(b)
	if err != nil {
		return TreeDiff{}, err
	}
	c := newTreeComparer()
	var d TreeDiff
	for _, key := range unionKeys(treeA, treeB) {
		ea, okA := treeA[key]
		eb, okB := treeB[key]
		switch {
		case okA && okB:
			if err := c.classify(&d, key, ea, eb, presenceOnly[key]); err != nil {
				return TreeDiff{}, err
			}
		case okA:
			if ea.kind != kindDir {
				d.OnlyInA = append(d.OnlyInA, key)
			}
		default:
			if eb.kind != kindDir {
				d.OnlyInB = append(d.OnlyInB, key)
			}
		}
	}
	return d, nil
}

// scanCompareTree maps every path below root (slash-separated) to its entry.
// A root that is itself a symlink to a directory is resolved first.
func scanCompareTree(root string) (map[string]treeEntry, error) {
	info, err := os.Stat(root)
	if err != nil {
		return nil, fmt.Errorf("compare trees: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("compare trees: %s is not a directory", root)
	}
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, fmt.Errorf("compare trees: %w", err)
	}
	tree := map[string]treeEntry{}
	err = filepath.WalkDir(resolved, func(full string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if full == resolved {
			return nil
		}
		rel, err := filepath.Rel(resolved, full)
		if err != nil {
			return err
		}
		tree[filepath.ToSlash(rel)] = treeEntry{full: full, kind: kindOf(d.Type())}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("compare trees: walk %s: %w", root, err)
	}
	return tree, nil
}

// kindOf classifies a directory entry by its type bits.
func kindOf(t fs.FileMode) treeKind {
	switch {
	case t.IsDir():
		return kindDir
	case t&fs.ModeSymlink != 0:
		return kindSymlink
	case t.IsRegular():
		return kindFile
	default:
		return kindOther
	}
}

// unionKeys returns the keys of both trees, sorted and without duplicates.
func unionKeys(a, b map[string]treeEntry) []string {
	keys := make([]string, 0, len(a)+len(b))
	for k := range a {
		keys = append(keys, k)
	}
	for k := range b {
		if _, ok := a[k]; !ok {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}

// treeComparer holds the read buffers reused across one CompareTrees call.
type treeComparer struct {
	bufA, bufB []byte
}

func newTreeComparer() *treeComparer {
	return &treeComparer{bufA: make([]byte, compareChunk), bufB: make([]byte, compareChunk)}
}

// classify records one path present on both sides into d.
func (c *treeComparer) classify(d *TreeDiff, key string, ea, eb treeEntry, presenceOnly bool) error {
	switch {
	case ea.kind == kindDir && eb.kind == kindDir:
		return nil
	case ea.kind == kindDir || eb.kind == kindDir:
		d.Different = append(d.Different, key)
		return nil
	case presenceOnly:
		d.Exempt = append(d.Exempt, key)
		return nil
	}
	d.Compared++
	same, err := c.sameEntry(ea, eb)
	if err != nil {
		return fmt.Errorf("compare trees: %s: %w", key, err)
	}
	if !same {
		d.Different = append(d.Different, key)
	}
	return nil
}

// sameEntry reports whether two non-directory entries are equal: same kind,
// and same link target (symlinks) or same bytes (regular files).
func (c *treeComparer) sameEntry(ea, eb treeEntry) (bool, error) {
	if ea.kind != eb.kind {
		return false, nil
	}
	switch ea.kind {
	case kindSymlink:
		ta, err := os.Readlink(ea.full)
		if err != nil {
			return false, err
		}
		tb, err := os.Readlink(eb.full)
		if err != nil {
			return false, err
		}
		return ta == tb, nil
	case kindFile:
		return c.sameFile(ea.full, eb.full)
	default:
		return false, nil
	}
}

// sameFile compares two regular files: sizes first, then streamed bytes.
func (c *treeComparer) sameFile(a, b string) (bool, error) {
	ia, err := os.Lstat(a)
	if err != nil {
		return false, err
	}
	ib, err := os.Lstat(b)
	if err != nil {
		return false, err
	}
	if !ia.Mode().IsRegular() || !ib.Mode().IsRegular() {
		return false, nil
	}
	if ia.Size() != ib.Size() {
		return false, nil
	}
	fa, err := os.Open(a)
	if err != nil {
		return false, err
	}
	defer fa.Close()
	fb, err := os.Open(b)
	if err != nil {
		return false, err
	}
	defer fb.Close()
	return c.sameStream(fa, fb)
}

// sameStream reads both readers in lockstep and reports whether they yield
// the same bytes and end together.
func (c *treeComparer) sameStream(ra, rb io.Reader) (bool, error) {
	for {
		na, errA := io.ReadFull(ra, c.bufA)
		nb, errB := io.ReadFull(rb, c.bufB)
		doneA, err := readDone(errA)
		if err != nil {
			return false, err
		}
		doneB, err := readDone(errB)
		if err != nil {
			return false, err
		}
		if !bytes.Equal(c.bufA[:na], c.bufB[:nb]) {
			return false, nil
		}
		if doneA || doneB {
			return doneA == doneB, nil
		}
	}
}

// readDone reports whether an io.ReadFull error means the end of the input;
// any other non-nil error is returned.
func readDone(err error) (bool, error) {
	switch {
	case err == nil:
		return false, nil
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return true, nil
	default:
		return false, err
	}
}
