package snapshot

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func writeOut(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func assertStrings(t *testing.T, name string, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s = %v, want %v", name, got, want)
	}
}

// compareFixture writes files (slash-separated path -> content) below a new
// temporary directory and returns it.
func compareFixture(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for rel, content := range files {
		writeOut(t, root, rel, content)
	}
	return root
}

// mustCompare runs CompareTrees and fails the test on error.
func mustCompare(t *testing.T, a, b string, presenceOnly map[string]bool) TreeDiff {
	t.Helper()
	d, err := CompareTrees(a, b, presenceOnly)
	if err != nil {
		t.Fatalf("CompareTrees: %v", err)
	}
	return d
}

func TestCompareTreesIdentical(t *testing.T) {
	files := map[string]string{
		"index.html":             "<html>home</html>",
		"posts/alpha/index.html": "<html>alpha</html>",
		"css/site.css":           "body{}",
	}
	a, b := compareFixture(t, files), compareFixture(t, files)
	d := mustCompare(t, a, b, nil)
	if !d.Empty() {
		t.Fatalf("identical trees differ: %+v", d)
	}
	if d.Compared != 3 || len(d.Exempt) != 0 {
		t.Fatalf("Compared=%d Exempt=%q, want 3 and none", d.Compared, d.Exempt)
	}
}

func TestCompareTreesDetectsEachKind(t *testing.T) {
	a := compareFixture(t, map[string]string{
		"index.html":       "<html>home</html>",
		"posts/extra.html": "only in a",
		"same.txt":         "same",
		"size.txt":         "short",
	})
	b := compareFixture(t, map[string]string{
		"index.html":         "<html>HOME</html>",
		"posts/missing.html": "only in b",
		"same.txt":           "same",
		"size.txt":           "much longer",
	})
	d := mustCompare(t, a, b, nil)
	if d.Empty() {
		t.Fatal("differing trees reported equal")
	}
	assertStrings(t, "OnlyInA", d.OnlyInA, []string{"posts/extra.html"})
	assertStrings(t, "OnlyInB", d.OnlyInB, []string{"posts/missing.html"})
	assertStrings(t, "Different", d.Different, []string{"index.html", "size.txt"})
	if d.Compared != 3 {
		t.Fatalf("Compared = %d, want 3", d.Compared)
	}
}

func TestCompareTreesLargeFilesDifferAfterFirstChunk(t *testing.T) {
	big := strings.Repeat("x", 3*compareChunk+17)
	changed := big[:len(big)-1] + "y"
	a := compareFixture(t, map[string]string{"same.bin": big, "tail.bin": big})
	b := compareFixture(t, map[string]string{"same.bin": big, "tail.bin": changed})
	d := mustCompare(t, a, b, nil)
	assertStrings(t, "Different", d.Different, []string{"tail.bin"})
	if len(d.OnlyInA) != 0 || len(d.OnlyInB) != 0 {
		t.Fatalf("unexpected one-sided paths: %+v", d)
	}
}

func TestCompareTreesPresenceOnly(t *testing.T) {
	a := compareFixture(t, map[string]string{
		"sitemap.xml": "<lastmod>1</lastmod>",
		"gone-b.txt":  "a only",
		"page.html":   "same",
	})
	b := compareFixture(t, map[string]string{
		"sitemap.xml": "<lastmod>2</lastmod>",
		"gone-a.txt":  "b only",
		"page.html":   "same",
	})
	presenceOnly := map[string]bool{"sitemap.xml": true, "gone-a.txt": true, "gone-b.txt": true}
	d := mustCompare(t, a, b, presenceOnly)
	assertStrings(t, "Exempt", d.Exempt, []string{"sitemap.xml"})
	assertStrings(t, "OnlyInA", d.OnlyInA, []string{"gone-b.txt"})
	assertStrings(t, "OnlyInB", d.OnlyInB, []string{"gone-a.txt"})
	assertStrings(t, "Different", d.Different, nil)
	if d.Compared != 1 {
		t.Fatalf("Compared = %d, want 1 (exempt paths are not compared)", d.Compared)
	}
}

func TestCompareTreesIgnoresEmptyDirs(t *testing.T) {
	files := map[string]string{"index.html": "home"}
	a, b := compareFixture(t, files), compareFixture(t, files)
	if err := os.MkdirAll(filepath.Join(a, "empty", "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(b, "other-empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	if d := mustCompare(t, a, b, nil); !d.Empty() {
		t.Fatalf("empty directories reported as differences: %+v", d)
	}
}

func TestCompareTreesFileVsDirIsDifferent(t *testing.T) {
	a := compareFixture(t, map[string]string{"feed": "a file"})
	b := compareFixture(t, map[string]string{"feed/index.xml": "a dir"})
	d := mustCompare(t, a, b, map[string]bool{"feed": true})
	assertStrings(t, "Different", d.Different, []string{"feed"})
	assertStrings(t, "OnlyInB", d.OnlyInB, []string{"feed/index.xml"})
	assertStrings(t, "Exempt", d.Exempt, nil)
}

func TestCompareTreesSymlinkTargets(t *testing.T) {
	a := compareFixture(t, map[string]string{"real.txt": "x"})
	b := compareFixture(t, map[string]string{"real.txt": "x"})
	links := []struct{ root, name, target string }{
		{a, "same", "real.txt"},
		{b, "same", "real.txt"},
		{a, "moved", "real.txt"},
		{b, "moved", "elsewhere.txt"},
		{a, "kind", "real.txt"},
	}
	for _, l := range links {
		if err := os.Symlink(l.target, filepath.Join(l.root, l.name)); err != nil {
			t.Skipf("symlinks unsupported: %v", err)
		}
	}
	writeOut(t, b, "kind", "x")
	d := mustCompare(t, a, b, nil)
	assertStrings(t, "Different", d.Different, []string{"kind", "moved"})
	if len(d.OnlyInA) != 0 || len(d.OnlyInB) != 0 {
		t.Fatalf("unexpected one-sided paths: %+v", d)
	}
}

func TestCompareTreesMissingRootIsError(t *testing.T) {
	root := t.TempDir()
	missing := filepath.Join(root, "missing")
	if _, err := CompareTrees(missing, root, nil); err == nil {
		t.Fatal("missing first root: no error")
	}
	if _, err := CompareTrees(root, missing, nil); err == nil {
		t.Fatal("missing second root: no error")
	}
	file := filepath.Join(root, "file.txt")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := CompareTrees(file, root, nil); err == nil {
		t.Fatal("file as root: no error")
	}
}
