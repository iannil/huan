package snapshot

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// racyWindowNS is how close to the start of a build a file's mtime may be
// before the snapshot stops trusting it. File systems with a coarse
// timestamp tick (HFS+, FAT, SMB and shared folders: 1-2 s) can give a file
// rewritten within one tick of the recorded stat the same size and mtime, so
// such an mtime is saved as unknownModNS and the next build hashes the file.
const racyWindowNS = 2_000_000_000

// unknownModNS is the ModNS/SrcModNS saved for a racy mtime. It never equals
// a real mtime, so the size+mtime fast paths always fall back to hashing.
const unknownModNS = -1

// nowNS is the session clock; tests replace it.
var nowNS = func() int64 { return time.Now().UnixNano() }

// SessionOptions configures Open.
type SessionOptions struct {
	Dir        string // snapshot dir; "" keeps the snapshot in memory only (dev)
	PublishDir string // absolute publish root
	Header     Header
	Blockers   Blockers
	Prev       *Snapshot // dev passes the previous in-memory snapshot; nil loads from Dir
	Workers    int
	Logf       func(string, ...any)
}

// Stats counts what a session decided. Written and Skipped count paths, not
// calls: a path written twice in one run counts once.
type Stats struct{ Written, Skipped, Removed, Untrusted int }

// fileState is the content hash and stat data of a file on disk.
type fileState struct {
	hash  Hash
	size  int64
	modNS int64
}

// outputRecord is what this run produced at one publish-root path. Source and
// hashes are those of the last Check call for the path.
// staticWrites counts the CheckStatic calls for the path this run; with more
// than one writer the saved source stat describes only the last.
type outputRecord struct {
	lang         string
	source       Source
	coreHash     Hash
	srcSize      int64
	srcModNS     int64
	staticWrites int
	written      bool // some Check call for the path returned write=true this run
	failed       bool // the Writer reported that writing the path failed
	scanned      bool // final holds the on-disk state after hooks
	dropped      bool // the file no longer existed when hooks had run
	final        fileState
}

// Session decides, for one build, which output files may be left untouched
// because the publish directory already holds their bytes. When in doubt it
// writes: a wrong skip ships a stale file.
type Session struct {
	opts        SessionOptions
	publishDir  string
	logf        func(string, ...any)
	reason      Reason
	incremental bool
	disabled    bool
	startNS     int64           // nowNS() when Open started, before any stat
	prev        *Snapshot       // read-only after Open; nil unless incremental
	untrusted   map[string]bool // read-only after Open

	mu          sync.Mutex
	unlock      func()
	langs       map[string]*LangSession
	produced    map[string]*outputRecord
	derived     map[string]*Entry // SourceDerived entries found by ScanAfterHooks
	unsettled   map[string]string // key -> code of the language that marked it
	removedKeys map[string]bool   // keys RemoveStale handled this run
	removed     int
	hookFailed  bool
	finished    bool
	result      *Snapshot
}

// LangSession records the output of one language. Its Recorder methods take
// paths relative to the language's output dir and are safe for concurrent use.
type LangSession struct {
	s       *Session
	code    string
	dir     string   // absolute output dir
	prefix  string   // outputDir relative to PublishDir, slash-separated; "" for the root
	valid   bool     // outputDir lies inside PublishDir
	removed []string // language-relative, guarded by s.mu
}

// Open decides the mode, takes the lock, runs VerifyDisk when incremental and
// writes the in-progress marker. It never fails the build: any error degrades
// to full mode with a reason.
func Open(opts SessionOptions) *Session {
	s := newSession(opts)
	if opts.Blockers.NoCache {
		s.disable(ReasonForced)
		return s
	}
	// Blockers that disable the snapshot are known before anything is read;
	// deciding them first keeps Dir untouched (Lock would create it).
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
	prev, loadErr := s.loadPrev()
	if loadErr != nil {
		prev = nil
	}
	inProgress := !memory && InProgress(opts.Dir)
	reason := Decide(prev, loadErr, opts.Header, opts.Blockers, inProgress, isDir(s.publishDir))
	if reason == "" {
		reason = s.verifyDisk(prev)
	}
	s.reason = reason
	s.incremental = reason == ""
	if s.incremental {
		s.prev = prev
	} else {
		// A full build does not trust the previous snapshot for anything,
		// including language ownership: it comes only from this run.
		s.untrusted = map[string]bool{}
	}
	if reason.DisablesSnapshot() {
		s.disable(reason)
		return s
	}
	if !memory {
		if err := MarkInProgress(opts.Dir); err != nil {
			// Without a marker a killed build could not force the next one
			// full, so this run must not save a snapshot either.
			s.logf("snapshot: write in-progress marker: %v", err)
			if reason == "" {
				reason = ReasonUnreadable
			}
			s.disable(reason)
		}
	}
	return s
}

