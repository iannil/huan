package snapshot

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
)

// UntrustedFullThreshold is the maximum fraction of untrusted entries (excluding Unsettled)
// that still allows an incremental build.
const UntrustedFullThreshold = 0.20

// DiskReport is the outcome of VerifyDisk.
type DiskReport struct {
	Untrusted    map[string]bool
	RemovedExtra []string
	Rehashed     int
}

// VerifyDisk walks publishDir against prev, refreshes ModNS on rehash matches,
// deletes unowned regular files, and returns a Reason if the build must fall back to full.
func VerifyDisk(publishDir string, prev *Snapshot, workers int) (DiskReport, Reason, error) {
	report := DiskReport{Untrusted: map[string]bool{}}
	if prev == nil {
		return report, "", errors.New("snapshot: VerifyDisk: nil snapshot")
	}
	root, err := resolveDir(publishDir, "snapshot: publish dir")
	if err != nil {
		return report, "", err
	}

	type diskJob struct {
		key, full string
		entry     *Entry
	}
	type diskVerdict struct {
		trusted, rehashed bool
		size, modNS       int64
	}
	var jobs []diskJob
	var strays, dirs []string
	matched := map[string]bool{}
	foreign := false

	err = filepath.WalkDir(root, func(full string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || full == root {
			return walkErr
		}
		rel, err := filepath.Rel(root, full)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		e, owned := prev.Entries[rel]
		if owned {
			matched[rel] = true
		}
		switch {
		case d.Type().IsRegular():
			if !owned {
				strays = append(strays, rel)
			} else if e == nil || e.Unsettled {
				report.Untrusted[rel] = true
			} else {
				jobs = append(jobs, diskJob{rel, full, e})
			}
		case !d.IsDir():
			foreign = true
			if owned {
				report.Untrusted[rel] = true
			}
		default:
			if owned {
				report.Untrusted[rel] = true
			}
			dirs = append(dirs, rel)
		}
		return nil
	})
	if err != nil {
		return report, "", fmt.Errorf("snapshot: walk publish dir: %w", err)
	}

	verdicts := make([]diskVerdict, len(jobs))
	runPool(len(jobs), workers, func(i int) {
		j := jobs[i]
		info, err := os.Lstat(j.full)
		if err != nil || !info.Mode().IsRegular() {
			return
		}
		if info.Size() == j.entry.Size && info.ModTime().UnixNano() == j.entry.ModNS {
			verdicts[i] = diskVerdict{trusted: true}
			return
		}
		if st, ok, err := hashRegularFile(j.full, j.key); err == nil && ok && st.hash == j.entry.FinalHash {
			verdicts[i] = diskVerdict{trusted: true, rehashed: true, size: st.size, modNS: st.modNS}
		}
	})
	for i, v := range verdicts {
		if !v.trusted {
			report.Untrusted[jobs[i].key] = true
		} else if v.rehashed {
			jobs[i].entry.Size, jobs[i].entry.ModNS = v.size, v.modNS
			report.Rehashed++
		}
	}
	for key, e := range prev.Entries {
		if e == nil || e.Unsettled || !matched[key] {
			report.Untrusted[key] = true
		}
	}

	counted, derived := 0, false
	for key := range report.Untrusted {
		e := prev.Entries[key]
		if e != nil && e.Source == SourceDerived {
			derived = true
		}
		if e == nil || !e.Unsettled {
			counted++
		}
	}
	switch {
	case derived:
		return report, ReasonDerivedUntrusted, nil
	case foreign:
		return report, ReasonForeignOutput, nil
	case len(prev.Entries) > 0 && float64(counted)/float64(len(prev.Entries)) > UntrustedFullThreshold:
		return report, ReasonTooManyUntrusted, nil
	}

	removed, err := removeStrays(root, strays, prev, matched, report.Untrusted)
	report.RemovedExtra = removed
	if err != nil {
		return report, "", err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		full := filepath.Join(root, filepath.FromSlash(dirs[i]))
		if children, err := os.ReadDir(full); err == nil && len(children) == 0 {
			_ = os.Remove(full)
		}
	}
	return report, "", nil
}

func removeStrays(root string, strays []string, prev *Snapshot, matched, untrusted map[string]bool) ([]string, error) {
	if len(strays) == 0 {
		return nil, nil
	}
	type entryAlias struct {
		key  string
		info fs.FileInfo
	}
	var unmatched []string
	for key := range prev.Entries {
		if !matched[key] {
			unmatched = append(unmatched, key)
		}
	}
	sort.Strings(unmatched)
	var aliases []entryAlias
	for _, key := range unmatched {
		if info, err := os.Stat(filepath.Join(root, filepath.FromSlash(key))); err == nil {
			aliases = append(aliases, entryAlias{key, info})
		}
	}
	var removed []string
	for _, rel := range strays {
		full := filepath.Join(root, filepath.FromSlash(rel))
		info, err := os.Lstat(full)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			sort.Strings(removed)
			return removed, fmt.Errorf("snapshot: stat extra file %s: %w", rel, err)
		}
		if !info.Mode().IsRegular() {
			continue
		}
		aliased := false
		for _, a := range aliases {
			if os.SameFile(a.info, info) {
				untrusted[a.key] = true
				aliased = true
				break
			}
		}
		if aliased {
			continue
		}
		if err := os.Remove(full); err != nil && !errors.Is(err, fs.ErrNotExist) {
			sort.Strings(removed)
			return removed, fmt.Errorf("snapshot: remove extra file %s: %w", rel, err)
		}
		removed = append(removed, rel)
	}
	sort.Strings(removed)
	return removed, nil
}
