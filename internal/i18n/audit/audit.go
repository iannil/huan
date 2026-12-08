// Package audit provides pure logic for rendered HTML and zh/en parity audits.
package audit

import (
	"io"
	"slices"
	"sort"
	"strings"
	"unicode"

	"github.com/iannil/huan/internal/i18n/langdetect"
	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

const (
	KindEnglishHasChinese   = "EnglishHasChinese"
	KindChineseLooksEnglish = "ChineseLooksEnglish"
	KindMissingEN           = "MissingEN"
	KindOrphanEN            = "OrphanEN"
	minProseRunes           = 24
)

type (
	Page        struct{ Lang, Title, Prose string }
	Finding     struct{ Ref, Kind, Evidence string }
	SourceEntry struct {
		RelPath        string
		HasBody, HasEN bool
	}
)

func Parse(r io.Reader) (p Page, err error) {
	root, err := html.Parse(r)
	if err != nil {
		return p, err
	}
	var gotLang, gotTitle, gotProse bool
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			for _, a := range n.Attr {
				if n.DataAtom == atom.Html && !gotLang && a.Key == "lang" {
					gotLang, p.Lang = true, strings.ToLower(strings.TrimSpace(a.Val))
				} else if a.Key == "class" {
					cls := strings.Fields(a.Val)
					if !gotTitle && slices.Contains(cls, "post_title") {
						gotTitle, p.Title = true, strings.TrimSpace(collectProse(n))
					}
					if !gotProse && slices.Contains(cls, "post_content") {
						gotProse, p.Prose = true, strings.TrimSpace(collectProse(n))
					}
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(root)
	return p, nil
}
func collectProse(n *html.Node) string {
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(node *html.Node) {
		if node.Type == html.ElementNode && (node.DataAtom == atom.Script || node.DataAtom == atom.Style || node.DataAtom == atom.Pre || node.DataAtom == atom.Code) {
			return
		}
		if node.Type == html.TextNode {
			b.WriteString(node.Data)
		}
		for c := node.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return b.String()
}
func CheckEnglish(ref, prose string, cjkThreshold float64) *Finding {
	runes := []rune(prose)
	if len(runes) < minProseRunes || langdetect.CJKFraction(prose) <= cjkThreshold {
		return nil
	}
	ev := snippet(prose, 80)
	if i := slices.IndexFunc(runes, func(r rune) bool { return unicode.In(r, unicode.Han) }); i >= 0 {
		ev = strings.Join(strings.Fields(string(runes[max(i-20, 0):min(i+40, len(runes))])), " ")
	}
	return &Finding{Ref: ref, Kind: KindEnglishHasChinese, Evidence: ev}
}
func CheckChinese(ref, prose string) *Finding {
	if len([]rune(prose)) < minProseRunes || langdetect.CJKFraction(prose) >= 0.05 || langdetect.CountLatinWords(prose) < 20 {
		return nil
	}
	return &Finding{Ref: ref, Kind: KindChineseLooksEnglish, Evidence: snippet(prose, 80)}
}
func snippet(s string, n int) string {
	if runes := []rune(strings.Join(strings.Fields(s), " ")); len(runes) > n {
		return string(runes[:n]) + "…"
	} else {
		return string(runes)
	}
}
func sortFindings(out []Finding) []Finding {
	sort.Slice(out, func(i, j int) bool { return out[i].Ref < out[j].Ref })
	return out
}
func ComputeMissingEN(sources []SourceEntry) (out []Finding) {
	for _, s := range sources {
		if s.HasBody && !s.HasEN {
			out = append(out, Finding{Ref: s.RelPath, Kind: KindMissingEN, Evidence: "source has body content but no .en.md sidecar"})
		}
	}
	return sortFindings(out)
}
func ComputeOrphanEN(orphanRelPaths []string) []Finding {
	out := make([]Finding, len(orphanRelPaths))
	for i, p := range orphanRelPaths {
		out[i] = Finding{Ref: p, Kind: KindOrphanEN, Evidence: ".en.md sidecar has no matching source .md"}
	}
	return sortFindings(out)
}
