package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iannil/huan/internal/build/snapshot"
)

// verifyTestEnv prepares the build environment of site the way runBuild does
// for a plain `build` (no flags).
func verifyTestEnv(t *testing.T, site string) *siteBuildEnv {
	t.Helper()
	env, err := prepareSiteBuild(newBuildCmd(), nil, site)
	if err != nil {
		t.Fatalf("prepare build: %v", err)
	}
	return env
}

// isolateTempDir points os.TempDir at a new empty directory and returns it,
// so a test can check that verify leaves nothing behind.
func isolateTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	return dir
}

func assertDirEmpty(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("%s not empty after verify: %q", dir, names)
	}
}

// writeKnownInstability writes a known-instability JSON file and returns its path.
func writeKnownInstability(t *testing.T, content string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "known.json")
	if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return file
}

func TestVerifyPassesOnCleanIncremental(t *testing.T) {
	snapshotTestEnv(t)
	site := writeSnapshotSite(t, "")
	runSnapshotBuild(t, site)
	out := runSnapshotBuild(t, site)
	assertSnapshotSummary(t, out, "mode=incremental")

	tmp := isolateTempDir(t)
	env := verifyTestEnv(t, site)
	var report bytes.Buffer
	if err := verifyAgainstFull(env.outputDir, cleanBuildFunc(env), nil, siteSnapshotDir(site), &report); err != nil {
		t.Fatalf("verify: %v\n%s", err, report.String())
	}
	if !strings.HasPrefix(report.String(), "Verify: OK (") {
		t.Fatalf("output %q, want Verify: OK", report.String())
	}
	assertDirEmpty(t, tmp)
}

func TestVerifyFailsOnDifference(t *testing.T) {
	snapshotTestEnv(t)
	site := writeSnapshotSite(t, "")
	runSnapshotBuild(t, site)

	tmp := isolateTempDir(t)
	env := verifyTestEnv(t, site)
	full := cleanBuildFunc(env)
	tampered := func(dir string) error {
		if err := full(dir); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dir, "index.html"), []byte("tampered"), 0o644)
	}
	dir := siteSnapshotDir(site)
	if snapshot.InProgress(dir) {
		t.Fatal("fixture: the build left an in-progress marker")
	}
	var report bytes.Buffer
	err := verifyAgainstFull(env.outputDir, tampered, nil, dir, &report)
	if err == nil {
		t.Fatalf("verify passed on a difference:\n%s", report.String())
	}
	if !strings.Contains(err.Error(), "differs from a clean full build (1 paths)") || !errors.Is(err, errVerifyDiffers) {
		t.Fatalf("error %q", err)
	}
	if !strings.Contains(report.String(), "Verify: FAILED\n") || !strings.Contains(report.String(), "  different: index.html\n") {
		t.Fatalf("output does not list index.html:\n%s", report.String())
	}
	if !strings.Contains(report.String(), "  the build snapshot was invalidated; the next build will be full\n") {
		t.Fatalf("output does not report the invalidated snapshot:\n%s", report.String())
	}
	assertDirEmpty(t, tmp)
	// The snapshot vouched for the output that failed: the next build is full.
	if !snapshot.InProgress(dir) {
		t.Fatal("a failed verify must leave the in-progress marker")
	}
	out := runSnapshotBuild(t, site)
	assertSnapshotSummary(t, out, "mode=full reason=previous_build_incomplete")
}

func TestVerifyRemovesTempDirWhenFullBuildFails(t *testing.T) {
	publishDir := t.TempDir()
	tmp := isolateTempDir(t)
	boom := errors.New("boom")
	var created string
	err := verifyAgainstFull(publishDir, func(dir string) error {
		created = dir
		return boom
	}, nil, "", &bytes.Buffer{})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want boom", err)
	}
	if created == "" || !strings.HasPrefix(filepath.Base(created), "huan-verify-") {
		t.Fatalf("runFull got dir %q", created)
	}
	assertDirEmpty(t, tmp)
}

func TestBuildVerifyFlagOnIncrementalBuild(t *testing.T) {
	snapshotTestEnv(t)
	site := writeSnapshotSite(t, "")
	runSnapshotBuild(t, site)
	known := writeKnownInstability(t, `{"build": {"baseline_unstable": ["robots.txt"]}}`)
	out := runSnapshotBuild(t, site, "--verify", "--known-instability", known)
	assertSnapshotSummary(t, out, "mode=incremental")
	if !strings.Contains(out, " 1 exempt)\n  exempt: robots.txt\n") {
		t.Fatalf("verify output missing or wrong:\n%s", out)
	}
	if strings.Count(out, "Snapshot: mode=") != 1 {
		t.Fatalf("verify build mixed its output into the normal output:\n%s", out)
	}
}

