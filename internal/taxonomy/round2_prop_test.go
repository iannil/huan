package taxonomy

import (
	"strings"
	"testing"

	"github.com/iannil/huan/internal/content"
	"github.com/iannil/huan/internal/testprop"
)

func TestProp_R2_Taxonomy_NonEmptyKeysAndPageDedup(t *testing.T) {
	testprop.Check(t, 80, func(t *testing.T, g *testprop.Gen) {
		word := g.ASCIIIdent(2, 8)
		p := &content.Page{
			Title: "P",
			Tags:  []string{"..", "../..", word, strings.ToUpper(word)},
		}
		tax := Build([]*content.Page{p}, "tags")
		if _, hasEmpty := tax[""]; hasEmpty {
			t.Fatalf("taxonomy inserted empty key for traversal tags")
		}
		if got := len(tax[HugoUrlize(word)]); got != 1 {
			t.Fatalf("duplicate case-variant tag added page %d times, want 1", got)
		}
	})
}
