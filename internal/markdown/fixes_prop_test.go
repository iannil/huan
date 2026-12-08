package markdown

import (
	"fmt"
	"strings"
	"testing"

	"github.com/iannil/huan/internal/config"
	"github.com/iannil/huan/internal/testprop"
)

// Property for fix commits: 473f8e2 (preserve TeX math delimiters), ef8e38c (CJK punctuation
// adjacent emphasis), 1799ec3 (footnotes & numeric HTML entities in inline code).
func TestProp_MarkdownTeXMathCJKEmphasisAndFootnotes(t *testing.T) {
	r := NewRenderer(&config.MarkupConfig{})
	testprop.Check(t, 80, func(t *testing.T, g *testprop.Gen) {
		// 1. TeX inline math with underscores/carets/backslashes preserved verbatim (473f8e2).
		v1 := g.ASCIIIdent(1, 3)
		v2 := g.ASCIIIdent(1, 3)
		expr := fmt.Sprintf(`%s_{%s} + \frac{%s}{%s}`, v1, v2, v1, v2)
		htmlMath, err := r.Render("Text $" + expr + "$ end.")
		if err != nil {
			t.Fatalf("Render math: %v", err)
		}
		if !strings.Contains(htmlMath, "$"+expr+"$") {
			t.Fatalf("TeX inline math corrupted: want $%s$ in %q", expr, htmlMath)
		}
		if strings.Contains(htmlMath, "<em>") {
			t.Fatalf("underscores inside TeX math were wrongly parsed as <em>: %q", htmlMath)
		}

		// 2. Display math $$...$$ preserved without emphasis corruption (473f8e2).
		blockExpr := fmt.Sprintf(`%s_1 + %s_2 = 0`, v1, v2)
		htmlBlock, err := r.Render("$$\n" + blockExpr + "\n$$\n")
		if err != nil {
			t.Fatalf("Render display math: %v", err)
		}
		if !strings.Contains(htmlBlock, blockExpr) || strings.Contains(htmlBlock, "<em>") {
			t.Fatalf("TeX display math corrupted: %q", htmlBlock)
		}

		// 3. Emphasis adjacent to CJK punctuation must render <strong> (ef8e38c).
		cjkCore := g.CJK(2, 5)
		p1 := string(g.CJKPunct())
		p2 := string(g.CJKPunct())
		cjkSrc := fmt.Sprintf("这是**%s%s**%s测试", cjkCore, p1, p2)
		htmlCJK, err := r.Render(cjkSrc)
		if err != nil {
			t.Fatalf("Render CJK emphasis: %v", err)
		}
		if !strings.Contains(htmlCJK, "<strong>") {
			t.Fatalf("CJK emphasis adjacent to punctuation failed to render <strong> for %q -> %q", cjkSrc, htmlCJK)
		}

		// 4. Footnote definition + reference renders footnotes section (1799ec3).
		fnBody := g.Word(4, 12)
		fnSrc := fmt.Sprintf("Claim[^1].\n\n[^1]: %s\n", fnBody)
		htmlFN, err := r.Render(fnSrc)
		if err != nil {
			t.Fatalf("Render footnote: %v", err)
		}
		if !strings.Contains(htmlFN, fnBody) || !strings.Contains(htmlFN, "footnote") {
			t.Fatalf("footnote missing in output: %q", htmlFN)
		}

		// 5. Numeric HTML entity normalization for quotes in inline code (1799ec3).
		word := g.Word(3, 8)
		htmlCode, err := r.Render(fmt.Sprintf("Inline `'%s'`", word))
		if err != nil {
			t.Fatalf("Render inline code: %v", err)
		}
		if !strings.Contains(htmlCode, "&#39;") {
			t.Fatalf("inline code single quote should normalize to &#39;, got %q", htmlCode)
		}
	})
}
