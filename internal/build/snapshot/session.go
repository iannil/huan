package snapshot

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
)

const (
	racyWindowNS     = 2_000_000_000
	unknownModNS     = -1
	writerTempPrefix = ".huan-tmp-"
)

var nowNS = func() int64 { return time.Now().UnixNano() }

// SessionOptions configures Open.
type SessionOptions struct {
	Dir, PublishDir string
	Header          Header
	Blockers        Blockers
	Prev            *Snapshot
	Workers         int
	Logf            func(string, ...any)
}

// Stats counts what a session decided per unique path.
type Stats struct{ Written, Skipped, Removed, Untrusted int }

type fileState struct {
	hash        Hash
	size, modNS int64
}

type outputRecord struct {
	lang                              string
	source                            Source
	coreHash                          Hash
	srcSize, srcModNS                 int64
	staticWrites                      int
	written, failed, scanned, dropped bool
	final                             fileState
}

type scanJob struct {
	key   string
	reuse bool
	prev  fileState
	ext   map[string][]byte
}

// Session decides which output files may be skipped during a build.
type Session struct {
	opts        SessionOptions
	publishDir  string
	logf        func(string, ...any)
	reason      Reason
	incremental bool
	disabled    bool
	startNS     int64
	prev        *Snapshot
	untrusted   map[string]bool

	mu          sync.Mutex
	unlock      func()
	langs       map[string]*LangSession
	produced    map[string]*outputRecord
	derived     map[string]*Entry
	unsettled   map[string]string
	removedKeys map[string]bool
	removed     int
	hookFailed  bool
	finished    bool
	result      *Snapshot
}

// LangSession records the output of one language (thread-safe).
type LangSession struct {
	s                 *Session
	code, dir, prefix string
	valid             bool
	removed           []string
}

// Open decides build mode, acquires the lock, verifies disk when incremental, and marks in-progress.
func Open(opts SessionOptions) *Session {
	logf := opts.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	s := &Session{
		opts: opts, publishDir: absClean(opts.PublishDir), logf: logf, startNS: nowNS(),
		untrusted: map[string]bool{}, langs: map[string]*LangSession{}, produced: map[string]*outputRecord{},
		derived: map[string]*Entry{}, unsettled: map[string]string{}, removedKeys: map[string]bool{},
	}
	if opts.Blockers.NoCache {
		s.disable(ReasonForced)
		return s
	}
	if r := Decide(nil, nil, opts.Header, opts.Blockers, false, true); r.DisablesSnapshot() {
		s.disable(r)
		return s
	}
	memory := opts.Dir == ""
	if !memory {
		unlock, ok, err := Lock(opts.Dir)
		if err != nil || !ok {
			s.logf("snapshot: lock %s not acquired (err=%v); building full without a snapshot", opts.Dir, err)
			s.disable(ReasonLocked)
			return s
		}
		s.unlock = unlock
	}
	var prev *Snapshot
	var loadErr error
	if opts.Prev != nil {
		prev = opts.Prev
	} else if !memory {
		prev, loadErr = Load(opts.Dir)
		if loadErr != nil {
			prev = nil
		}
	}
	info, statErr := os.Stat(s.publishDir)
	reason := Decide(prev, loadErr, opts.Header, opts.Blockers, !memory && InProgress(opts.Dir), statErr == nil && info.IsDir())
	if reason == "" {
		report, vr, err := VerifyDisk(s.publishDir, prev, opts.Workers)
		if err != nil {
			s.logf("snapshot: verify publish dir: %v", err)
			reason = ReasonUnreadable
		} else if vr != "" {
			reason = vr
		} else {
			if report.Untrusted != nil {
				s.untrusted = report.Untrusted
			}
			if len(report.RemovedExtra) > 0 {
				s.logf("snapshot: removed %d files no snapshot entry owns", len(report.RemovedExtra))
			}
		}
	}
	s.reason, s.incremental = reason, reason == ""
	if s.incremental {
		s.prev = prev
	} else {
		s.untrusted = map[string]bool{}
	}
	if reason.DisablesSnapshot() {
		s.disable(reason)
		return s
	}
	if !memory {
		if err := MarkInProgress(opts.Dir); err != nil {
			s.logf("snapshot: write in-progress marker: %v", err)
			if reason == "" {
				reason = ReasonUnreadable
			}
			s.disable(reason)
		}
	}
	return s
}

