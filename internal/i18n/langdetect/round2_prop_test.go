package langdetect

import (
	"testing"

	"github.com/iannil/huan/internal/testprop"
)

func TestProp_R2_Langdetect_StripInlineCodeUnpairedAndMultiTicks(t *testing.T) {
	testprop.Check(t, 80, func(t *testing.T, g *testprop.Gen) {
		cjk := g.CJK(2, 6)
		// Unpaired backtick must preserve subsequent CJK text (never swallow rest of line).
		unpaired := "English `" + cjk
		if CJKRunesOutsideCode(unpaired) == 0 {
			t.Fatalf("unpaired backtick swallowed CJK in %q -> %q", unpaired, StripInlineCode(unpaired))
		}
		// Double-backtick inline code span must strip enclosed CJK.
		doubled := "English ``" + cjk + "`` ok"
		if got := CJKRunesOutsideCode(doubled); got != 0 {
			t.Fatalf("double-backtick span leaked %d CJK runes in %q -> %q", got, doubled, StripInlineCode(doubled))
		}
	})
}
