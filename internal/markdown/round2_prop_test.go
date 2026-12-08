package markdown

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/iannil/huan/internal/config"
	"github.com/iannil/huan/internal/testprop"
)

var headingIDAttrRe = regexp.MustCompile(`<h[1-6]\s+id="([^"]+)">`)

func TestProp_R2_Markdown_UniqueHeadingIDsAndEscapedFenceLang(t *testing.T) {
	r := NewRenderer(&config.Defaults().Markup)
	testprop.Check(t, 50, func(t *testing.T, g *testprop.Gen) {
		base := g.ASCIIIdent(3, 8)
		md := fmt.Sprintf("# %s\n\n# %s\n\n# %s-1\n\n# %s\n", base, base, base, base)
		out, err := r.Render(md)
		if err != nil {
			t.Fatal(err)
		}
		seen := map[string]bool{}
		matches := headingIDAttrRe.FindAllStringSubmatch(out, -1)
		if len(matches) != 4 {
			t.Fatalf("expected 4 headings, got %d in %q", len(matches), out)
		}
		for _, m := range matches {
			if seen[m[1]] {
				t.Fatalf("duplicate heading id %q in %q", m[1], out)
			}
			seen[m[1]] = true
		}

		// Fenced code block language with HTML metacharacters must be escaped.
		evilLang := fmt.Sprintf(`"><script>alert(%d)</script>`, g.IntRange(1, 999))
		fenceMD := "```" + evilLang + "\nhello\n```\n"
		fenceOut, err := r.Render(fenceMD)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(fenceOut, "<script>") {
			t.Fatalf("unescaped fence language XSS: %q", fenceOut)
		}
	})
}
