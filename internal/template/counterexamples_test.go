package template

import (
	"bytes"
	htmltmpl "html/template"
	"strings"
	"testing"
	"time"
)

// Regression for T6-A: compare compares numeric types numerically and never equates nil with "<nil>".
func TestRegression_T6A_CompareNumericAndNilSafety(t *testing.T) {
	fm := FuncMap("http://example.com/")
	gt := fm["gt"].(func(a, b interface{}) bool)
	eq := fm["eq"].(func(a, b interface{}) bool)
	add := fm["add"].(func(a, b interface{}) interface{})

	if !gt(10, 2) {
		t.Fatalf("gt(10, 2) must be true")
	}
	if !eq(add(999999, 1), 1000000) {
		t.Fatalf("eq(add(999999, 1), 1000000) must be true")
	}
	if eq(nil, "<nil>") {
		t.Fatalf("eq(nil, '<nil>') must be false")
	}
}

// Regression for T3: reverseFunc does not mutate the caller's backing slice.
func TestRegression_T3_ReverseDoesNotMutateSharedSlice(t *testing.T) {
	shared := []interface{}{"a", "b", "c"}
	rev := reverseFunc(shared)
	if shared[0] != "a" || shared[2] != "c" {
		t.Fatalf("reverseFunc mutated caller's shared slice: %v", shared)
	}
	if rev[0] != "c" || rev[2] != "a" {
		t.Fatalf("reverseFunc returned wrong order: %v", rev)
	}
}

// Regression for T9: append works on an empty slice created by slice().
func TestRegression_T9_EmptySliceAppendSucceeds(t *testing.T) {
	empty := sliceFunc()
	got, err := appendSliceFunc(empty, "a")
	if err != nil {
		t.Fatalf("append(slice(), 'a') failed: %v", err)
	}
	ps := got.(PageSlice)
	if len(ps) != 1 || ps[0] != "a" {
		t.Fatalf("unexpected result: %v", ps)
	}
}

// Regression for T9: GroupByDate sorts groups chronologically (newest date first).
func TestRegression_T9_GroupByDateChronologicalOrder(t *testing.T) {
	pJan2025 := &Context{Title: "Jan2025", Date: time.Date(2025, 1, 15, 0, 0, 0, 0, time.UTC)}
	pMar2024 := &Context{Title: "Mar2024", Date: time.Date(2024, 3, 15, 0, 0, 0, 0, time.UTC)}
	groups := PageSlice{pJan2025, pMar2024}.GroupByDate("January 2006")
	if len(groups) != 2 || groups[0].Key != "January 2025" || groups[1].Key != "March 2024" {
		t.Fatalf("expected chronological order [January 2025, March 2024], got %+v", groups)
	}
}

// Regression for T8-A/B/C: plainify drops trailing unclosed HTML tags, preserves literal
// "___hugonl_", and pipes cleanly into truncate.
func TestRegression_T8_PlainifySafetyAndTruncateComposition(t *testing.T) {
	out := plainify("<b>ok</b><img/src=x/onerror=alert(1)//")
	if strings.Contains(string(out), "<img") {
		t.Fatalf("unclosed tag leaked into template.HTML: %q", out)
	}
	coll := plainify("<b>a</b>___hugonl_\n")
	if !strings.Contains(string(coll), "___hugonl_") {
		t.Fatalf("literal ___hugonl_ was corrupted: %q", coll)
	}
	tpl, err := htmltmpl.New("t").Funcs(FuncMap("http://example.com/")).Parse(`{{ . | plainify | truncate 5 }}`)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := tpl.Execute(&buf, "<p>hello world</p>"); err != nil {
		t.Fatalf("plainify | truncate failed: %v", err)
	}
	if buf.String() != "hello…" {
		t.Fatalf("unexpected truncated output: %q", buf.String())
	}
}

// Regression for T5-A: Renderer.newWorker preserves ThemePlugin.FuncMap overrides of built-ins.
func TestRegression_T5A_RendererPreservesThemeFuncOverride(t *testing.T) {
	baseFM := FuncMap("http://example.com/")
	themeFM := htmltmpl.FuncMap{
		"title": func(s string) string { return "THEME:" + s },
	}
	factory, err := htmltmpl.New("root").Funcs(baseFM).Funcs(themeFM).Parse(`{{ define "single.html" }}{{ title "hi" }}{{ end }}`)
	if err != nil {
		t.Fatal(err)
	}
	r := NewRenderer(factory, baseFM)
	got, err := r.Render("single.html", &Context{})
	if err != nil {
		t.Fatal(err)
	}
	if got != "THEME:hi" {
		t.Fatalf("Renderer clobbered theme override: got %q, want %q", got, "THEME:hi")
	}
}
