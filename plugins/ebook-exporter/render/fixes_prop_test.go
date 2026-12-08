package render

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
)

// Property for fix commits: 9ef0388 (protect code spans in Latin quote path; PDF code verbatim),
// d0aa33f (CJK typography normalization + code-span escaping), ea3f393, 8a34edf, fbe7b92.
func TestProp_TypographyProtectsCodeSpansAndPreservesText(t *testing.T) {
	r := rand.New(rand.NewPCG(0x79b0c1, 0x55aa1122))
	words := []string{"alpha", "beta", "gamma", "delta", "x", "foo_bar"}

	for trial := 0; trial < 100; trial++ {
		w1 := words[r.IntN(len(words))]
		w2 := words[r.IntN(len(words))]
		code := fmt.Sprintf("`\"%s\" '%s'`", w1, w2)
		in := fmt.Sprintf("中文\"引号\"和 %s 与 \"%s\"", code, w2)

		outCJK := TypographCJK(in)
		if !strings.Contains(outCJK, code) {
			t.Fatalf("trial %d: TypographCJK modified code span %q in %q -> %q", trial, code, in, outCJK)
		}
		outLatin := typographLatinQuotes(fmt.Sprintf("See %s and \"%s\"", code, w2))
		if !strings.Contains(outLatin, code) {
			t.Fatalf("trial %d: typographLatinQuotes modified code span %q -> %q", trial, code, outLatin)
		}
	}
}
