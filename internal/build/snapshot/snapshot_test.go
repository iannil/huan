package snapshot

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func sampleSnapshot() *Snapshot {
	return &Snapshot{
		Header: Header{
			Format:     FormatVersion,
			Executable: "abc123",
			Plugins:    []PluginID{{Name: "a", Hash: "builtin"}, {Name: "b", Hash: "deadbeef"}},
			ConfigHash: Hash{1, 2, 3},
			Params:     Params{IncludeDrafts: true, BaseURLOverride: "http://x/", MinifyOverride: "true"},
		},
		Entries: map[string]*Entry{
			"posts/法不净空/index.html": {
				Path: "posts/法不净空/index.html", Lang: "zh", Source: SourceCore,
				CoreHash: Hash{4}, FinalHash: Hash{5}, Size: 10, ModNS: 99, Unsettled: true,
				Ext: map[string][]byte{"k": {1}},
			},
			"img/a.png": {
				Path: "img/a.png", Source: SourceStatic,
				CoreHash: Hash{6}, SrcSize: 7, SrcModNS: 8, FinalHash: Hash{6}, Size: 7, ModNS: 8,
			},
			"sitemap.xml": {
				Path: "sitemap.xml", Source: SourceDerived, FinalHash: Hash{9}, Size: 3, ModNS: 4,
			},
		},
	}
}

func TestSaveLoadRoundTrip(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "snap")
	want := sampleSnapshot()
	if err := want.Save(dir); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !reflect.DeepEqual(want, got) {
		t.Fatalf("round trip mismatch:\nwant %+v\ngot  %+v", want, got)
	}
}

func TestLoadMissingReturnsNotExist(t *testing.T) {
	_, err := Load(filepath.Join(t.TempDir(), "nothing"))
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("want ErrNotExist, got %v", err)
	}
}

func TestLoadCorruptReturnsError(t *testing.T) {
	dir := t.TempDir()
	junk := make([]byte, 256)
	for i := range junk {
		junk[i] = byte(i*37 + 11)
	}
	if err := os.WriteFile(filepath.Join(dir, snapshotFileName), junk, 0o644); err != nil {
		t.Fatal(err)
	}
	snap, err := Load(dir)
	if err == nil || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("want non-ErrNotExist error, got %v", err)
	}
	if snap != nil {
		t.Fatalf("want nil snapshot, got %+v", snap)
	}
}

func TestSaveIsAtomic(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "snap")
	old := sampleSnapshot()
	if err := old.Save(dir); err != nil {
		t.Fatalf("Save: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("leftover temp file %s", e.Name())
		}
	}

	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("read-only directory check needs a non-root unix user")
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(dir, 0o755) }()
	replacement := &Snapshot{Entries: map[string]*Entry{"x": {Path: "x", Source: SourceCore}}}
	if err := replacement.Save(dir); err == nil {
		t.Fatal("Save into read-only dir should fail")
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := Load(dir)
	if err != nil {
		t.Fatalf("Load after failed save: %v", err)
	}
	if !reflect.DeepEqual(old, got) {
		t.Fatal("old snapshot changed after failed save")
	}
}

func TestDirIsUnderProjectRoot(t *testing.T) {
	want := filepath.Join("/p/site", ".huan", "snapshots", "docs")
	if got := Dir("/p/site", "/p/site/docs"); got != want {
		t.Fatalf("Dir = %q, want %q", got, want)
	}
	if got := Dir("/p/site", "/p/site/public/site"); filepath.Base(got) != "public_site" {
		t.Fatalf("nested Dir = %q", got)
	}
	prefix := filepath.Join("/p/site", ".huan", "snapshots") + string(filepath.Separator)
	got := Dir("/p/site", "/elsewhere/out")
	if !strings.HasPrefix(got, prefix) {
		t.Fatalf("Dir = %q, want prefix %q", got, prefix)
	}
	name := strings.TrimPrefix(got, prefix)
	if !strings.HasPrefix(name, "ext_") || strings.ContainsAny(name, `/\`) {
		t.Fatalf("unsafe external name %q", name)
	}
}

func TestInProgressMarker(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "snap")
	if InProgress(dir) {
		t.Fatal("marker should be absent initially")
	}
	if err := MarkInProgress(dir); err != nil {
		t.Fatal(err)
	}
	if !InProgress(dir) {
		t.Fatal("marker should be present")
	}
	if err := ClearInProgress(dir); err != nil {
		t.Fatal(err)
	}
	if InProgress(dir) {
		t.Fatal("marker should be cleared")
	}
}

func TestLockExcludesSecondHolder(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("locking only supported on linux and darwin")
	}
	dir := filepath.Join(t.TempDir(), "snap")
	unlock, ok, err := Lock(dir)
	if err != nil || !ok {
		t.Fatalf("first Lock: ok=%v err=%v", ok, err)
	}
	_, ok2, err := Lock(dir)
	if err != nil || ok2 {
		t.Fatalf("second Lock: ok=%v err=%v, want ok=false", ok2, err)
	}
	unlock()
	unlock3, ok3, err := Lock(dir)
	if err != nil || !ok3 {
		t.Fatalf("third Lock: ok=%v err=%v", ok3, err)
	}
	unlock3()
}

func BenchmarkSaveLoad9000(b *testing.B) {
	s := &Snapshot{Header: Header{Format: FormatVersion}, Entries: make(map[string]*Entry, 9000)}
	for i := 0; i < 9000; i++ {
		p := fmt.Sprintf("posts/%d/index.html", i)
		s.Entries[p] = &Entry{Path: p, Source: SourceCore, CoreHash: Hash{byte(i)}, FinalHash: Hash{byte(i >> 8), 1}, Size: int64(i), ModNS: int64(i) * 1000}
	}
	dir := b.TempDir()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := s.Save(dir); err != nil {
			b.Fatal(err)
		}
		if _, err := Load(dir); err != nil {
			b.Fatal(err)
		}
	}
}