func (s *Session) disable(r Reason)  { s.reason, s.incremental, s.disabled = r, false, true }
func (s *Session) Incremental() bool { return s.incremental }
func (s *Session) Reason() Reason    { return s.reason }
func (s *Session) Disabled() bool    { return s.disabled }
func (s *Session) HookFailed()       { s.Invalidate() }
func (s *Session) Invalidate()       { s.mu.Lock(); s.hookFailed = true; s.mu.Unlock() }
func (s *Session) Result() *Snapshot { s.mu.Lock(); defer s.mu.Unlock(); return s.result }
func (s *Session) fullPath(k string) string {
	return filepath.Join(s.publishDir, filepath.FromSlash(k))
}

func (s *Session) prevEntry(key string) *Entry {
	if s.prev == nil {
		return nil
	}
	return s.prev.Entries[key]
}

// Lang returns the LangSession for code, creating it on first call.
func (s *Session) Lang(code, outputDir string) *LangSession {
	s.mu.Lock()
	if l, ok := s.langs[code]; ok {
		s.mu.Unlock()
		return l
	}
	l := &LangSession{s: s, code: code, dir: absClean(outputDir)}
	if rel, ok := relInside(s.publishDir, l.dir); ok {
		l.valid = true
		if rel != "." {
			l.prefix = filepath.ToSlash(rel)
		}
	}
	s.langs[code] = l
	s.mu.Unlock()
	if !l.valid {
		s.logf("snapshot: output dir %s of language %q is outside the publish dir; its files are always written", outputDir, code)
	}
	return l
}

// Stats reports the session's counters.
func (s *Session) Stats() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := Stats{Removed: s.removed, Untrusted: len(s.untrusted)}
	for _, rec := range s.produced {
		if rec.written {
			st.Written++
		} else {
			st.Skipped++
		}
	}
	return st
}

// RemovedPaths returns the sorted publish-root-relative paths RemoveStale deleted.
func (s *Session) RemovedPaths() []string {
	s.mu.Lock()
	paths := make([]string, 0, len(s.removedKeys))
	for k := range s.removedKeys {
		paths = append(paths, k)
	}
	s.mu.Unlock()
	sort.Strings(paths)
	return paths
}

// Finish saves the new snapshot and clears the marker if eligible, always releasing the lock.
func (s *Session) Finish(buildErr error) error {
	defer func() {
		s.mu.Lock()
		unlock := s.unlock
		s.unlock = nil
		s.mu.Unlock()
		if unlock != nil {
			unlock()
		}
	}()
	s.mu.Lock()
	if s.finished {
		s.mu.Unlock()
		return nil
	}
	s.finished = true
	skip := s.disabled || buildErr != nil || s.hookFailed
	var stranded string
	if !skip {
		if key, writer, owner, ok := s.strandedCrossLangLocked(); ok {
			stranded = fmt.Sprintf("snapshot: language %q wrote %s inside the output dir of language %q, which did not write it; a full build would drop it, so no snapshot is saved and the next build will be full", writer, key, owner)
			skip = true
		}
	}
	s.mu.Unlock()
	if stranded != "" {
		s.logf("%s", stranded)
	}
	if skip {
		return nil
	}
	snap, err := s.buildSnapshot()
	if err != nil {
		return err
	}
	if s.opts.Dir != "" {
		if err := snap.Save(s.opts.Dir); err != nil {
			return fmt.Errorf("snapshot: save: %w", err)
		}
		if err := ClearInProgress(s.opts.Dir); err != nil {
			return fmt.Errorf("snapshot: clear in-progress marker: %w", err)
		}
	}
	s.mu.Lock()
	s.result = snap
	s.mu.Unlock()
	return nil
}

func (s *Session) skippableLocked(code, key string, src Source) *Entry {
	if !s.incremental {
		return nil
	}
	if rec := s.produced[key]; rec != nil && rec.written {
		return nil
	}
	pe := s.prevEntry(key)
	if pe == nil || pe.Source != src || pe.Lang != code || pe.Unsettled || s.untrusted[key] {
		return nil
	}
	return pe
}

