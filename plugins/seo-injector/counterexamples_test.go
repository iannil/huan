package main

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// Regression for SEO-1 & SEO-2: explicit InjectOG=false / InjectTwitter=false are honored,
// and TruncateToWordBoundary never splits a multi-byte UTF-8 CJK rune.
func TestRegression_SEO1_SEO2_DisableFlagsAndValidUTF8(t *testing.T) {
	opts := InjectOptions{
		InjectOG:      false,
		InjectTwitter: false,
		PageURL:       "http://example.com/p/",
		PageKind:      "page",
		PageTitle:     "T",
	}
	src := `<html><head><title>T</title></head><body><p>Hello world</p></body></html>`
	res, err := injectHTML(src, &opts, analyzeHTML(src))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(res, `property="og:title"`) || strings.Contains(res, `name="twitter:card"`) {
		t.Fatalf("OG/Twitter tags injected despite false flags: %q", res)
	}

	cjk := strings.Repeat("中", 55) + " end"
	trunc := TruncateToWordBoundary(cjk, 160)
	if !utf8.ValidString(trunc) {
		t.Fatalf("TruncateToWordBoundary produced invalid UTF-8: %q", trunc)
	}
	truncShort := TruncateToWordBoundary(cjk, 20)
	if !utf8.ValidString(truncShort) || utf8.RuneCountInString(truncShort) > 20 {
		t.Fatalf("TruncateToWordBoundary rune limit violated: len=%d valid=%v", utf8.RuneCountInString(truncShort), utf8.ValidString(truncShort))
	}
}
