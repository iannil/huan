package equiv

import (
	"fmt"
	"strings"
	"testing"

	"github.com/iannil/huan/internal/testprop"
)

// Property for fix commits: bad0f14 (fold whitespace in SEO title/headings),
// 54701b6 (sorted output + error propagation), 93c8117 (AI extractor & allowlist).
func TestProp_SEOWorkspaceFoldingInvariant(t *testing.T) {
	testprop.Check(t, 100, func(t *testing.T, g *testprop.Gen) {
		w1 := g.Word(2, 8)
		w2 := g.CJK(2, 5)
		w3 := g.Word(2, 8)

		spacesA := " "
		spacesB := strings.Repeat(" ", g.IntRange(2, 5)) + "\n\t  "
		htmlA := fmt.Sprintf(`<html><head><title>%s%s%s</title></head><body><h1>%s%s%s</h1></body></html>`,
			w1, spacesA, w2, w2, spacesA, w3)
		htmlB := fmt.Sprintf(`<html><head><title>  %s%s%s  </title></head><body><h1>%s%s%s</h1></body></html>`,
			w1, spacesB, w2, w2, spacesB, w3)

		seoA := ExtractSEO(htmlA)
		seoB := ExtractSEO(htmlB)
		if !seoA.Equal(seoB) {
			t.Fatalf("SEO whitespace folding failed:\nA=%+v\nB=%+v", seoA, seoB)
		}
	})
}