func (s *Session) recordLocked(l *LangSession, key string, src Source, h Hash, srcSize, srcModNS int64, write bool) {
	rec := s.produced[key]
	if rec == nil {
		rec = &outputRecord{}
		s.produced[key] = rec
	}
	if src == SourceStatic {
		rec.staticWrites++
	}
	rec.lang, rec.source, rec.coreHash = l.code, src, h
	rec.srcSize, rec.srcModNS = srcSize, srcModNS
	rec.written = rec.written || write
	rec.failed, rec.scanned, rec.dropped = false, false, false
}

func (s *Session) strandedCrossLangLocked() (key, writer, owner string, found bool) {
	for k, rec := range s.produced {
		o, best := "", -1
		for code, lang := range s.langs {
			if lang.valid && len(lang.prefix) > best && (lang.prefix == "" || strings.HasPrefix(k, lang.prefix+"/")) {
				o, best = code, len(lang.prefix)
			}
		}
		if best >= 0 && o != rec.lang && (!found || k < key) {
			key, writer, owner, found = k, rec.lang, o, true
		}
	}
	return key, writer, owner, found
}

func (s *Session) staleEntryLocked(code, key string) bool {
	pe := s.prevEntry(key)
	return pe != nil && pe.Lang == code && (pe.Source == SourceCore || pe.Source == SourceStatic) &&
		s.produced[key] == nil && s.derived[key] == nil
}

func joinKey(prefix, rel string) string {
	if prefix == "" {
		return rel
	}
	return prefix + "/" + rel
}

func (l *LangSession) keyOf(rel string) (string, bool) {
	if !l.valid {
		return "", false
	}
	rel = path.Clean(strings.TrimLeft(filepath.ToSlash(rel), "/"))
	if rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
		return "", false
	}
	return joinKey(l.prefix, rel), true
}

func (l *LangSession) relOf(key string) (string, bool) {
	if l.prefix == "" {
		return key, true
	}
	return strings.CutPrefix(key, l.prefix+"/")
}

func (l *LangSession) Tracked() bool { return l.valid }
func (l *LangSession) Atomic() bool  { return l.s.incremental }

// CheckCore records relPath as produced and reports whether it must be written.
func (l *LangSession) CheckCore(relPath string, contentHash [32]byte) bool {
	s := l.s
	key, ok := l.keyOf(relPath)
	if s.disabled || !ok {
		return true
	}
	h := Hash(contentHash)
	s.mu.Lock()
	defer s.mu.Unlock()
	pe := s.skippableLocked(l.code, key, SourceCore)
	write := pe == nil || pe.CoreHash != h
	s.recordLocked(l, key, SourceCore, h, 0, 0, write)
	return write
}

// CheckStatic records a static copy, calling hash only when size+mtime miss the previous build.
func (l *LangSession) CheckStatic(relPath string, srcSize, srcModNS int64, hash func() ([32]byte, error)) (bool, error) {
	s := l.s
	key, ok := l.keyOf(relPath)
	if s.disabled || !ok {
		return true, nil
	}
	s.mu.Lock()
	if pe := s.skippableLocked(l.code, key, SourceStatic); pe != nil && pe.SrcSize == srcSize && pe.SrcModNS == srcModNS {
		s.recordLocked(l, key, SourceStatic, pe.CoreHash, srcSize, srcModNS, false)
		s.mu.Unlock()
		return false, nil
	}
	s.mu.Unlock()
	sum, err := hash()
	if err != nil {
		return true, err
	}
	h := Hash(sum)
	s.mu.Lock()
	defer s.mu.Unlock()
	pe := s.skippableLocked(l.code, key, SourceStatic)
	write := pe == nil || pe.CoreHash != h
	s.recordLocked(l, key, SourceStatic, h, srcSize, srcModNS, write)
	return write, nil
}

// WriteFailed records that writing relPath failed, disabling snapshot save for this run.
func (l *LangSession) WriteFailed(relPath string) {
	s := l.s
	key, ok := l.keyOf(relPath)
	if s.disabled || !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hookFailed = true
	if rec := s.produced[key]; rec != nil && rec.lang == l.code {
		rec.failed = true
	}
}

