package snapshot

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"
)

// writerTempPrefix names the temp files internal/output uses for atomic
// writes; a leftover one is never output.
const writerTempPrefix = ".huan-tmp-"

// scanJob is one file whose final state must be recorded. When reuse is set
// the file keeps prev.hash as long as its size and mtime equal prev's.
type scanJob struct {
	key   string
	reuse bool
	prev  fileState
	ext   map[string][]byte
}

// RemoveStale deletes this language's core/static entries not produced this
// run, prunes directories that became empty and returns the removed paths
// relative to the output dir, sorted. It does nothing outside incremental
// mode.
//
// A stale path that is the same file as a path produced this run (the file
// system folds case or Unicode normalization, so "Robots.txt" still opens
// the new "robots.txt") is never removed: that would delete the new output.
// The session is invalidated instead, so the next build is full and writes
// the file under its new name.
func (l *LangSession) RemoveStale() (removed []string, err error) {
	s := l.s
	if !s.incremental || !l.valid {
		return nil, nil
	}
	aliases := &aliasIndex{s: s}
	var dirs []string
	for _, key := range l.staleKeys() {
		rel, _ := l.relOf(key)
		full := s.fullPath(key)
		info, lerr := os.Lstat(full)
		switch {
		case lerr == nil && info.IsDir():
			s.logf("snapshot: stale entry %s is a directory; left in place", key)
			continue
		case lerr == nil:
			if produced, ok := aliases.find(key, info); ok {
				s.logf("snapshot: stale entry %s is the same file as %s produced this run (case or Unicode alias); kept, and the next build will be full", key, produced)
				s.Invalidate()
				continue
			}
			if rerr := os.Remove(full); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
				err = fmt.Errorf("snapshot: remove stale %s: %w", key, rerr)
			}
		case !errors.Is(lerr, fs.ErrNotExist):
			err = fmt.Errorf("snapshot: stat stale %s: %w", key, lerr)
		}
		if err != nil {
			break
		}
		removed = append(removed, rel)
		dirs = append(dirs, parentDirs(rel)...)
	}
	l.pruneDirs(dirs)
	sort.Strings(removed)
	s.mu.Lock()
	for _, rel := range removed {
		s.removedKeys[joinKey(l.prefix, rel)] = true
	}
	l.removed = append(l.removed, removed...)
	s.removed += len(removed)
	s.mu.Unlock()
	return removed, err
}

// aliasIndex finds, among the paths produced this run by any language, one
// that is the same file as a stale path. Candidates are bounded by parent
// directory: case folding and Unicode normalization never change the number
// of path elements, and for ASCII-only parents they reduce to an ASCII
// case-insensitive comparison. Non-ASCII parents fall back to every produced
// path of the same depth. Lstat results are cached. It is built on first use
// and used by one goroutine.
type aliasIndex struct {
	s        *Session
	built    bool
	byParent map[string][]string    // lower-cased ASCII parent -> produced keys
	nonASCII map[int][]string       // depth -> produced keys with a non-ASCII parent
	byDepth  map[int][]string       // depth -> every produced key
	stats    map[string]fs.FileInfo // Lstat of produced keys; nil when missing
}

func (a *aliasIndex) build() {
	a.built = true
	a.byParent = map[string][]string{}
	a.nonASCII = map[int][]string{}
	a.byDepth = map[int][]string{}
	a.stats = map[string]fs.FileInfo{}
	a.s.mu.Lock()
	keys := make([]string, 0, len(a.s.produced))
	for key := range a.s.produced {
		keys = append(keys, key)
	}
	a.s.mu.Unlock()
	sort.Strings(keys)
	for _, key := range keys {
		parent, depth := path.Dir(key), strings.Count(key, "/")
		a.byDepth[depth] = append(a.byDepth[depth], key)
		if isASCII(parent) {
			lower := strings.ToLower(parent)
			a.byParent[lower] = append(a.byParent[lower], key)
		} else {
			a.nonASCII[depth] = append(a.nonASCII[depth], key)
		}
	}
}

// find returns a produced key whose file is the same file as info, the
// Lstat of the stale path key.
func (a *aliasIndex) find(key string, info fs.FileInfo) (string, bool) {
	if !a.built {
		a.build()
	}
	parent, depth := path.Dir(key), strings.Count(key, "/")
	var lists [][]string
	if isASCII(parent) {
		lists = [][]string{a.byParent[strings.ToLower(parent)], a.nonASCII[depth]}
	} else {
		lists = [][]string{a.byDepth[depth]}
	}
	for _, list := range lists {
		for _, cand := range list {
			if ci := a.lstat(cand); ci != nil && os.SameFile(info, ci) {
				return cand, true
			}
		}
	}
	return "", false
}

