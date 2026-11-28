package snapshot

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// oldTime is a modification time no freshly written test file can have.
var oldTime = time.Unix(1_000_000_000, 0)

func diskPath(root, rel string) string {
	return filepath.Join(root, filepath.FromSlash(rel))
}

func writeOut(t *testing.T, root, rel, content string) {
	t.Helper()
	full := diskPath(root, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// entryFor builds an entry that matches the file currently at rel.
func entryFor(t *testing.T, root, rel string, src Source) *Entry {
	t.Helper()
	full := diskPath(root, rel)
	data, err := os.ReadFile(full)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(full)
	if err != nil {
		t.Fatal(err)
	}
	return &Entry{
		Path:      rel,
		Source:    src,
		FinalHash: sha256.Sum256(data),
		Size:      info.Size(),
		ModNS:     info.ModTime().UnixNano(),
	}
}

// pageRel is the path of the i-th fixture page.
func pageRel(i int) string {
	return fmt.Sprintf("posts/p%d/index.html", i)
}

// diskFixture writes n pages and returns the publish dir with a snapshot
// that matches it exactly.
func diskFixture(t *testing.T, n int) (string, *Snapshot) {
	t.Helper()
	root := t.TempDir()
	snap := &Snapshot{Entries: map[string]*Entry{}}
	for i := 0; i < n; i++ {
		rel := pageRel(i)
		writeOut(t, root, rel, fmt.Sprintf("page %d", i))
		snap.Entries[rel] = entryFor(t, root, rel, SourceCore)
	}
	return root, snap
}

// rewriteSameSize replaces the content of rel with different bytes of the
// same length and a different mtime, so only hashing can detect the change.
func rewriteSameSize(t *testing.T, root, rel string) {
	t.Helper()
	full := diskPath(root, rel)
	data, err := os.ReadFile(full)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, bytes.Repeat([]byte("x"), len(data)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(full, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
}

func verify(t *testing.T, root string, snap *Snapshot) (DiskReport, Reason) {
	t.Helper()
	report, reason, err := VerifyDisk(root, snap, 4)
	if err != nil {
		t.Fatalf("VerifyDisk: %v", err)
	}
	return report, reason
}

func assertExists(t *testing.T, full string) {
	t.Helper()
	if _, err := os.Lstat(full); err != nil {
		t.Fatalf("%s should exist: %v", full, err)
	}
}

func assertGone(t *testing.T, full string) {
	t.Helper()
	if _, err := os.Lstat(full); !os.IsNotExist(err) {
		t.Fatalf("%s should be gone, got err %v", full, err)
	}
}

func TestVerifyDiskAllTrusted(t *testing.T) {
	root, snap := diskFixture(t, 10)
	report, reason := verify(t, root, snap)
	if reason != "" {
		t.Fatalf("reason = %q, want empty", reason)
	}
	if len(report.Untrusted) != 0 {
		t.Fatalf("Untrusted = %v, want empty", report.Untrusted)
	}
	if report.Rehashed != 0 {
		t.Fatalf("Rehashed = %d, want 0", report.Rehashed)
	}
	if len(report.RemovedExtra) != 0 {
		t.Fatalf("RemovedExtra = %v, want empty", report.RemovedExtra)
	}
}

func TestVerifyDiskMtimeOnlyChange(t *testing.T) {
	root, snap := diskFixture(t, 10)
	rel := pageRel(3)
	full := diskPath(root, rel)
	oldModNS := snap.Entries[rel].ModNS
	if err := os.Chtimes(full, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(full)
	if err != nil {
		t.Fatal(err)
	}

	report, reason := verify(t, root, snap)
	if reason != "" {
		t.Fatalf("reason = %q, want empty", reason)
	}
	if len(report.Untrusted) != 0 {
		t.Fatalf("Untrusted = %v, want empty", report.Untrusted)
	}
	if report.Rehashed != 1 {
		t.Fatalf("Rehashed = %d, want 1", report.Rehashed)
	}
	got := snap.Entries[rel].ModNS
	if got != info.ModTime().UnixNano() || got == oldModNS {
		t.Fatalf("ModNS = %d, want refreshed %d (was %d)", got, info.ModTime().UnixNano(), oldModNS)
	}
}

func TestVerifyDiskEditedFileUntrusted(t *testing.T) {
	root, snap := diskFixture(t, 10)
	rel := pageRel(5)
	before := *snap.Entries[rel]
	rewriteSameSize(t, root, rel)

	report, _ := verify(t, root, snap)
	if !report.Untrusted[rel] {
		t.Fatalf("%s not untrusted: %v", rel, report.Untrusted)
	}
	if len(report.Untrusted) != 1 {
		t.Fatalf("Untrusted = %v, want only %s", report.Untrusted, rel)
	}
	if report.Rehashed != 0 {
		t.Fatalf("Rehashed = %d, want 0", report.Rehashed)
	}
	if after := *snap.Entries[rel]; after.ModNS != before.ModNS || after.Size != before.Size {
		t.Fatalf("untrusted entry stat data changed: before %+v after %+v", before, after)
	}
}

func TestVerifyDiskMissingFileUntrusted(t *testing.T) {
	root, snap := diskFixture(t, 10)
	rel := pageRel(7)
	if err := os.Remove(diskPath(root, rel)); err != nil {
		t.Fatal(err)
	}
	report, reason := verify(t, root, snap)
	if reason != "" {
		t.Fatalf("reason = %q, want empty", reason)
	}
	if !report.Untrusted[rel] || len(report.Untrusted) != 1 {
		t.Fatalf("Untrusted = %v, want only %s", report.Untrusted, rel)
	}
}

func TestVerifyDiskRemovesExtraFile(t *testing.T) {
	root, snap := diskFixture(t, 10)
	writeOut(t, root, "stray.txt", "stray")
	writeOut(t, root, "junk/deep/x.txt", "junk")

	report, reason := verify(t, root, snap)
	if reason != "" {
		t.Fatalf("reason = %q, want empty", reason)
	}
	want := []string{"junk/deep/x.txt", "stray.txt"}
	if !reflect.DeepEqual(report.RemovedExtra, want) {
		t.Fatalf("RemovedExtra = %v, want %v", report.RemovedExtra, want)
	}
	assertGone(t, diskPath(root, "stray.txt"))
	assertGone(t, diskPath(root, "junk"))
	assertExists(t, root)
	for i := 0; i < 10; i++ {
		assertExists(t, diskPath(root, pageRel(i)))
	}
	if len(report.Untrusted) != 0 {
		t.Fatalf("Untrusted = %v, want empty", report.Untrusted)
	}
}

func TestVerifyDiskUnsettledIsUntrusted(t *testing.T) {
	root, snap := diskFixture(t, 10)
	// Three unsettled entries would exceed the threshold if they counted.
	for i := 0; i < 3; i++ {
		snap.Entries[pageRel(i)].Unsettled = true
	}
	report, reason := verify(t, root, snap)
	for i := 0; i < 3; i++ {
		if !report.Untrusted[pageRel(i)] {
			t.Fatalf("unsettled %s not untrusted: %v", pageRel(i), report.Untrusted)
		}
	}
	if len(report.Untrusted) != 3 {
		t.Fatalf("Untrusted = %v, want 3 entries", report.Untrusted)
	}
	if reason != "" {
		t.Fatalf("reason = %q, want empty (unsettled entries do not count)", reason)
	}
}

func TestVerifyDiskDerivedUntrustedForcesFull(t *testing.T) {
	root, snap := diskFixture(t, 10)
	writeOut(t, root, "sitemap.xml", "<urlset/>")
	snap.Entries["sitemap.xml"] = entryFor(t, root, "sitemap.xml", SourceDerived)
	writeOut(t, root, "stray.txt", "stray")
	rewriteSameSize(t, root, "sitemap.xml")

	report, reason := verify(t, root, snap)
	if reason != ReasonDerivedUntrusted {
		t.Fatalf("reason = %q, want %q", reason, ReasonDerivedUntrusted)
	}
	if !report.Untrusted["sitemap.xml"] {
		t.Fatalf("sitemap.xml not untrusted: %v", report.Untrusted)
	}
	if len(report.RemovedExtra) != 0 {
		t.Fatalf("RemovedExtra = %v, want nothing deleted before a full build", report.RemovedExtra)
	}
	assertExists(t, diskPath(root, "stray.txt"))
}

func TestVerifyDiskThreshold(t *testing.T) {
	cases := []struct {
		edited int
		want   Reason
	}{
		{edited: 3, want: ReasonTooManyUntrusted},
		{edited: 2, want: ""},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("edited_%d", tc.edited), func(t *testing.T) {
			root, snap := diskFixture(t, 10)
			for i := 0; i < tc.edited; i++ {
				rewriteSameSize(t, root, pageRel(i))
			}
			report, reason := verify(t, root, snap)
			if reason != tc.want {
				t.Fatalf("reason = %q, want %q", reason, tc.want)
			}
			if len(report.Untrusted) != tc.edited {
				t.Fatalf("Untrusted = %v, want %d entries", report.Untrusted, tc.edited)
			}
		})
	}
}

func TestVerifyDiskNoDeletionOnFullFallback(t *testing.T) {
	root, snap := diskFixture(t, 10)
	for i := 0; i < 3; i++ {
		rewriteSameSize(t, root, pageRel(i))
	}
	writeOut(t, root, "stray.txt", "stray")

	report, reason := verify(t, root, snap)
	if reason != ReasonTooManyUntrusted {
		t.Fatalf("reason = %q, want %q", reason, ReasonTooManyUntrusted)
	}
	if len(report.RemovedExtra) != 0 {
		t.Fatalf("RemovedExtra = %v, want empty", report.RemovedExtra)
	}
	assertExists(t, diskPath(root, "stray.txt"))
}

func TestVerifyDiskUnicodeNormalization(t *testing.T) {
	const (
		// nfc spells é as one precomposed code point.
		nfc = "posts/\u00e9/index.html"
		// nfd spells é as e plus a combining acute accent.
		nfd = "posts/e\u0301/index.html"
	)
	root, snap := diskFixture(t, 9)
	writeOut(t, root, nfd, "accent page")
	if _, err := os.Stat(diskPath(root, nfc)); err != nil {
		t.Skip("file system keeps NFC and NFD names distinct; there is no alias to protect")
	}
	snap.Entries[nfc] = entryFor(t, root, nfc, SourceCore)

	report, reason := verify(t, root, snap)
	if reason != "" {
		t.Fatalf("reason = %q, want empty so the deletion phase runs", reason)
	}
	if len(report.RemovedExtra) != 0 {
		t.Fatalf("RemovedExtra = %v, want empty", report.RemovedExtra)
	}
	assertExists(t, diskPath(root, nfd))
}

func TestVerifyDiskSkipsSymlinksAndDirs(t *testing.T) {
	root, snap := diskFixture(t, 10)
	outside := t.TempDir()
	target := filepath.Join(outside, "target.txt")
	if err := os.WriteFile(target, []byte("target"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, diskPath(root, "link.txt")); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}
	if err := os.Symlink(outside, diskPath(root, "linkdir")); err != nil {
		t.Fatal(err)
	}
	// keep/ holds a stray file next to a symlink; neither may be deleted
	// because the unowned symlinks force a full build.
	writeOut(t, root, "keep/stray.txt", "stray")
	if err := os.Symlink(target, diskPath(root, "keep/link.txt")); err != nil {
		t.Fatal(err)
	}
	// An entry whose path is now a symlink to matching content.
	if err := os.Symlink(target, diskPath(root, "aliased.html")); err != nil {
		t.Fatal(err)
	}
	snap.Entries["aliased.html"] = &Entry{
		Path: "aliased.html", Source: SourceCore,
		FinalHash: sha256.Sum256([]byte("target")), Size: int64(len("target")),
	}
	// An entry whose path is now a directory.
	if err := os.Mkdir(diskPath(root, "somedir"), 0o755); err != nil {
		t.Fatal(err)
	}
	snap.Entries["somedir"] = &Entry{Path: "somedir", Source: SourceCore}

	report, reason := verify(t, root, snap)
	if reason != ReasonForeignOutput {
		t.Fatalf("reason = %q, want %q (unowned symlinks)", reason, ReasonForeignOutput)
	}
	// Entries whose path is a symlink or a directory are untrusted, not foreign.
	if !report.Untrusted["aliased.html"] || !report.Untrusted["somedir"] || len(report.Untrusted) != 2 {
		t.Fatalf("Untrusted = %v, want aliased.html and somedir", report.Untrusted)
	}
	if len(report.RemovedExtra) != 0 {
		t.Fatalf("RemovedExtra = %v, want nothing deleted before a full build", report.RemovedExtra)
	}
	assertExists(t, diskPath(root, "keep/stray.txt"))
	assertExists(t, diskPath(root, "link.txt"))
	assertExists(t, diskPath(root, "linkdir"))
	assertExists(t, diskPath(root, "keep/link.txt"))
	assertExists(t, diskPath(root, "aliased.html"))
	assertExists(t, diskPath(root, "somedir"))
	assertExists(t, target)
	if report.Rehashed != 0 {
		t.Fatalf("Rehashed = %d, want 0", report.Rehashed)
	}
}

func TestVerifyDiskUnownedSymlinkForcesFull(t *testing.T) {
	root, snap := diskFixture(t, 10)
	outside := t.TempDir()
	target := filepath.Join(outside, "target.txt")
	if err := os.WriteFile(target, []byte("target"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, diskPath(root, "link.txt")); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}
	writeOut(t, root, "stray.txt", "stray")
	if err := os.Mkdir(diskPath(root, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}

	report, reason := verify(t, root, snap)
	if reason != ReasonForeignOutput {
		t.Fatalf("reason = %q, want %q", reason, ReasonForeignOutput)
	}
	if len(report.RemovedExtra) != 0 {
		t.Fatalf("RemovedExtra = %v, want empty", report.RemovedExtra)
	}
	if len(report.Untrusted) != 0 {
		t.Fatalf("Untrusted = %v, want empty", report.Untrusted)
	}
	assertExists(t, diskPath(root, "link.txt"))
	assertExists(t, target)
	assertExists(t, diskPath(root, "stray.txt"))
	assertExists(t, diskPath(root, "empty"))
}

func TestVerifyDiskPrunesPreexistingEmptyDirs(t *testing.T) {
	root, snap := diskFixture(t, 10)
	if err := os.MkdirAll(diskPath(root, "a/b/c"), 0o755); err != nil {
		t.Fatal(err)
	}

	report, reason := verify(t, root, snap)
	if reason != "" {
		t.Fatalf("reason = %q, want empty", reason)
	}
	if len(report.RemovedExtra) != 0 {
		t.Fatalf("RemovedExtra = %v, want empty (directories are not extra files)", report.RemovedExtra)
	}
	assertGone(t, diskPath(root, "a"))
	assertExists(t, root)
	for i := 0; i < 10; i++ {
		assertExists(t, diskPath(root, pageRel(i)))
	}
}

func TestVerifyDiskMissingPublishDir(t *testing.T) {
	_, snap := diskFixture(t, 1)
	missing := filepath.Join(t.TempDir(), "nope")
	if _, _, err := VerifyDisk(missing, snap, 0); err == nil {
		t.Fatal("want error for missing publish dir")
	}
}
