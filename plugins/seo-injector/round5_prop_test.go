package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestProp_R5_TransformHTMLMatchesOnOutputWritten verifies that in-memory
// TransformHTML (HTMLTransformHook) produces byte-identical output to
// OnOutputWritten (disk pass) across diverse HTML document shapes.
func TestProp_R5_TransformHTMLMatchesOnOutputWritten(t *testing.T) {
	cases := []struct {
		name string
		rel  string
		html string
	}{
		{
			name: "complete_head",
			rel:  "posts/a/index.html",
			html: `<html><head><title>A</title><meta name="description" content="d"><meta property="og:title" content="A"><meta property="og:description" content="d"><meta property="og:url" content="/posts/a/"><meta property="og:type" content="article"><meta name="twitter:card" content="summary_large_image"><meta name="twitter:title" content="A"><meta name="twitter:description" content="d"></head><body><p>Body text</p></body></html>`,
		},
		{
			name: "missing_twitter_only",
			rel:  "posts/b/index.html",
			html: `<html><head><title>B</title><meta name="description" content="desc b"><meta property="og:title" content="B"><meta property="og:description" content="desc b"><meta property="og:url" content="/posts/b/"><meta property="og:type" content="article"></head><body><p>Body B</p></body></html>`,
		},
		{
			name: "missing_all_meta",
			rel:  "posts/c/index.html",
			html: `<html><head><title>C</title></head><body><p>Body C with enough words for description extraction.</p></body></html>`,
		},
		{
			name: "comment_in_head",
			rel:  "posts/d/index.html",
			html: `<html><head><!-- <meta name="description" content="fake"> --><title>D</title></head><body><p>Real body D</p></body></html>`,
		},
		{
			name: "large_head_over_8k",
			rel:  "posts/e/index.html",
			html: `<html><head><title>E</title><meta name="keywords" content="` + strings.Repeat("kw,", 3000) + `"><meta name="description" content="desc e"></head><body><p>Body E</p></body></html>`,
		},
		{
			name: "no_head_tag",
			rel:  "posts/f/index.html",
			html: `<html><body><p>No head</p></body></html>`,
		},
	}

	p := New(DefaultConfig())
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inMem, err := p.TransformHTML(tc.rel, tc.html)
			if err != nil {
				t.Fatalf("TransformHTML: %v", err)
			}
			dir := t.TempDir()
			fp := filepath.Join(dir, filepath.FromSlash(tc.rel))
			if err := os.MkdirAll(filepath.Dir(fp), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(fp, []byte(tc.html), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := p.OnOutputWritten(context.Background(), dir); err != nil {
				t.Fatalf("OnOutputWritten: %v", err)
			}
			onDisk, err := os.ReadFile(fp)
			if err != nil {
				t.Fatal(err)
			}
			if inMem != string(onDisk) {
				t.Fatalf("TransformHTML != OnOutputWritten:\ninMem:  %q\nonDisk: %q", inMem, string(onDisk))
			}
		})
	}
}
