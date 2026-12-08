// Package audit provides pure logic for rendered HTML and zh/en parity audits.
package audit

import (
	"io"
	"slices"
	"sort"
	"strings"
	"unicode"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"

	"github.com/iannil/huan/internal/i18n/langdetect"
)

// Page holds audit-relevant fields extracted from rendered HTML.
type Page struct {
	Lang  string
	Title string
	Prose string
}

// Parse extracts document lang, .post_title, and .post_content prose (excluding code/script/style).
func Parse(r io.Reader) (Page, error) {
	root, err := html.Parse(r)
	if err != nil {
		return Page{}, err
	}
	var p Page
	if n := findNode(root, func(n *html.Node) bool { return n.DataAtom == atom.Html }); n != nil {
		for _, a := range n.Attr {
			if a.Key == "lang" {
				p.Lang = strings.ToLower(strings.TrimSpace(a.Val))
				break
			}
		}
	}
	if n := findByClass(root, "post_title"); n != nil {
		p.Title = strings.TrimSpace(collectProse(n))
	}
	if n := findByClass(root, "post_content"); n != nil {
		p.Prose = strings.TrimSpace(collectProse(n))
	}
	return p, nil
}

func findNode(n *html.Node, match func(*html.Node) bool) *html.Node {
	if n.Type == html.ElementNode && match(n) {
		return n
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if found := findNode(c, match); found != nil {
			return found
		}
	}
	return nil
}

func findByClass(n *html.Node, token string) *html.Node {
	return findNode(n, func(el *html.Node) bool {
		for _, a := range el.Attr {
			if a.Key == "class" && slices.Contains(strings.Fields(a.Val), token) {
				return true
			}
		}
		return false
	})
}

func collectProse(n *html.Node) string {
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(node *html.Node) {
		if node.Type == html.ElementNode {
			switch node.DataAtom {
			case atom.Script, atom.Style, atom.Pre, atom.Code:
				return
			}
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

// Finding kinds.
const (
	KindEnglishHasChinese   = "EnglishHasChinese"
	KindChineseLooksEnglish = "ChineseLooksEnglish"
	KindMissingEN           = "MissingEN"
	KindOrphanEN            = "OrphanEN"
)

// Finding is a single audit issue.
type Finding struct {
	Ref      string
	Kind     string
	Evidence string
}

const minProseRunes = 24

// CheckEnglish flags English prose whose CJK fraction exceeds cjkThreshold.
func CheckEnglish(ref, prose string, cjkThreshold float64) *Finding {
	if len([]rune(prose)) < minProseRunes || langdetect.CJKFraction(prose) <= cjkThreshold {
		return nil
	}
	return &Finding{Ref: ref, Kind: KindEnglishHasChinese, Evidence: firstCJKSnippet(prose)}
}

// CheckChinese flags Chinese prose that looks predominantly English.
func CheckChinese(ref, prose string) *Finding {
	if len([]rune(prose)) < minProseRunes || langdetect.CJKFraction(prose) >= 0.05 || langdetect.CountLatinWords(prose) < 20 {
		return nil
	}
	return &Finding{Ref: ref, Kind: KindChineseLooksEnglish, Evidence: snippet(prose, 80)}
}

func firstCJKSnippet(s string) string {
	runes := []rune(s)
	for i, r := range runes {
		if unicode.In(r, unicode.Han) {
			return strings.TrimSpace(collapseSpace(string(runes[max(i-20, 0):min(i+40, len(runes))])))
		}
	}
	return snippet(s, 80)
}

func snippet(s string, n int) string {
	runes := []rune(collapseSpace(strings.TrimSpace(s)))
	if len(runes) > n {
		return string(runes[:n]) + "…"
	}
	return string(runes)
}

func collapseSpace(s string) string { return strings.Join(strings.Fields(s), " ") }

// SourceEntry describes a default-language source file and its English sidecar state.
type SourceEntry struct {
	RelPath string
	HasBody bool
	HasEN   bool
}

// ComputeMissingEN returns sorted findings for source pages missing an .en.md sidecar.
func ComputeMissingEN(sources []SourceEntry) []Finding {
	var out []Finding
	for _, s := range sources {
		if s.HasBody && !s.HasEN {
			out = append(out, Finding{Ref: s.RelPath, Kind: KindMissingEN, Evidence: "source has body content but no .en.md sidecar"})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Ref < out[j].Ref })
	return out
}

// ComputeOrphanEN returns sorted findings for .en.md sidecars lacking a source .md.
func ComputeOrphanEN(orphanRelPaths []string) []Finding {
	out := make([]Finding, 0, len(orphanRelPaths))
	for _, p := range orphanRelPaths {
		out = append(out, Finding{Ref: p, Kind: KindOrphanEN, Evidence: ".en.md sidecar has no matching source .md"})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Ref < out[j].Ref })
	return out
}
