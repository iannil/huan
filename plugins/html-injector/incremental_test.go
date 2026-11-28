package main

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/iannil/huan/pkg/plugin"
)

// oldTime is stamped on every file after the first processing pass, so any
// later rewrite is visible as a changed mtime.
var oldTime = time.Unix(1_000_000_000, 0)

func incrementalTestConfig() *Config {
	return &Config{
		Head:    []string{`<link rel="stylesheet" href="/x.css">`},
		BodyEnd: []string{`<script src="/x.js"></script>`},
	}
}

func incrementalInputTree() map[string]string {
	return map[string]string{
		"index.html":          "<html><head><title>home</title></head><body><p>home</p></body></html>",
		"posts/index.html":    "<html><head><title>posts</title></head><body><p>posts</p></body></html>",
		"posts/a/index.html":  "<html><head><title>a</title></head><body><p>a</p></body></html>",
		"posts/page/2/x.html": "<html><head><title>p2</title></head><body><p>p2</p></body></html>",
		"assets/style.css":    "body{}",
	}
}

func writeTree(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// readTree returns every regular file below root keyed by slash path.
func readTree(t *testing.T, root string) map[string]string {
	t.Helper()
	tree := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		tree[filepath.ToSlash(rel)] = string(data)
		return nil
	})
	if err != nil {
		t.Fatalf("read tree %s: %v", root, err)
	}
	return tree
}

func assertSameTree(t *testing.T, a, b string) {
	t.Helper()
	ta, tb := readTree(t, a), readTree(t, b)
	keys := map[string]bool{}
	for k := range ta {
		keys[k] = true
	}
	for k := range tb {
		keys[k] = true
	}
	names := make([]string, 0, len(keys))
	for k := range keys {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		va, okA := ta[k]
		vb, okB := tb[k]
		if !okA || !okB {
			t.Errorf("%s: present in A=%v, in B=%v", k, okA, okB)
			continue
		}
		if va != vb {
			t.Errorf("%s differs:\nA: %q\nB: %q", k, va, vb)
		}
	}
}

func stampOld(t *testing.T, root string) {
	t.Helper()
	for rel := range readTree(t, root) {
		if err := os.Chtimes(filepath.Join(root, filepath.FromSlash(rel)), oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
	}
}

func assertOldMtime(t *testing.T, root string, skip map[string]bool) {
	t.Helper()
	for rel := range readTree(t, root) {
		if skip[rel] {
			continue
		}
		info, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatal(err)
		}
		if !info.ModTime().Equal(oldTime) {
			t.Errorf("%s was rewritten (mtime %v)", rel, info.ModTime())
		}
	}
}

func TestProcessOutputFullEqualsOnOutputWritten(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	writeTree(t, a, incrementalInputTree())
	writeTree(t, b, incrementalInputTree())

	if err := New(incrementalTestConfig()).OnOutputWritten(context.Background(), a); err != nil {
		t.Fatalf("OnOutputWritten: %v", err)
	}
	report, err := New(incrementalTestConfig()).ProcessOutput(context.Background(), b, plugin.OutputDelta{Full: true})
	if err != nil {
		t.Fatalf("ProcessOutput: %v", err)
	}
	if len(report.Unsettled) != 0 {
		t.Errorf("Unsettled = %v, want none", report.Unsettled)
	}
	assertSameTree(t, a, b)
}

func TestProcessOutputIncrementalEqualsFull(t *testing.T) {
	const changedPage = "posts/a/index.html"
	final := incrementalInputTree()
	final[changedPage] = "<html><head><title>a2</title></head><body><p>a2</p></body></html>"
	final["assets/style.css"] = "body{color:red}"

	a := t.TempDir()
	writeTree(t, a, incrementalInputTree())
	if _, err := New(incrementalTestConfig()).ProcessOutput(context.Background(), a, plugin.OutputDelta{Full: true}); err != nil {
		t.Fatalf("full pass: %v", err)
	}
	stampOld(t, a)
	writeTree(t, a, map[string]string{changedPage: final[changedPage], "assets/style.css": final["assets/style.css"]})
	report, err := New(incrementalTestConfig()).ProcessOutput(context.Background(), a, plugin.OutputDelta{
		Changed: []string{"assets/style.css", "gone/index.html", changedPage},
	})
	if err != nil {
		t.Fatalf("incremental pass: %v", err)
	}
	if len(report.Unsettled) != 0 {
		t.Errorf("Unsettled = %v, want none", report.Unsettled)
	}

	b := t.TempDir()
	writeTree(t, b, final)
	if _, err := New(incrementalTestConfig()).ProcessOutput(context.Background(), b, plugin.OutputDelta{Full: true}); err != nil {
		t.Fatalf("reference full pass: %v", err)
	}

	assertSameTree(t, a, b)
	assertOldMtime(t, a, map[string]bool{changedPage: true, "assets/style.css": true})
}

func TestProcessOutputIgnoresRemoved(t *testing.T) {
	a := t.TempDir()
	writeTree(t, a, incrementalInputTree())
	stampOld(t, a)
	before := readTree(t, a)

	report, err := New(incrementalTestConfig()).ProcessOutput(context.Background(), a, plugin.OutputDelta{
		Removed: []string{"old/index.html", "old/style.css"},
	})
	if err != nil {
		t.Fatalf("ProcessOutput: %v", err)
	}
	if len(report.Unsettled) != 0 {
		t.Errorf("Unsettled = %v, want none", report.Unsettled)
	}
	if after := readTree(t, a); !reflect.DeepEqual(before, after) {
		t.Errorf("tree changed although nothing was in Changed")
	}
	assertOldMtime(t, a, nil)
}

func TestProcessOutputUnreadableFileIsUnsettled(t *testing.T) {
	const bad = "posts/index.html"
	for _, delta := range []plugin.OutputDelta{
		{Full: true},
		{Changed: []string{bad, "index.html"}},
	} {
		a := t.TempDir()
		writeTree(t, a, incrementalInputTree())
		badPath := filepath.Join(a, filepath.FromSlash(bad))
		if err := os.Chmod(badPath, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(badPath, 0o644) })
		if _, err := os.ReadFile(badPath); err == nil {
			t.Skip("file permissions are not enforced for this user")
		}

		report, err := New(incrementalTestConfig()).ProcessOutput(context.Background(), a, delta)
		if err != nil {
			t.Fatalf("Full=%v: ProcessOutput: %v", delta.Full, err)
		}
		if want := []string{bad}; !reflect.DeepEqual(report.Unsettled, want) {
			t.Errorf("Full=%v: Unsettled = %v, want %v", delta.Full, report.Unsettled, want)
		}
	}
}
