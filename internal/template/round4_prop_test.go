package template

import (
	"strings"
	"testing"

	"github.com/iannil/huan/internal/testprop"
)

// TestProp_R4_Template_ExtractFieldUnexportedNeverPanics locks R4-C2:
// extractField on unexported struct fields must return nil without panicking.
func TestProp_R4_Template_ExtractFieldUnexportedNeverPanics(t *testing.T) {
	testprop.Check(t, 15, func(t *testing.T, g *testprop.Gen) {
		ctx := &Context{Title: g.Ident(6), Scratch: NewScratch()}
		for _, path := range []string{"paginatorCache", "pagBox", "Scratch.data", "OutputFormats.formats"} {
			if v := extractField(ctx, path); v != nil {
				t.Fatalf("extractField(%q) = %v, want nil", path, v)
			}
		}
	})
}

// TestProp_R4_Template_ReplaceDottedFuncsRespectsStringLiterals locks R4-C12:
// replaceDottedFuncs must not rewrite dotted names inside string literals and
// must not terminate actions early on "}}" inside string literals.
func TestProp_R4_Template_ReplaceDottedFuncsRespectsStringLiterals(t *testing.T) {
	testprop.Check(t, 15, func(t *testing.T, g *testprop.Gen) {
		tok := g.Ident(5)
		// 1. String literal containing "}}" before dotted func call:
		in1 := `{{ replace "a}}` + tok + `b" "}}" (strings.ToUpper .Title) }}`
		out1 := replaceDottedFuncs(in1)
		if !strings.Contains(out1, "strings_ToUpper") {
			t.Fatalf("failed to rewrite strings.ToUpper after string with }}: %q", out1)
		}
		if !strings.Contains(out1, `"a}}`+tok+`b"`) {
			t.Fatalf("corrupted string literal: %q", out1)
		}
		// 2. String literal containing a dotted func name must stay untouched:
		in2 := `{{ printf "use strings.Split ` + tok + `" }}`
		out2 := replaceDottedFuncs(in2)
		if !strings.Contains(out2, `"use strings.Split `+tok+`"`) {
			t.Fatalf("rewrote dotted name inside string literal: %q", out2)
		}
	})
}
