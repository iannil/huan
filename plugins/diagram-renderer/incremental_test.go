package main

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/iannil/huan/pkg/plugin"
)

// oldTime is stamped on every file after the first processing pass, so any
// later rewrite is visible as a changed mtime.
var oldTime = time.Unix(1_000_000_000, 0)

// newKrokiStub returns a Kroki stand-in whose SVG depends on the request
// body, so different diagrams render differently.
func newKrokiStub(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "image/svg+xml")
		fmt.Fprintf(w, `<svg xmlns="http://www.w3.org/2000/svg"><g data-len="%d"/></svg>`, len(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// closedPortURL returns an http URL on a port nothing listens on.
func closedPortURL(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	return "http://" + addr
}

func incrementalTestConfig(t *testing.T, krokiURL, cacheDir string) *Config {
	t.Helper()
	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.KrokiURL = krokiURL
	cfg.CacheDir = cacheDir
	return cfg
}

func incrementalInputTree(t *testing.T) map[string]string {
	t.Helper()
	return map[string]string{
		"index.html":         renderPage(t, "```mermaid\ngraph TD\nA-->B\n```\n"),
		"posts/a/index.html": renderPage(t, "# a\n\n```mermaid\ngraph LR\nX-->Y\n```\n"),
		"posts/b.html":       renderPage(t, "plain text, no diagram\n"),
		"assets/style.css":   "body{}",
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
	srv := newKrokiStub(t)
	a, b := t.TempDir(), t.TempDir()
	writeTree(t, a, incrementalInputTree(t))
	writeTree(t, b, incrementalInputTree(t))

	if err := New(incrementalTestConfig(t, srv.URL, t.TempDir())).OnOutputWritten(context.Background(), a); err != nil {
		t.Fatalf("OnOutputWritten: %v", err)
	}
	report, err := New(incrementalTestConfig(t, srv.URL, t.TempDir())).ProcessOutput(context.Background(), b, plugin.OutputDelta{Full: true})
	if err != nil {
		t.Fatalf("ProcessOutput: %v", err)
	}
	if len(report.Unsettled) != 0 {
		t.Errorf("Unsettled = %v, want none", report.Unsettled)
	}
	assertSameTree(t, a, b)
	if !strings.Contains(readTree(t, b)["index.html"], "<figure") {
		t.Errorf("diagram was not rendered")
	}
}

func TestProcessOutputIncrementalEqualsFull(t *testing.T) {
	const changedPage = "posts/a/index.html"
	srv := newKrokiStub(t)
	cacheDir := t.TempDir()
	final := incrementalInputTree(t)
	final[changedPage] = renderPage(t, "# a2\n\n```mermaid\ngraph LR\nX-->Y-->Z\n```\n")

	a := t.TempDir()
	writeTree(t, a, incrementalInputTree(t))
	if _, err := New(incrementalTestConfig(t, srv.URL, cacheDir)).ProcessOutput(context.Background(), a, plugin.OutputDelta{Full: true}); err != nil {
		t.Fatalf("full pass: %v", err)
	}
	stampOld(t, a)
	writeTree(t, a, map[string]string{changedPage: final[changedPage]})
	report, err := New(incrementalTestConfig(t, srv.URL, cacheDir)).ProcessOutput(context.Background(), a, plugin.OutputDelta{
		Changed: []string{"gone/index.html", changedPage},
	})
	if err != nil {
		t.Fatalf("incremental pass: %v", err)
	}
	if len(report.Unsettled) != 0 {
		t.Errorf("Unsettled = %v, want none", report.Unsettled)
	}

	b := t.TempDir()
	writeTree(t, b, final)
	if _, err := New(incrementalTestConfig(t, srv.URL, t.TempDir())).ProcessOutput(context.Background(), b, plugin.OutputDelta{Full: true}); err != nil {
		t.Fatalf("reference full pass: %v", err)
	}

	assertSameTree(t, a, b)
	assertOldMtime(t, a, map[string]bool{changedPage: true})
}

func TestProcessOutputIgnoresRemoved(t *testing.T) {
	srv := newKrokiStub(t)
	a := t.TempDir()
	writeTree(t, a, incrementalInputTree(t))
	stampOld(t, a)
	before := readTree(t, a)

	report, err := New(incrementalTestConfig(t, srv.URL, t.TempDir())).ProcessOutput(context.Background(), a, plugin.OutputDelta{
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

func TestKrokiUnreachableReportsUnsettled(t *testing.T) {
	krokiURL := closedPortURL(t)
	for _, delta := range []plugin.OutputDelta{
		{Full: true},
		{Changed: []string{"index.html", "posts/a/index.html", "posts/b.html"}},
	} {
		a := t.TempDir()
		writeTree(t, a, incrementalInputTree(t))
		report, err := New(incrementalTestConfig(t, krokiURL, t.TempDir())).ProcessOutput(context.Background(), a, delta)
		if err != nil {
			t.Fatalf("Full=%v: ProcessOutput: %v", delta.Full, err)
		}
		want := []string{"index.html", "posts/a/index.html"}
		if !reflect.DeepEqual(report.Unsettled, want) {
			t.Errorf("Full=%v: Unsettled = %v, want %v", delta.Full, report.Unsettled, want)
		}
		if !strings.Contains(readTree(t, a)["index.html"], `<pre class="mermaid">`) {
			t.Errorf("Full=%v: expected the client fallback", delta.Full)
		}
	}
}

func TestKrokiCacheHitIsSettled(t *testing.T) {
	cacheDir := t.TempDir()
	cfg := incrementalTestConfig(t, closedPortURL(t), cacheDir)
	tree := incrementalInputTree(t)
	cache := NewCache(cacheDir)
	for _, page := range tree {
		for _, b := range findDiagramBlocks(page, cfg.Languages) {
			if err := cache.Put(cache.Key(b.Lang, b.Source), `<svg class="kroki"></svg>`); err != nil {
				t.Fatal(err)
			}
		}
	}

	a := t.TempDir()
	writeTree(t, a, tree)
	report, err := New(cfg).ProcessOutput(context.Background(), a, plugin.OutputDelta{Full: true})
	if err != nil {
		t.Fatalf("ProcessOutput: %v", err)
	}
	if len(report.Unsettled) != 0 {
		t.Errorf("Unsettled = %v, want none (every diagram was a cache hit)", report.Unsettled)
	}
	if !strings.Contains(readTree(t, a)["index.html"], "<figure") {
		t.Errorf("cached diagram was not used")
	}
}