func newSession(opts SessionOptions) *Session {
	logf := opts.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	return &Session{
		opts:        opts,
		publishDir:  absClean(opts.PublishDir),
		logf:        logf,
		startNS:     nowNS(),
		untrusted:   map[string]bool{},
		langs:       map[string]*LangSession{},
		produced:    map[string]*outputRecord{},
		derived:     map[string]*Entry{},
		unsettled:   map[string]string{},
		removedKeys: map[string]bool{},
	}
}

// disable switches to a full build that saves nothing.
func (s *Session) disable(r Reason) {
	s.reason = r
	s.incremental = false
	s.disabled = true
}

func (s *Session) loadPrev() (*Snapshot, error) {
	if s.opts.Prev != nil {
		return s.opts.Prev, nil
	}
	if s.opts.Dir == "" {
		return nil, nil
	}
	return Load(s.opts.Dir)
}

// verifyDisk runs VerifyDisk and returns the reason to build full, or "".
func (s *Session) verifyDisk(prev *Snapshot) Reason {
	report, reason, err := VerifyDisk(s.publishDir, prev, s.opts.Workers)
	if err != nil {
		s.logf("snapshot: verify publish dir: %v", err)
		return ReasonUnreadable
	}
	if reason != "" {
		return reason
	}
	if report.Untrusted != nil {
		s.untrusted = report.Untrusted
	}
	if len(report.RemovedExtra) > 0 {
		s.logf("snapshot: removed %d files no snapshot entry owns", len(report.RemovedExtra))
	}
	return ""
}

// Incremental reports whether unchanged files may be skipped.
func (s *Session) Incremental() bool { return s.incremental }

// Reason is why the build is full, or "" when it is incremental.
func (s *Session) Reason() Reason { return s.reason }

// Disabled reports that no snapshot will be saved.
func (s *Session) Disabled() bool { return s.disabled }

// Lang returns the session of one language. Calling it again with the same
// code returns the same LangSession.
func (s *Session) Lang(code, outputDir string) *LangSession {
	s.mu.Lock()
	if l, ok := s.langs[code]; ok {
		s.mu.Unlock()
		return l
	}
	l := &LangSession{s: s, code: code, dir: absClean(outputDir)}
	l.prefix, l.valid = langPrefix(s.publishDir, l.dir)
	s.langs[code] = l
	s.mu.Unlock()
	if !l.valid {
		s.logf("snapshot: output dir %s of language %q is outside the publish dir; its files are always written", outputDir, code)
	}
	return l
}

// langPrefix returns dir relative to publishDir as a slash path ("" for the
// root); ok is false when dir is not inside publishDir.
func langPrefix(publishDir, dir string) (string, bool) {
	rel, err := filepath.Rel(publishDir, dir)
	if err != nil || filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	if rel == "." {
		return "", true
	}
	return filepath.ToSlash(rel), true
}

// HookFailed records that a hook returned an error; Finish then saves nothing.
func (s *Session) HookFailed() {
	s.Invalidate()
}

// Invalidate prevents this run from saving a snapshot; the in-progress
// marker stays so the next build is full. It shares HookFailed's effect on
// Finish.
func (s *Session) Invalidate() {
	s.mu.Lock()
	s.hookFailed = true
	s.mu.Unlock()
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

// RemovedPaths returns the publish-root-relative paths RemoveStale deleted
// this run, sorted.
func (s *Session) RemovedPaths() []string {
	s.mu.Lock()
	paths := make([]string, 0, len(s.removedKeys))
	for key := range s.removedKeys {
		paths = append(paths, key)
	}
	s.mu.Unlock()
	sort.Strings(paths)
	return paths
}

// Result is the snapshot saved by a successful Finish, or nil.
func (s *Session) Result() *Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.result
}

