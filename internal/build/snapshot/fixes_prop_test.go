package snapshot

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/iannil/huan/internal/testprop"
)

// Property for fix commits: 72d31b0, 18aa984, cccf3e2, b4e63d8, d2faa29, bf5fda8.
func TestProp_SnapshotRoundTripAndFullModeIgnoresPrev(t *testing.T) {
	testprop.Check(t, 40, func(t *testing.T, g *testprop.Gen) {
		dir := filepath.Join(t.TempDir(), "snap")
		nEntries := g.IntRange(1, 20)
		entries := make(map[string]*Entry, nEntries)
		for i := 0; i < nEntries; i++ {
			seg1 := g.ASCIIIdent(2, 6)
			seg2 := g.Slug(2, 8)
			p := fmt.Sprintf("%s/%s-%d/index.html", seg1, seg2, i)
			src := testprop.Pick(g, []Source{SourceCore, SourceStatic, SourceDerived})
			entries[p] = &Entry{
				Path:      p,
				Lang:      testprop.Pick(g, []string{"", "zh-cn", "en"}),
				Source:    src,
				CoreHash:  sha256.Sum256(g.Bytes(4, 32)),
				FinalHash: sha256.Sum256(g.Bytes(4, 32)),
				Size:      g.Int64Range(0, 1<<20),
				ModNS:     g.Int64Range(1, 1<<60),
				Unsettled: g.Bool(),
			}
		}
		want := &Snapshot{
			Header: Header{
				Format:     FormatVersion,
				Executable: g.ASCIIIdent(8, 16),
				ConfigHash: sha256.Sum256(g.Bytes(4, 16)),
			},
			Entries: entries,
		}
		if err := want.Save(dir); err != nil {
			t.Fatalf("Save: %v", err)
		}
		got, err := Load(dir)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if !reflect.DeepEqual(want, got) {
			t.Fatalf("round-trip mismatch")
		}

		// Fix 72d31b0: In full mode (--full / ForceFull), prev snapshot is ignored
		// completely — every produced file must be written (CheckCore returns true).
		pub := filepath.Join(t.TempDir(), "pub")
		if err := os.MkdirAll(pub, 0o755); err != nil {
			t.Fatal(err)
		}
		sess := Open(SessionOptions{
			Dir:        dir,
			PublishDir: pub,
			Header:     want.Header,
			Blockers:   Blockers{ForceFull: true},
			Workers:    2,
		})
		if sess.Incremental() {
			t.Fatalf("ForceFull must never enter incremental mode")
		}
		ls := sess.Lang("", pub)
		for p, e := range entries {
			if e.Source == SourceCore {
				if !ls.CheckCore(p, e.CoreHash) {
					t.Fatalf("full mode skipped write for %s despite ForceFull", p)
				}
				writeOut(t, pub, p, "fresh")
			}
		}
		_ = ls.ScanAfterHooks()
		if err := sess.Finish(nil); err != nil {
			t.Fatalf("Finish full: %v", err)
		}
	})
}

// Property for fix commits: 18aa984 (foreign output falls back to full & empty dirs pruned).
func TestProp_ForeignOutputForcesFullAndPrunesEmptyDirs(t *testing.T) {
	testprop.Check(t, 25, func(t *testing.T, g *testprop.Gen) {
		env := newSessionEnv(t)
		s1 := env.open(t, Blockers{})
		l1 := s1.Lang("", env.pub)
		depth := g.IntRange(1, 3)
		parts := make([]string, depth)
		for i := range parts {
			parts[i] = g.ASCIIIdent(3, 6)
		}
		nested := strings.Join(parts, "/") + "/page.html"
		emitCore(t, l1, env.pub, nested, "v1-"+g.Word(4, 12))
		emitCore(t, l1, env.pub, "keep.html", "keep")
		_, _ = l1.RemoveStale()
		_ = l1.ScanAfterHooks()
		if err := s1.Finish(nil); err != nil {
			t.Fatal(err)
		}

		if g.Bool() {
			// Inject an unowned symlink (foreign output) -> must fall back to full (18aa984).
			sym := filepath.Join(env.pub, "foreign-"+g.ASCIIIdent(3, 6))
			if err := os.Symlink("/nonexistent", sym); err != nil {
				t.Fatal(err)
			}
			s2 := env.open(t, Blockers{})
			defer func() { _ = s2.Finish(fmt.Errorf("abort")) }()
			if s2.Incremental() {
				t.Fatalf("foreign symlink must force full build")
			}
		} else {
			// Incremental build dropping nested file must prune now-empty parent dirs (18aa984).
			s2 := env.open(t, Blockers{})
			if !s2.Incremental() {
				t.Fatalf("expected incremental mode, reason=%q", s2.Reason())
			}
			l2 := s2.Lang("", env.pub)
			emitCore(t, l2, env.pub, "keep.html", "keep")
			if _, err := l2.RemoveStale(); err != nil {
				t.Fatal(err)
			}
			_ = l2.ScanAfterHooks()
			if err := s2.Finish(nil); err != nil {
				t.Fatal(err)
			}
			topDir := filepath.Join(env.pub, parts[0])
			if _, err := os.Stat(topDir); !os.IsNotExist(err) {
				t.Fatalf("empty dir %s should have been pruned, stat err=%v", topDir, err)
			}
		}
	})
}

