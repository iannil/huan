package snapshot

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

const compareChunk = 64 << 10

// TreeDiff is the outcome of CompareTrees with sorted, slash-separated relative paths.
type TreeDiff struct {
	OnlyInA, OnlyInB, Different, Exempt []string
	Compared                            int
}

// Empty reports whether the trees are equal apart from Exempt paths.
func (d TreeDiff) Empty() bool {
	return len(d.OnlyInA) == 0 && len(d.OnlyInB) == 0 && len(d.Different) == 0
}

type treeEntry struct {
	full string
	kind uint8 // 0=file, 1=dir, 2=symlink, 3=other
}

// CompareTrees compares two directories file by file; paths in presenceOnly check existence only.
func CompareTrees(a, b string, presenceOnly map[string]bool) (TreeDiff, error) {
	treeA, err := scanCompareTree(a)
	if err != nil {
		return TreeDiff{}, err
	}
	treeB, err := scanCompareTree(b)
	if err != nil {
		return TreeDiff{}, err
	}
	keys := make([]string, 0, len(treeA)+len(treeB))
	for k := range treeA {
		keys = append(keys, k)
	}
	for k := range treeB {
		if _, ok := treeA[k]; !ok {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)

	bufA, bufB := make([]byte, compareChunk), make([]byte, compareChunk)
	var d TreeDiff
	for _, key := range keys {
		ea, okA := treeA[key]
		eb, okB := treeB[key]
		switch {
		case okA && okB:
			if ea.kind == 1 && eb.kind == 1 {
				continue
			}
			if ea.kind != eb.kind || (presenceOnly[key] && ea.kind != 0) {
				d.Different = append(d.Different, key)
				continue
			}
			if presenceOnly[key] {
				d.Exempt = append(d.Exempt, key)
				continue
			}
			d.Compared++
			same, err := sameEntry(ea, eb, bufA, bufB)
			if err != nil {
				return TreeDiff{}, fmt.Errorf("compare trees: %s: %w", key, err)
			}
			if !same {
				d.Different = append(d.Different, key)
			}
		case okA && ea.kind != 1:
			d.OnlyInA = append(d.OnlyInA, key)
		case okB && eb.kind != 1:
			d.OnlyInB = append(d.OnlyInB, key)
		}
	}
	return d, nil
}

func scanCompareTree(root string) (map[string]treeEntry, error) {
	resolved, err := resolveDir(root, "compare trees")
	if err != nil {
		return nil, err
	}
	tree := map[string]treeEntry{}
	err = filepath.WalkDir(resolved, func(full string, d fs.DirEntry, err error) error {
		if err != nil || full == resolved {
			return err
		}
		rel, err := filepath.Rel(resolved, full)
		if err != nil {
			return err
		}
		var kind uint8 = 3
		switch t := d.Type(); {
		case t.IsDir():
			kind = 1
		case t&fs.ModeSymlink != 0:
			kind = 2
		case t.IsRegular():
			kind = 0
		}
		tree[filepath.ToSlash(rel)] = treeEntry{full: full, kind: kind}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("compare trees: walk %s: %w", root, err)
	}
	return tree, nil
}

func sameEntry(ea, eb treeEntry, bufA, bufB []byte) (bool, error) {
	if ea.kind == 2 {
		ta, err := os.Readlink(ea.full)
		if err != nil {
			return false, err
		}
		tb, err := os.Readlink(eb.full)
		return ta == tb, err
	}
	if ea.kind != 0 {
		return false, nil
	}
	ia, err := os.Lstat(ea.full)
	if err != nil {
		return false, err
	}
	ib, err := os.Lstat(eb.full)
	if err != nil {
		return false, err
	}
	if !ia.Mode().IsRegular() || !ib.Mode().IsRegular() || ia.Size() != ib.Size() {
		return false, nil
	}
	fa, err := os.Open(ea.full)
	if err != nil {
		return false, err
	}
	defer fa.Close()
	fb, err := os.Open(eb.full)
	if err != nil {
		return false, err
	}
	defer fb.Close()
	for {
		na, errA := io.ReadFull(fa, bufA)
		nb, errB := io.ReadFull(fb, bufB)
		doneA := errors.Is(errA, io.EOF) || errors.Is(errA, io.ErrUnexpectedEOF)
		if errA != nil && !doneA {
			return false, errA
		}
		doneB := errors.Is(errB, io.EOF) || errors.Is(errB, io.ErrUnexpectedEOF)
		if errB != nil && !doneB {
			return false, errB
		}
		if !bytes.Equal(bufA[:na], bufB[:nb]) {
			return false, nil
		}
		if doneA || doneB {
			return doneA == doneB, nil
		}
	}
}