// Finish saves the new snapshot and clears the marker when buildErr is nil,
// no hook failed and the session is not disabled; otherwise it leaves the
// marker in place. Always releases the lock.
func (s *Session) Finish(buildErr error) error {
	defer s.releaseLock()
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

func (s *Session) releaseLock() {
	s.mu.Lock()
	unlock := s.unlock
	s.unlock = nil
	s.mu.Unlock()
	if unlock != nil {
		unlock()
	}
}

// prevEntry returns the previous entry at key, or nil. prev is read-only
// after Open, so no lock is needed.
func (s *Session) prevEntry(key string) *Entry {
	if s.prev == nil {
		return nil
	}
	return s.prev.Entries[key]
}

// fullPath maps a publish-root key to a file system path.
func (s *Session) fullPath(key string) string {
	return filepath.Join(s.publishDir, filepath.FromSlash(key))
}

// skippableLocked returns the previous entry that lets code skip key for a
// file of source src, or nil when the file must be written: the session is
// not incremental, the path was already written this run, or the previous
// entry is missing, of another source or language, or untrusted. The caller
// still compares hashes.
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

// recordLocked stores the outcome of a Check call of l. Once written, a path
// stays written for the rest of the run.
func (s *Session) recordLocked(l *LangSession, key string, src Source, h Hash, srcSize, srcModNS int64, write bool) {
	rec := s.produced[key]
	if rec == nil {
		rec = &outputRecord{}
		s.produced[key] = rec
	}
	if src == SourceStatic {
		rec.staticWrites++
	}
	rec.lang = l.code
	rec.source = src
	rec.coreHash = h
	rec.srcSize = srcSize
	rec.srcModNS = srcModNS
	rec.written = rec.written || write
	rec.failed = false
	rec.scanned = false
	rec.dropped = false
}

// strandedCrossLangLocked finds a path whose last writer this run is not the
// language that owns it (the registered language with the longest output-dir
// prefix containing it). A full build cleans each language's output dir when
// that language builds, so a file another language left there survives only
// if the owner wrote it again; an incremental build would keep it. Such a
// run must not save a snapshot. It returns the smallest such key.
func (s *Session) strandedCrossLangLocked() (key, writer, owner string, found bool) {
	for k, rec := range s.produced {
		o, ok := s.ownerLocked(k)
		if !ok || o == rec.lang || (found && k >= key) {
			continue
		}
		key, writer, owner, found = k, rec.lang, o, true
	}
	return key, writer, owner, found
}

// ownerLocked returns the code of the tracked language whose output dir is
// the longest prefix of key.
func (s *Session) ownerLocked(key string) (string, bool) {
	owner, best := "", -1
	for code, o := range s.langs {
		if !o.valid || len(o.prefix) <= best {
			continue
		}
		if o.prefix == "" || strings.HasPrefix(key, o.prefix+"/") {
			owner, best = code, len(o.prefix)
		}
	}
	return owner, best >= 0
}

// keyOf maps a path relative to the language's output dir to a publish-root
// key; ok is false for paths that escape the output dir or when the output
// dir is outside the publish dir.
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

// relOf maps a publish-root key back to a language-relative path.
func (l *LangSession) relOf(key string) (string, bool) {
	if l.prefix == "" {
		return key, true
	}
	if strings.HasPrefix(key, l.prefix+"/") {
		return key[len(l.prefix)+1:], true
	}
	return "", false
}

func joinKey(prefix, rel string) string {
	if prefix == "" {
		return rel
	}
	return prefix + "/" + rel
}

// CheckCore records relPath as produced and reports whether it must be written.
func (l *LangSession) CheckCore(relPath string, contentHash [32]byte) (write bool) {
	s := l.s
	if s.disabled {
		return true
	}
	key, ok := l.keyOf(relPath)
	if !ok {
		return true
	}
	h := Hash(contentHash)
	s.mu.Lock()
	defer s.mu.Unlock()
	pe := s.skippableLocked(l.code, key, SourceCore)
	write = pe == nil || pe.CoreHash != h
	s.recordLocked(l, key, SourceCore, h, 0, 0, write)
	return write
}

// CheckStatic does the same for a static copy. hash is called only when
// size+mtime do not match the previous build.
func (l *LangSession) CheckStatic(relPath string, srcSize, srcModNS int64, hash func() ([32]byte, error)) (write bool, err error) {
	s := l.s
	if s.disabled {
		return true, nil
	}
	key, ok := l.keyOf(relPath)
	if !ok {
		return true, nil
	}
	if l.skipStaticByStat(key, srcSize, srcModNS) {
		return false, nil
	}
	sum, err := hash()
	if err != nil {
		return true, err
	}
	h := Hash(sum)
	s.mu.Lock()
	defer s.mu.Unlock()
	pe := s.skippableLocked(l.code, key, SourceStatic)
	write = pe == nil || pe.CoreHash != h
	s.recordLocked(l, key, SourceStatic, h, srcSize, srcModNS, write)
	return write, nil
}

// skipStaticByStat records a skip without hashing when the source file's size
// and mtime equal the previous build's. A racy previous mtime is saved as
// unknownModNS and never matches.
func (l *LangSession) skipStaticByStat(key string, srcSize, srcModNS int64) bool {
	s := l.s
	s.mu.Lock()
	defer s.mu.Unlock()
	pe := s.skippableLocked(l.code, key, SourceStatic)
	if pe == nil || pe.SrcSize != srcSize || pe.SrcModNS != srcModNS {
		return false
	}
	s.recordLocked(l, key, SourceStatic, pe.CoreHash, srcSize, srcModNS, false)
	return true
}

// WriteFailed records that the Writer failed to write relPath. The run saves
// no snapshot, and the path is neither an error for ScanAfterHooks (its
// output did not vanish, it was never written) nor part of any snapshot.
func (l *LangSession) WriteFailed(relPath string) {
	s := l.s
	if s.disabled {
		return
	}
	key, ok := l.keyOf(relPath)
	if !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hookFailed = true
	if rec := s.produced[key]; rec != nil && rec.lang == l.code {
		rec.failed = true
	}
}

// Tracked reports whether the language's output dir maps inside the publish
// dir. An untracked language records nothing: every file is written, nothing
// is removed and Delta is always empty.
func (l *LangSession) Tracked() bool { return l.valid }

// Atomic reports whether writes must go through temp file + rename.
func (l *LangSession) Atomic() bool { return l.s.incremental }

// StalePath reports whether a path that blocks a write (a file where a
// directory is needed, or the reverse) is a leftover the Writer may remove.
func (l *LangSession) StalePath(relPath string) bool {
	s := l.s
	if !s.incremental {
		return false
	}
	key, ok := l.keyOf(relPath)
	if !ok {
		return false
	}
	info, err := os.Lstat(s.fullPath(key))
	if err != nil {
		return false
	}
	switch {
	case info.Mode().IsRegular():
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.staleEntryLocked(l.code, key)
	case info.IsDir():
		return l.staleDir(key)
	}
	return false
}

// staleEntryLocked reports whether key is a previous core or static entry of
// code that nothing produced or derived this run.
func (s *Session) staleEntryLocked(code, key string) bool {
	pe := s.prevEntry(key)
	if pe == nil || pe.Lang != code || (pe.Source != SourceCore && pe.Source != SourceStatic) {
		return false
	}
	return s.produced[key] == nil && s.derived[key] == nil
}

// MarkUnsettled flags language-relative paths whose saved entries must be
// rewritten next time. Unknown paths are ignored.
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

// Present is the asset gate: it reports whether relPath was produced this run
// by this or an earlier language, or derived thereof. Outside incremental
// mode it checks the file system.
func (l *LangSession) Present(relPath string) bool {
	s := l.s
	key, ok := l.keyOf(relPath)
	if !s.incremental || !ok {
		return isRegularFile(filepath.Join(l.dir, filepath.FromSlash(relPath)))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if rec := s.produced[key]; rec != nil && !rec.dropped {
		return true
	}
	return s.derived[key] != nil
}

func isDir(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}

func isRegularFile(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.Mode().IsRegular()
}