func (a *aliasIndex) lstat(key string) fs.FileInfo {
	if info, ok := a.stats[key]; ok {
		return info
	}
	info, err := os.Lstat(a.s.fullPath(key))
	if err != nil {
		info = nil
	}
	a.stats[key] = info
	return info
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// staleKeys returns, sorted, the previous core/static entries of this
// language below its output dir that nothing produced or derived this run.
func (l *LangSession) staleKeys() []string {
	s := l.s
	if s.prev == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var keys []string
	for key := range s.prev.Entries {
		if _, ok := l.relOf(key); !ok || s.removedKeys[key] || !s.staleEntryLocked(l.code, key) {
			continue
		}
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// parentDirs returns the ancestors of a slash path, nearest first, without ".".
func parentDirs(rel string) []string {
	var dirs []string
	for d := path.Dir(rel); d != "." && d != "/"; d = path.Dir(d) {
		dirs = append(dirs, d)
	}
	return dirs
}

// pruneDirs removes the given language-relative directories that are empty,
// deepest first. The output dir itself and other languages' output dirs are
// never removed; failures are ignored.
func (l *LangSession) pruneDirs(dirs []string) {
	if len(dirs) == 0 {
		return
	}
	others := l.otherPrefixes()
	seen := map[string]bool{}
	var unique []string
	for _, d := range dirs {
		if !seen[d] {
			seen[d] = true
			unique = append(unique, d)
		}
	}
	sort.Slice(unique, func(i, j int) bool {
		di, dj := strings.Count(unique[i], "/"), strings.Count(unique[j], "/")
		if di != dj {
			return di > dj
		}
		return unique[i] < unique[j]
	})
	for _, d := range unique {
		key := joinKey(l.prefix, d)
		if others[key] {
			continue
		}
		full := l.s.fullPath(key)
		children, err := os.ReadDir(full)
		if err != nil || len(children) > 0 {
			continue
		}
		_ = os.Remove(full)
	}
}

// otherPrefixes returns the output-dir prefixes of the other languages of
// this run.
func (l *LangSession) otherPrefixes() map[string]bool {
	s := l.s
	s.mu.Lock()
	defer s.mu.Unlock()
	others := map[string]bool{}
	for code, o := range s.langs {
		if code != l.code && o.valid && o.prefix != l.prefix {
			others[o.prefix] = true
		}
	}
	return others
}

// staleDir reports whether the directory at key holds only stale entries of
// this language: at least one previous core/static entry of this language
// lies below it, every previous entry below it is such a stale entry, nothing
// below it was produced or derived this run, it is not another language's
// output dir, and every file on disk below it is one of those entries.
func (l *LangSession) staleDir(key string) bool {
	stale, ok := l.staleUnder(key)
	if !ok || len(stale) == 0 {
		return false
	}
	if !diskHoldsOnly(l.s.fullPath(key), key, stale) {
		return false
	}
	// Recheck: a render worker may have produced a path below key meanwhile.
	_, ok = l.staleUnder(key)
	return ok
}

func (l *LangSession) staleUnder(key string) (map[string]bool, bool) {
	s := l.s
	s.mu.Lock()
	defer s.mu.Unlock()
	below := key + "/"
	for code, o := range s.langs {
		if code != l.code && o.valid && (o.prefix == key || strings.HasPrefix(o.prefix, below)) {
			return nil, false
		}
	}
	for k := range s.produced {
		if strings.HasPrefix(k, below) {
			return nil, false
		}
	}
	for k := range s.derived {
		if strings.HasPrefix(k, below) {
			return nil, false
		}
	}
	stale := map[string]bool{}
	if s.prev != nil {
		for k := range s.prev.Entries {
			if !strings.HasPrefix(k, below) {
				continue
			}
			if !s.staleEntryLocked(l.code, k) {
				return nil, false
			}
			stale[k] = true
		}
	}
	return stale, true
}

// diskHoldsOnly reports whether every non-directory below root is a regular
// file whose key is in allowed.
func diskHoldsOnly(root, key string, allowed map[string]bool) bool {
	only := true
	err := filepath.WalkDir(root, func(full string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, full)
		if err != nil {
			return err
		}
		if !d.Type().IsRegular() || !allowed[key+"/"+filepath.ToSlash(rel)] {
			only = false
			return filepath.SkipAll
		}
		return nil
	})
	return err == nil && only
}

// Delta returns the paths this language wrote this run and the paths
// RemoveStale removed, relative to its output dir and sorted. Both are empty
// outside incremental mode.
func (l *LangSession) Delta() (changed, removed []string) {
	s := l.s
	if !s.incremental || !l.valid {
		return nil, nil
	}
	s.mu.Lock()
	for key, rec := range s.produced {
		if rec.lang != l.code || !rec.written {
			continue
		}
		if rel, ok := l.relOf(key); ok {
			changed = append(changed, rel)
		}
	}
	removed = append([]string(nil), l.removed...)
	s.mu.Unlock()
	sort.Strings(changed)
	sort.Strings(removed)
	return changed, removed
}

// ScanAfterHooks records the final on-disk state of every path this language
// produced and records every other regular file in its output dir (outside
// other languages' files and dirs) as SourceDerived. Files are hashed by a
// bounded worker pool (SessionOptions.Workers).
//
// A produced path that is no regular file any more invalidates the session:
// the publish dir lacks output a clean build has. An incremental build also
// returns an error for it; a full build only saves no snapshot.
func (l *LangSession) ScanAfterHooks() error {
	s := l.s
	if s.disabled || !l.valid {
		return nil
	}
	jobs := l.producedJobs()
	results := s.observeAll(jobs)
	for i, job := range jobs {
		r := results[i]
		if r.err != nil {
			return r.err
		}
		if s.applyScan(l.code, job.key, r.st, r.exists) {
			continue
		}
		s.Invalidate()
		if s.incremental {
			return fmt.Errorf("output %s vanished after stale removal or hooks; the next build will be full", job.key)
		}
		s.logf("snapshot: %s was produced but is no regular file after hooks; no snapshot will be saved", job.key)
	}
	found, err := l.walkOutput()
	if err != nil {
		return err
	}
	derived, err := l.hashDerived(l.dropProducedAliases(l.derivedJobs(found)))
	if err != nil {
		return err
	}
	s.setDerived(l.code, derived)
	return nil
}

// producedJob describes how to record the final state of a produced path: a
// path skipped this run may keep the previous FinalHash.
func (s *Session) producedJob(key string, rec *outputRecord) scanJob {
	job := scanJob{key: key}
	if !rec.written {
		if pe := s.prevEntry(key); pe != nil {
			job.reuse = true
			job.prev = fileState{hash: pe.FinalHash, size: pe.Size, modNS: pe.ModNS}
		}
	}
	return job
}

func (l *LangSession) producedJobs() []scanJob {
	s := l.s
	s.mu.Lock()
	defer s.mu.Unlock()
	var jobs []scanJob
	for key, rec := range s.produced {
		if rec.lang == l.code {
			jobs = append(jobs, s.producedJob(key, rec))
		}
	}
	sort.Slice(jobs, func(i, j int) bool { return jobs[i].key < jobs[j].key })
	return jobs
}

// applyScan stores a produced path's final state. It returns false when the
// file no longer exists and the path was dropped. A path whose write failed
// is dropped without reporting it as vanished.
func (s *Session) applyScan(code, key string, st fileState, exists bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec := s.produced[key]
	if rec == nil || rec.lang != code {
		return true
	}
	if rec.failed {
		rec.dropped = true
		rec.scanned = false
		return true
	}
	if !exists {
		rec.dropped = true
		rec.scanned = false
		return false
	}
	rec.final = st
	rec.scanned = true
	rec.dropped = false
	return true
}

// walkOutput returns the keys of the regular files in the output dir,
// skipping other languages' output dirs and deleting writer temp files.
func (l *LangSession) walkOutput() ([]string, error) {
	s := l.s
	root, err := filepath.EvalSymlinks(l.dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("snapshot: output dir: %w", err)
	}
	others := l.otherPrefixes()
	var found []string
	err = filepath.WalkDir(root, func(full string, d fs.DirEntry, walkErr error) error {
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
		key := joinKey(l.prefix, filepath.ToSlash(rel))
		switch {
		case d.IsDir():
			if others[key] {
				return filepath.SkipDir
			}
		case strings.HasPrefix(d.Name(), writerTempPrefix):
			if rmErr := os.Remove(full); rmErr != nil && !errors.Is(rmErr, fs.ErrNotExist) {
				return fmt.Errorf("remove temp file %s: %w", key, rmErr)
			}
		case d.Type().IsRegular():
			found = append(found, key)
		default:
			s.logf("snapshot: ignoring non-regular file %s", key)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("snapshot: walk output dir: %w", err)
	}
	return found, nil
}

// derivedJobs selects the found files that are derived output of this
// language: not produced this run by anyone, not derived by another language,
// not assigned to another language by the previous snapshot (incremental
// only: a full build has no previous snapshot), and not a stale core/static
// entry RemoveStale left in place.
func (l *LangSession) derivedJobs(found []string) []scanJob {
	s := l.s
	s.mu.Lock()
	defer s.mu.Unlock()
	var jobs []scanJob
	for _, key := range found {
		if s.produced[key] != nil {
			continue
		}
		if e := s.derived[key]; e != nil && e.Lang != l.code {
			continue
		}
		pe := s.prevEntry(key)
		if pe != nil && pe.Lang != l.code {
			continue
		}
		if s.incremental && pe != nil && pe.Source != SourceDerived && !s.removedKeys[key] {
			continue
		}
		job := scanJob{key: key}
		if pe != nil && pe.Source == SourceDerived {
			job.ext = pe.Ext
			job.reuse = s.incremental && !pe.Unsettled && !s.untrusted[key]
			job.prev = fileState{hash: pe.FinalHash, size: pe.Size, modNS: pe.ModNS}
		}
		jobs = append(jobs, job)
	}
	return jobs
}

// dropProducedAliases removes derived candidates that are the same file as a
// path produced this run under another spelling: the file system folded the
// case or Unicode normalization of a directory name, so new output landed in
// the old directory. A clean build would spell the path as produced, so such
// a run saves no snapshot (the next build is full and its clean normalizes
// the directory name).
func (l *LangSession) dropProducedAliases(jobs []scanJob) []scanJob {
	if len(jobs) == 0 {
		return jobs
	}
	s := l.s
	aliases := &aliasIndex{s: s}
	logged := false
	kept := jobs[:0]
	for _, job := range jobs {
		if info, err := os.Lstat(s.fullPath(job.key)); err == nil {
			if produced, ok := aliases.find(job.key, info); ok {
				if !logged {
					logged = true
					s.logf("snapshot: %s is the same file as %s produced this run (case or Unicode alias of a directory); no snapshot will be saved and the next build will be full", job.key, produced)
				}
				s.Invalidate()
				continue
			}
		}
		kept = append(kept, job)
	}
	return kept
}

func (l *LangSession) hashDerived(jobs []scanJob) ([]*Entry, error) {
	results := l.s.observeAll(jobs)
	var entries []*Entry
	for i, job := range jobs {
		r := results[i]
		if r.err != nil {
			return nil, r.err
		}
		if !r.exists {
			continue
		}
		entries = append(entries, &Entry{
			Path:      job.key,
			Lang:      l.code,
			Source:    SourceDerived,
			FinalHash: r.st.hash,
			Size:      r.st.size,
			ModNS:     r.st.modNS,
			Ext:       job.ext,
		})
	}
	return entries, nil
}

// observation is the outcome of observeFile for one scanJob.
type observation struct {
	st     fileState
	exists bool
	err    error
}

// observeAll runs observeFile for every job on a bounded worker pool. Each
// worker writes only its own result slots; the caller applies them in job
// order after all workers have finished, so the outcome is deterministic.
func (s *Session) observeAll(jobs []scanJob) []observation {
	results := make([]observation, len(jobs))
	workers := s.opts.Workers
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
				st, exists, err := observeFile(s.fullPath(jobs[i].key), jobs[i])
				results[i] = observation{st: st, exists: exists, err: err}
			}
		}()
	}
	for i := range jobs {
		next <- i
	}
	close(next)
	wg.Wait()
	return results
}

// setDerived replaces this language's derived entries.
func (s *Session) setDerived(code string, entries []*Entry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, e := range s.derived {
		if e.Lang == code {
			delete(s.derived, key)
		}
	}
	for _, e := range entries {
		if s.produced[e.Path] != nil {
			continue
		}
		if old := s.derived[e.Path]; old != nil && old.Lang != code {
			continue
		}
		s.derived[e.Path] = e
	}
}

// observeFile returns the final state of the regular file at full; exists is
// false when it is missing or not a regular file. A file whose size and
// mtime equal job.prev keeps job.prev's hash when job.reuse is set.
func observeFile(full string, job scanJob) (st fileState, exists bool, err error) {
	info, err := os.Lstat(full)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fileState{}, false, nil
		}
		return fileState{}, false, fmt.Errorf("snapshot: stat %s: %w", job.key, err)
	}
	if !info.Mode().IsRegular() {
		return fileState{}, false, nil
	}
	if job.reuse && info.Size() == job.prev.size && info.ModTime().UnixNano() == job.prev.modNS {
		return job.prev, true, nil
	}
	f, err := os.Open(full)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fileState{}, false, nil
		}
		return fileState{}, false, fmt.Errorf("snapshot: open %s: %w", job.key, err)
	}
	defer f.Close()
	// Stat before reading: if the file changes while it is hashed, the
	// recorded mtime is the older one and the next build hashes it again.
	opened, err := f.Stat()
	if err != nil {
		return fileState{}, false, fmt.Errorf("snapshot: stat %s: %w", job.key, err)
	}
	if !opened.Mode().IsRegular() {
		return fileState{}, false, nil
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return fileState{}, false, fmt.Errorf("snapshot: read %s: %w", job.key, err)
	}
	st = fileState{size: opened.Size(), modNS: opened.ModTime().UnixNano()}
	h.Sum(st.hash[:0])
	return st, true, nil
}

