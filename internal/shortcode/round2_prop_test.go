package shortcode

import (
	"fmt"
	"strings"
	"testing"

	"github.com/iannil/huan/internal/content"
	"github.com/iannil/huan/internal/testprop"
)

func TestProp_R2_Shortcode_EscapesXSSSingleQuotesAndHyphens(t *testing.T) {
	reg := NewRegistry()
	reg.Register("my-box", func(ctx *Context) (string, error) {
		return "[" + ctx.Params["title"] + "]", nil
	})
	testprop.Check(t, 60, func(t *testing.T, g *testprop.Gen) {
		w1, w2 := g.Word(2, 6), g.Word(2, 6)
		// Hyphenated shortcode name + single-quoted multi-word attribute.
		in := fmt.Sprintf(`{{< my-box title='%s %s' >}}`, w1, w2)
		out, err := reg.Expand(in, &content.Page{}, &content.Site{})
		if err != nil || out != fmt.Sprintf("[%s %s]", w1, w2) {
			t.Fatalf("single-quoted hyphenated shortcode failed: in=%q out=%q err=%v", in, out, err)
		}
		// Img/Audio shortcodes must escape attribute injection.
		xss := `{{< img src="a.png" title='x" onclick="alert(1)' >}}`
		imgOut, err := reg.Expand(xss, &content.Page{}, &content.Site{})
		if err != nil || strings.Contains(imgOut, `onclick="alert(1)"`) {
			t.Fatalf("ImgHandler allowed unescaped attribute injection: %q", imgOut)
		}
	})
}