// MarkUnsettled flags language-relative paths that must be rewritten on the next build.
func (l *LangSession) MarkUnsettled(paths []string) {
	s := l.s
	if s.disabled {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range paths {
		if key, ok := l.keyOf(p); ok {
			s.unsettled[key] = l.code
		}
	}
}

// Present reports whether relPath exists in this build's output (asset gate).
func (l *LangSession) Present(relPath string) bool {
	s := l.s
	key, ok := l.keyOf(relPath)
	if !s.incremental || !ok {
		info, err := os.Stat(filepath.Join(l.dir, filepath.FromSlash(relPath)))
		return err == nil && info.Mode().IsRegular()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if rec := s.produced[key]; rec != nil && !rec.dropped {
		return true
	}
	return s.derived[key] != nil
}

// StalePath reports whether a blocking path on disk is a stale leftover removable by Writer.
func (l *LangSession) StalePath(relPath string) bool {
	s := l.s
	key, ok := l.keyOf(relPath)
	if !s.incremental || !ok {
		return false
	}
	info, err := os.Lstat(s.fullPath(key))
	if err != nil {
		return false
	}
	if info.Mode().IsRegular() {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.staleEntryLocked(l.code, key)
	}
	if !info.IsDir() {
		return false
	}
	stale, ok := l.staleUnder(key)
	if !ok || len(stale) == 0 {
		return false
	}
	only, root := true, s.fullPath(key)
	err = filepath.WalkDir(root, func(full string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return walkErr
		}
		rel, err := filepath.Rel(root, full)
		if err != nil {
			return err
		}
		if !d.Type().IsRegular() || !stale[key+"/"+filepath.ToSlash(rel)] {
			only = false
			return filepath.SkipAll
		}
		return nil
	})
	if err != nil || !only {
		return false
	}
	_, ok = l.staleUnder(key) // recheck against concurrent render workers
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

// Delta returns sorted language-relative paths written and removed this run (empty unless incremental).
func (l *LangSession) Delta() (changed, removed []string) {
	s := l.s
	if !s.incremental || !l.valid {
		return nil, nil
	}
	s.mu.Lock()
	for key, rec := range s.produced {
		if rec.lang == l.code && rec.written && !rec.failed {
			if rel, ok := l.relOf(key); ok {
				changed = append(changed, rel)
			}
		}
	}
	removed = append([]string(nil), l.removed...)
	s.mu.Unlock()
	sort.Strings(changed)
	sort.Strings(removed)
	return changed, removed
}

// RemoveStale deletes this language's unproduced core/static entries, prunes empty dirs,
// and returns the sorted language-relative paths removed.
func (l *LangSession) RemoveStale() (removed []string, err error) {
	s := l.s
	if !s.incremental || !l.valid || s.prev == nil {
		return nil, nil
	}
	s.mu.Lock()
	var stale []string
	for key := range s.prev.Entries {
		if _, ok := l.relOf(key); ok && !s.removedKeys[key] && s.staleEntryLocked(l.code, key) {
			stale = append(stale, key)
		}
	}
	s.mu.Unlock()
	sort.Strings(stale)

	aliases := &aliasIndex{s: s}
	dirSet := map[string]bool{}
	for _, key := range stale {
		rel, _ := l.relOf(key)
		full := s.fullPath(key)
		info, lerr := os.Lstat(full)
		switch {
		case lerr == nil && info.IsDir():
			s.logf("snapshot: stale entry %s is a directory; left in place", key)
		case lerr == nil:
			if produced, ok := aliases.find(key, info); ok {
				s.logf("snapshot: stale entry %s is the same file as %s produced this run (case or Unicode alias); kept, and the next build will be full", key, produced)
				s.Invalidate()
				continue
			}
			if rerr := os.Remove(full); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) && !errors.Is(rerr, syscall.ENOTDIR) {
				err = fmt.Errorf("snapshot: remove stale %s: %w", key, rerr)
			}
		case !errors.Is(lerr, fs.ErrNotExist) && !errors.Is(lerr, syscall.ENOTDIR):
			err = fmt.Errorf("snapshot: stat stale %s: %w", key, lerr)
		}
		if err != nil {
			break
		}
		removed = append(removed, rel)
		for d := path.Dir(rel); d != "." && d != "/"; d = path.Dir(d) {
			dirSet[d] = true
		}
	}
	if len(dirSet) > 0 {
		others := l.otherPrefixes()
		dirs := make([]string, 0, len(dirSet))
		for d := range dirSet {
			dirs = append(dirs, d)
		}
		sort.Slice(dirs, func(i, j int) bool {
			di, dj := strings.Count(dirs[i], "/"), strings.Count(dirs[j], "/")
			if di != dj {
				return di > dj
			}
			return dirs[i] < dirs[j]
		})
		for _, d := range dirs {
			key := joinKey(l.prefix, d)
			if !others[key] {
				full := s.fullPath(key)
				if children, rerr := os.ReadDir(full); rerr == nil && len(children) == 0 {
					_ = os.Remove(full)
				}
			}
		}
	}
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

// ScanAfterHooks records final on-disk states of produced paths and discovers SourceDerived outputs.
func (l *LangSession) ScanAfterHooks() error {
	s := l.s
	if s.disabled || !l.valid {
		return nil
	}
	s.mu.Lock()
	var jobs []scanJob
	for key, rec := range s.produced {
		if rec.lang == l.code {
			jobs = append(jobs, s.producedJob(key, rec))
		}
	}
	s.mu.Unlock()
	sort.Slice(jobs, func(i, j int) bool { return jobs[i].key < jobs[j].key })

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
	l.detectProducedAliases(jobs)

	found, err := l.walkOutput()
	if err != nil {
		return err
	}
	dJobs := l.dropProducedAliases(l.derivedJobs(found))
	dRes := s.observeAll(dJobs)
	var entries []*Entry
	for i, job := range dJobs {
		r := dRes[i]
		if r.err != nil {
			return r.err
		}
		if r.exists {
			entries = append(entries, &Entry{
				Path: job.key, Lang: l.code, Source: SourceDerived,
				FinalHash: r.st.hash, Size: r.st.size, ModNS: r.st.modNS, Ext: job.ext,
			})
		}
	}
	s.mu.Lock()
	for key, e := range s.derived {
		if e.Lang == l.code {
			delete(s.derived, key)
		}
	}
	for _, e := range entries {
		if s.produced[e.Path] == nil {
			if old := s.derived[e.Path]; old == nil || old.Lang == l.code {
				s.derived[e.Path] = e
			}
		}
	}
	s.mu.Unlock()
	return nil
}

func (l *LangSession) detectProducedAliases(jobs []scanJob) {
	if len(jobs) < 2 {
		return
	}
	byParent := map[string][]string{}
	for _, j := range jobs {
		dir := strings.ToLower(path.Dir(j.key))
		byParent[dir] = append(byParent[dir], j.key)
	}
	for _, keys := range byParent {
		if len(keys) < 2 {
			continue
		}
		var seen []os.FileInfo
		for _, k := range keys {
			info, err := os.Lstat(l.s.fullPath(k))
			if err != nil {
				continue
			}
			for _, prev := range seen {
				if os.SameFile(prev, info) {
					l.s.logf("snapshot: produced path %s aliases another produced path on disk; invalidating snapshot", k)
					l.s.Invalidate()
					return
				}
			}
			seen = append(seen, info)
		}
	}
}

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

func (s *Session) applyScan(code, key string, st fileState, exists bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec := s.produced[key]
	if rec == nil || rec.lang != code {
		return true
	}
	if rec.failed {
		rec.dropped, rec.scanned = true, false
		return true
	}
	if !exists {
		rec.dropped, rec.scanned = true, false
		return false
	}
	rec.final, rec.scanned, rec.dropped = st, true, false
	return true
}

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
		if walkErr != nil || full == root {
			return walkErr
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
		case strings.HasPrefix(d.Name(), writerTempPrefix) && !s.isProduced(key):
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

func (s *Session) isProduced(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.produced[key] != nil
}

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
		if pe != nil && (pe.Lang != l.code || (s.incremental && pe.Source != SourceDerived && !s.removedKeys[key])) {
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

func (l *LangSession) dropProducedAliases(jobs []scanJob) []scanJob {
	if len(jobs) == 0 {
		return jobs
	}
	s, aliases, logged, kept := l.s, &aliasIndex{s: l.s}, false, jobs[:0]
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

type observation struct {
	st     fileState
	exists bool
	err    error
}

func (s *Session) observeAll(jobs []scanJob) []observation {
	results := make([]observation, len(jobs))
	runPool(len(jobs), s.opts.Workers, func(i int) {
		st, exists, err := observeFile(s.fullPath(jobs[i].key), jobs[i])
		results[i] = observation{st, exists, err}
	})
	return results
}

func observeFile(full string, job scanJob) (fileState, bool, error) {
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
	return hashRegularFile(full, job.key)
}

func (s *Session) buildSnapshot() (*Snapshot, error) {
	s.mu.Lock()
	jobs := make(map[string]scanJob, len(s.produced))
	recs := make(map[string]outputRecord, len(s.produced))
	for key, rec := range s.produced {
		if !rec.dropped {
			recs[key] = *rec
			if !rec.scanned {
				jobs[key] = s.producedJob(key, rec)
			}
		}
	}
	derived := make([]Entry, 0, len(s.derived))
	for _, e := range s.derived {
		derived = append(derived, *e)
	}
	unsettled := make(map[string]string, len(s.unsettled))
	for k, c := range s.unsettled {
		unsettled[k] = c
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
			Path: key, Lang: rec.lang, Source: rec.source, CoreHash: rec.coreHash,
			SrcSize: rec.srcSize, SrcModNS: rec.srcModNS,
			FinalHash: rec.final.hash, Size: rec.final.size, ModNS: rec.final.modNS,
		}
		if pe := s.prevEntry(key); pe != nil && pe.Source == rec.source {
			e.Ext = pe.Ext
		}
		if rec.source == SourceStatic && rec.staticWrites > 1 {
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
	racyFrom := s.startNS - racyWindowNS
	for _, e := range entries {
		if e.ModNS >= racyFrom {
			e.ModNS = unknownModNS
		}
		if e.Source == SourceStatic && e.SrcModNS >= racyFrom {
			e.SrcModNS = unknownModNS
		}
	}
	return &Snapshot{Header: s.opts.Header, Entries: entries}, nil
}

type aliasIndex struct {
	s        *Session
	built    bool
	byParent map[string][]string
	nonASCII map[int][]string
	byDepth  map[int][]string
	stats    map[string]fs.FileInfo
}

func (a *aliasIndex) find(key string, info fs.FileInfo) (string, bool) {
	if !a.built {
		a.built = true
		a.byParent, a.nonASCII, a.byDepth, a.stats = map[string][]string{}, map[int][]string{}, map[int][]string{}, map[string]fs.FileInfo{}
		a.s.mu.Lock()
		keys := make([]string, 0, len(a.s.produced))
		for k := range a.s.produced {
			keys = append(keys, k)
		}
		a.s.mu.Unlock()
		sort.Strings(keys)
		for _, k := range keys {
			parent, depth := path.Dir(k), strings.Count(k, "/")
			a.byDepth[depth] = append(a.byDepth[depth], k)
			if isASCII(parent) {
				lower := strings.ToLower(parent)
				a.byParent[lower] = append(a.byParent[lower], k)
			} else {
				a.nonASCII[depth] = append(a.nonASCII[depth], k)
			}
		}
	}
	parent, depth := path.Dir(key), strings.Count(key, "/")
	lists := [][]string{a.byDepth[depth]}
	if isASCII(parent) {
		lists = [][]string{a.byParent[strings.ToLower(parent)], a.nonASCII[depth]}
	}
	for _, list := range lists {
		for _, cand := range list {
			ci, cached := a.stats[cand]
			if !cached {
				if fi, err := os.Lstat(a.s.fullPath(cand)); err == nil {
					ci = fi
				}
				a.stats[cand] = ci
			}
			if ci != nil && os.SameFile(info, ci) {
				return cand, true
			}
		}
	}
	return "", false
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}
