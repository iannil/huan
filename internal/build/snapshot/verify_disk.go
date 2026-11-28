package snapshot

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"sync"
)

// UntrustedFullThreshold is the largest share of untrusted entries (Unsettled
// entries excluded) that still allows an incremental build. A share strictly
// greater than this value forces a full build.
const UntrustedFullThreshold = 0.20

// DiskReport is the outcome of VerifyDisk.
type DiskReport struct {
	Untrusted    map[string]bool // entry paths whose disk content no longer matches FinalHash, or missing
	RemovedExtra []string        // files deleted because no entry owns them
	Rehashed     int
}

// diskJob is one regular file on disk owned by a settled entry.
type diskJob struct {
	key   string
	entry *Entry
	full  string
}

// diskVerdict is the result of checking one diskJob. size and modNS are only
// meaningful when rehashed is true.
type diskVerdict struct {
	trusted  bool
	rehashed bool
	size     int64
	modNS    int64
}

// diskScan is what a walk of the publish directory found.
type diskScan struct {
	jobs      []diskJob
	matched   map[string]bool // entry keys whose path exists on disk (any file type)
	strays    []string        // regular files with no entry, slash-separated and relative
	dirs      []string        // real directories below root, in walk (pre-)order
	foreign   bool            // an unowned symlink or irregular file exists
	untrusted map[string]bool
}

// entryAlias is an unmatched entry whose path still resolves to a file, for
// example through Unicode normalization or case folding of the file system.
type entryAlias struct {
	key  string
	info fs.FileInfo
}

// VerifyDisk walks publishDir, compares each file with prev, refreshes ModNS
// for entries whose content still matches, deletes files no entry owns, and
// marks Unsettled entries untrusted. It returns ReasonTooManyUntrusted or
// ReasonDerivedUntrusted when the build must fall back to full.
//
// It also returns ReasonForeignOutput when an unowned symlink or irregular
// file exists, since only a full build's clean removes those. Nothing is
// deleted when a non-empty Reason is returned; otherwise every empty
// directory below publishDir is pruned. workers <= 0 means
// runtime.GOMAXPROCS(0).
func VerifyDisk(publishDir string, prev *Snapshot, workers int) (DiskReport, Reason, error) {
	report := DiskReport{Untrusted: map[string]bool{}}
	if prev == nil {
		return report, "", errors.New("snapshot: VerifyDisk: nil snapshot")
	}
	root, err := resolvePublishRoot(publishDir)
	if err != nil {
		return report, "", err
	}
	scan, err := scanPublishDir(root, prev)
	if err != nil {
		return report, "", err
	}
	report.Untrusted = scan.untrusted
	applyVerdicts(scan.jobs, verifyEntries(scan.jobs, workers), &report)
	markMissingAndUnsettled(prev, scan.matched, report.Untrusted)

	if reason := untrustedReason(prev, report.Untrusted, scan.foreign); reason != "" {
		return report, reason, nil
	}

	removed, err := removeStrays(root, scan.strays, unmatchedEntryKeys(prev, scan.matched), report.Untrusted)
	report.RemovedExtra = removed
	if err != nil {
		return report, "", err
	}
	pruneEmptyDirs(root, scan.dirs)
	return report, "", nil
}

// resolvePublishRoot resolves symlinks in publishDir and checks that it is a
// directory.
func resolvePublishRoot(publishDir string) (string, error) {
	root, err := filepath.EvalSymlinks(publishDir)
	if err != nil {
		return "", fmt.Errorf("snapshot: publish dir: %w", err)
	}
	info, err := os.Stat(root)
	if err != nil {
		return "", fmt.Errorf("snapshot: publish dir: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("snapshot: publish dir %s is not a directory", publishDir)
	}
	return root, nil
}

// scanPublishDir walks root without following symlinks and classifies every
// path against prev.
func scanPublishDir(root string, prev *Snapshot) (*diskScan, error) {
	scan := &diskScan{matched: map[string]bool{}, untrusted: map[string]bool{}}
	err := filepath.WalkDir(root, func(full string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if full == root {
			return nil
		}
		rel, err := filepath.Rel(root, full)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		e, owned := prev.Entries[rel]
		if owned {
			scan.matched[rel] = true
		}
		switch {
		case d.Type().IsRegular():
			if !owned {
				scan.strays = append(scan.strays, rel)
			} else if e == nil || e.Unsettled {
				scan.untrusted[rel] = true
			} else {
				scan.jobs = append(scan.jobs, diskJob{key: rel, entry: e, full: full})
			}
		case owned:
			// Directories, symlinks and other irregular files never hold an
			// entry's final content.
			scan.untrusted[rel] = true
		case !d.IsDir():
			// An unowned symlink or irregular file: never followed or deleted
			// here, so the build must fall back to full.
			scan.foreign = true
		}
		if d.IsDir() {
			scan.dirs = append(scan.dirs, rel)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("snapshot: walk publish dir: %w", err)
	}
	return scan, nil
}

// verifyEntries checks jobs in parallel. Each worker writes only its own
// verdict slots, and entries are read but never written here.
func verifyEntries(jobs []diskJob, workers int) []diskVerdict {
	verdicts := make([]diskVerdict, len(jobs))
	if workers <= 0 {
		workers = runtime.GOMAXPROCS(0)
	}
	if workers > len(jobs) {
		workers = len(jobs)
	}
	next := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				verdicts[i] = verifyEntry(jobs[i])
			}
		}()
	}
	for i := range jobs {
		next <- i
	}
	close(next)
	wg.Wait()
	return verdicts
}