// Property for fix commits: cccf3e2, b4e63d8, d2faa29 (failed writes are never vanished
// and prevent snapshot save; racy mtimes saved unknown; APFS case alias keeps file).
func TestProp_FailedWriteAndRacyMtimeAndCaseAliasSafety(t *testing.T) {
	testprop.Check(t, 20, func(t *testing.T, g *testprop.Gen) {
		env := newSessionEnv(t)

		// 1. Failed write must NOT trigger "vanished" error and MUST refuse snapshot save (b4e63d8, d2faa29).
		s1 := env.open(t, Blockers{})
		l1 := s1.Lang("", env.pub)
		rel := g.ASCIIIdent(3, 8) + "/index.html"
		_ = l1.CheckCore(rel, hashOf("body"))
		l1.WriteFailed(rel)
		if err := l1.ScanAfterHooks(); err != nil {
			t.Fatalf("failed write must not fail ScanAfterHooks as vanished: %v", err)
		}
		if err := s1.Finish(nil); err != nil {
			t.Fatalf("Finish after WriteFailed: %v", err)
		}
		if _, err := Load(env.dir); !os.IsNotExist(err) {
			t.Fatalf("snapshot must NOT be saved after WriteFailed")
		}

		// 2. Freshly written file has racy mtime (<2s from build start) -> saved as unknownModNS (cccf3e2).
		env2 := newSessionEnv(t)
		s2 := env2.open(t, Blockers{})
		l2 := s2.Lang("", env2.pub)
		name := g.ASCIIIdent(3, 7) + ".html"
		emitCore(t, l2, env2.pub, name, "content-"+g.Word(3, 10))
		if err := l2.ScanAfterHooks(); err != nil {
			t.Fatal(err)
		}
		if err := s2.Finish(nil); err != nil {
			t.Fatal(err)
		}
		snap, err := Load(env2.dir)
		if err != nil {
			t.Fatal(err)
		}
		if got := snap.Entries[name].ModNS; got != unknownModNS {
			t.Fatalf("racy mtime for %s should be unknownModNS (%d), got %d (now=%d)", name, unknownModNS, got, time.Now().UnixNano())
		}

		// 3. On macOS APFS, renaming a file by case only must keep file on disk & invalidate snapshot (cccf3e2, b4e63d8).
		if runtime.GOOS == "darwin" {
			env3 := newSessionEnv(t)
			base := "case" + g.ASCIIIdent(3, 6)
			upper := strings.ToUpper(base[:1]) + base[1:] + ".txt"
			lower := base + ".txt"
			sa := env3.open(t, Blockers{})
			la := sa.Lang("", env3.pub)
			emitCore(t, la, env3.pub, upper, "v1")
			for i := 0; i < 6; i++ {
				emitCore(t, la, env3.pub, fmt.Sprintf("f%d.txt", i), "ok")
			}
			_ = la.ScanAfterHooks()
			if err := sa.Finish(nil); err != nil {
				t.Fatal(err)
			}

			sb := env3.open(t, Blockers{})
			lb := sb.Lang("", env3.pub)
			emitCore(t, lb, env3.pub, lower, "v2")
			for i := 0; i < 6; i++ {
				emitCore(t, lb, env3.pub, fmt.Sprintf("f%d.txt", i), "ok")
			}
			if _, err := lb.RemoveStale(); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(filepath.Join(env3.pub, lower))
			if err != nil || string(data) != "v2" {
				t.Fatalf("case-alias stale removal destroyed new content: err=%v data=%q", err, string(data))
			}
			_ = lb.ScanAfterHooks()
			_ = sb.Finish(nil)
		}
	})
}
