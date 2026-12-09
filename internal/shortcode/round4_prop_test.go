package shortcode

import (
	"strings"
	"testing"

	"github.com/iannil/huan/internal/testprop"
)

// TestProp_R4_Shortcode_UnregisteredOuterPreservesNestedRegisteredBlock locks R4-C13:
// An unregistered outer block shortcode must not corrupt a nested registered block shortcode
// into a self-closing expansion with a stray closing tag.
func TestProp_R4_Shortcode_UnregisteredOuterPreservesNestedRegisteredBlock(t *testing.T) {
	testprop.Check(t, 15, func(t *testing.T, g *testprop.Gen) {
		r := NewRegistry()
		r.Register("box", func(ctx *Context) (string, error) {
			return "[BOX:" + ctx.Inner + "]", nil
		})
		inner := g.Ident(8)
		in := "{{< unknown >}}{{< box >}}" + inner + "{{< /box >}}{{< /unknown >}}"
		out, err := r.Expand(in, nil, nil)
		if err != nil {
			t.Fatalf("Expand: %v", err)
		}
		want := "{{< unknown >}}[BOX:" + inner + "]{{< /unknown >}}"
		if out != want {
			t.Fatalf("got %q, want %q", out, want)
		}
		if strings.Contains(out, "{{< /box >}}") {
			t.Fatalf("stray closing tag leaked: %q", out)
		}
	})
}