// buildSnapshot assembles the new snapshot from every language's records.
// Produced paths ScanAfterHooks did not see are hashed from disk here.
func (s *Session) buildSnapshot() (*Snapshot, error) {
	s.mu.Lock()
	jobs := make(map[string]scanJob, len(s.produced))
	recs := make(map[string]outputRecord, len(s.produced))
	for key, rec := range s.produced {
		if rec.dropped {
			continue
		}
		recs[key] = *rec
		if !rec.scanned {
			jobs[key] = s.producedJob(key, rec)
		}
	}
	derived := make([]Entry, 0, len(s.derived))
	for _, e := range s.derived {
		derived = append(derived, *e)
	}
	unsettled := make(map[string]string, len(s.unsettled))
	for key, code := range s.unsettled {
		unsettled[key] = code
	}
	s.mu.Unlock()

	entries := make(map[string]*Entry, len(recs)+len(derived))
	for key, rec := range recs {
		if job, ok := jobs[key]; ok {
			st, exists, err := observeFile(s.fullPath(key), job)
			if err != nil {
				return nil, err
			}
			if !exists {
				return nil, fmt.Errorf("snapshot: %s was produced but is missing at finish", key)
			}
			rec.final = st
		}
		e := &Entry{
			Path:      key,
			Lang:      rec.lang,
			Source:    rec.source,
			CoreHash:  rec.coreHash,
			SrcSize:   rec.srcSize,
			SrcModNS:  rec.srcModNS,
			FinalHash: rec.final.hash,
			Size:      rec.final.size,
			ModNS:     rec.final.modNS,
		}
		if pe := s.prevEntry(key); pe != nil && pe.Source == rec.source {
			e.Ext = pe.Ext
		}
		if rec.source == SourceStatic && rec.staticWrites > 1 {
			// The source stat describes only the last of several writers.
			e.SrcModNS = unknownModNS
		}
		entries[key] = e
	}
	for i := range derived {
		e := derived[i]
		if _, taken := entries[e.Path]; !taken {
			entries[e.Path] = &e
		}
	}
	for key, code := range unsettled {
		if e := entries[key]; e != nil && e.Lang == code {
			e.Unsettled = true
		}
	}
	s.forgetRacyMtimes(entries)
	return &Snapshot{Header: s.opts.Header, Entries: entries}, nil
}

// forgetRacyMtimes replaces every mtime within racyWindowNS of the session
// start (or later) by unknownModNS. A file changed within one timestamp tick
// of its recorded stat could keep the same size and mtime; the next build
// must hash such a file instead of trusting its stat. VerifyDisk refreshes
// ModNS once the hash matches, so only files touched around the previous
// build are hashed again.
func (s *Session) forgetRacyMtimes(entries map[string]*Entry) {
	racyFrom := s.startNS - racyWindowNS
	for _, e := range entries {
		if e.ModNS >= racyFrom {
			e.ModNS = unknownModNS
		}
		if e.Source == SourceStatic && e.SrcModNS >= racyFrom {
			e.SrcModNS = unknownModNS
		}
	}
}