func TestBuildVerifyFlagFailsOnStrayOutput(t *testing.T) {
	snapshotTestEnv(t)
	// With cleanPublishDir: false a file no build produces stays in the
	// publish dir, so the output cannot equal a clean full build.
	site := writeSnapshotSite(t, "cleanPublishDir: false\n")
	writeSnapshotSiteFile(t, site, "docs/unrelated.txt", "keep me")
	tmp := isolateTempDir(t)
	out, _, err := runSnapshotBuildResult(t, site, "--verify")
	if err == nil || !strings.Contains(err.Error(), "differs from a clean full build (1 paths)") {
		t.Fatalf("err = %v, want a verify difference\n%s", err, out)
	}
	if !strings.Contains(out, "Verify: FAILED\n  only in output: unrelated.txt\n") {
		t.Fatalf("output does not list unrelated.txt:\n%s", out)
	}
	assertDirEmpty(t, tmp)
}

func TestKnownInstabilityRequiresVerify(t *testing.T) {
	snapshotTestEnv(t)
	site := writeSnapshotSite(t, "")
	known := writeKnownInstability(t, `{"baseline_unstable": []}`)
	_, _, err := runSnapshotBuildResult(t, site, "--known-instability", known)
	if err == nil || !strings.Contains(err.Error(), "--verify") {
		t.Fatalf("err = %v, want an error naming --verify", err)
	}
	if _, statErr := os.Stat(filepath.Join(site, "docs")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("site built despite the flag error (stat err=%v)", statErr)
	}
}

func TestLoadKnownInstabilityAcceptsBothShapes(t *testing.T) {
	top := writeKnownInstability(t, `{"baseline_unstable": ["sitemap.xml", "posts/a/index.html"]}`)
	nested := writeKnownInstability(t, `{"build": {"baseline_unstable": ["index.xml"]}, "baseline_unstable": ["ignored.txt"]}`)
	got, err := loadKnownInstability([]string{top, nested})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"sitemap.xml": true, "posts/a/index.html": true, "index.xml": true}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestLoadKnownInstabilityRejectsBadPaths(t *testing.T) {
	badEntries := []string{
		`""`,
		`123`,
		`null`,
		`"/abs/index.html"`,
		`"../outside.html"`,
		`"a/../b.html"`,
		`".."`,
		`"posts/*.html"`,
		`"page?.html"`,
		`"[ab].html"`,
		`"a]b.html"`,
		`"a\\b.html"`,
		`"a//b.html"`,
		`"./a.html"`,
		`"a/./b.html"`,
		`"dir/"`,
	}
	for _, entry := range badEntries {
		file := writeKnownInstability(t, `{"baseline_unstable": [`+entry+`]}`)
		if _, err := loadKnownInstability([]string{file}); err == nil {
			t.Errorf("entry %s accepted", entry)
		}
	}
	badFiles := []string{
		`{}`,
		`{"baseline_unstable": "index.html"}`,
		`{"build": {}, "baseline_unstable": ["index.html"]}`,
		`{"build": null}`,
		`["index.html"]`,
		`not json`,
	}
	for _, content := range badFiles {
		file := writeKnownInstability(t, content)
		if _, err := loadKnownInstability([]string{file}); err == nil {
			t.Errorf("file %s accepted", content)
		}
	}
	if _, err := loadKnownInstability([]string{filepath.Join(t.TempDir(), "missing.json")}); err == nil {
		t.Error("missing file accepted")
	}
}

func TestVerifyReportFormat(t *testing.T) {
	var ok bytes.Buffer
	if err := reportVerify(&ok, snapshot.TreeDiff{Compared: 3, Exempt: []string{"a.xml", "b/c.html"}}); err != nil {
		t.Fatal(err)
	}
	if want := "Verify: OK (5 files, 2 exempt)\n  exempt: a.xml\n  exempt: b/c.html\n"; ok.String() != want {
		t.Fatalf("OK output %q, want %q", ok.String(), want)
	}

	different := make([]string, verifyListLimit+3)
	for i := range different {
		different[i] = fmt.Sprintf("p%03d.html", i)
	}
	var failed bytes.Buffer
	err := reportVerify(&failed, snapshot.TreeDiff{OnlyInA: []string{"extra.html"}, OnlyInB: []string{"missing.html"}, Different: different})
	if err == nil || err.Error() != fmt.Sprintf("verify: incremental output differs from a clean full build (%d paths)", verifyListLimit+5) {
		t.Fatalf("err = %v", err)
	}
	got := failed.String()
	for _, want := range []string{
		"Verify: FAILED\n  only in output: extra.html\n  only in clean build: missing.html\n  different: p000.html\n",
		fmt.Sprintf("  different: p%03d.html\n  ... and 3 more\n", verifyListLimit-1),
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("output missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, fmt.Sprintf("p%03d.html", verifyListLimit)) {
		t.Fatalf("output lists more than %d paths per section:\n%s", verifyListLimit, got)
	}
}