// verifyEntry trusts a file whose size and mtime match the entry, and
// otherwise trusts it only when its SHA-256 equals the entry's FinalHash.
// Any error makes the file untrusted.
func verifyEntry(job diskJob) diskVerdict {
	info, err := os.Lstat(job.full)
	if err != nil || !info.Mode().IsRegular() {
		return diskVerdict{}
	}
	if info.Size() == job.entry.Size && info.ModTime().UnixNano() == job.entry.ModNS {
		return diskVerdict{trusted: true}
	}
	f, err := os.Open(job.full)
	if err != nil {
		return diskVerdict{}
	}
	defer f.Close()
	// Stat before reading: if the file changes while it is hashed, the
	// recorded mtime is the older one and the next build hashes it again.
	opened, err := f.Stat()
	if err != nil || !opened.Mode().IsRegular() {
		return diskVerdict{}
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return diskVerdict{}
	}
	var sum Hash
	copy(sum[:], h.Sum(nil))
	if sum != job.entry.FinalHash {
		return diskVerdict{}
	}
	return diskVerdict{
		trusted:  true,
		rehashed: true,
		size:     opened.Size(),
		modNS:    opened.ModTime().UnixNano(),
	}
}

// applyVerdicts records verdicts in the report and refreshes the stat data of
// rehashed entries. It runs after all workers have finished.
func applyVerdicts(jobs []diskJob, verdicts []diskVerdict, report *DiskReport) {
	for i, v := range verdicts {
		job := jobs[i]
		if !v.trusted {
			report.Untrusted[job.key] = true
			continue
		}
		if v.rehashed {
			job.entry.Size = v.size
			job.entry.ModNS = v.modNS
			report.Rehashed++
		}
	}
}

// markMissingAndUnsettled marks entries not found on disk, and all Unsettled
// entries, untrusted.
func markMissingAndUnsettled(prev *Snapshot, matched, untrusted map[string]bool) {
	for key, e := range prev.Entries {
		if e == nil || e.Unsettled || !matched[key] {
			untrusted[key] = true
		}
	}
}

// untrustedReason decides whether the disk state forces a full build. The
// order is: an untrusted derived entry, foreign output, then the threshold.
// Unsettled entries do not count toward the threshold.
func untrustedReason(prev *Snapshot, untrusted map[string]bool, foreign bool) Reason {
	counted := 0
	derived := false
	for key := range untrusted {
		e := prev.Entries[key]
		if e != nil && e.Source == SourceDerived {
			derived = true
		}
		if e == nil || !e.Unsettled {
			counted++
		}
	}
	if derived {
		return ReasonDerivedUntrusted
	}
	if foreign {
		return ReasonForeignOutput
	}
	total := len(prev.Entries)
	if total > 0 && float64(counted)/float64(total) > UntrustedFullThreshold {
		return ReasonTooManyUntrusted
	}
	return ""
}

// unmatchedEntryKeys returns the sorted keys of entries the walk did not find.
func unmatchedEntryKeys(prev *Snapshot, matched map[string]bool) []string {
	var keys []string
	for key := range prev.Entries {
		if !matched[key] {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	return keys
}

// removeStrays deletes regular files that no entry owns. A stray that is the
// same file as an unmatched entry's path (the file system resolved the
// entry's name to it) is kept, and that entry is marked untrusted.
func removeStrays(root string, strays, unmatched []string, untrusted map[string]bool) ([]string, error) {
	if len(strays) == 0 {
		return nil, nil
	}
	aliases := statEntryAliases(root, unmatched)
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
		if key, ok := findAlias(aliases, info); ok {
			untrusted[key] = true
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

// statEntryAliases stats the paths of unmatched entries; those that still
// resolve to a file are potential aliases of a stray file.
func statEntryAliases(root string, unmatched []string) []entryAlias {
	var aliases []entryAlias
	for _, key := range unmatched {
		info, err := os.Stat(filepath.Join(root, filepath.FromSlash(key)))
		if err != nil {
			continue
		}
		aliases = append(aliases, entryAlias{key: key, info: info})
	}
	return aliases
}

// findAlias returns the key of the entry whose path is the same file as info.
func findAlias(aliases []entryAlias, info fs.FileInfo) (string, bool) {
	for _, a := range aliases {
		if os.SameFile(a.info, info) {
			return a.key, true
		}
	}
	return "", false
}

// pruneEmptyDirs removes every empty directory below root, deepest first, so
// a directory holding only empty directories goes too. dirs is in walk
// pre-order, so iterating it backwards visits children before parents. root
// itself is never in dirs. Failures are ignored: a leftover empty directory
// is harmless.
func pruneEmptyDirs(root string, dirs []string) {
	for i := len(dirs) - 1; i >= 0; i-- {
		full := filepath.Join(root, filepath.FromSlash(dirs[i]))
		children, err := os.ReadDir(full)
		if err != nil || len(children) > 0 {
			continue
		}
		_ = os.Remove(full)
	}
}
