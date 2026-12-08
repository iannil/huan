// Package taxonomy builds tag/category taxonomies from page frontmatter.
package taxonomy

import (
	"cmp"
	"slices"
	"strings"

	"github.com/iannil/huan/internal/content"
)

type (
	Taxonomy      map[string]WeightedPages
	WeightedPages []*content.Page
	TermEntry     struct {
		Name  string
		Pages WeightedPages
		Count int
	}
)

func Build(pages []*content.Page, field string) Taxonomy {
	tax, _ := BuildWithOriginalCase(pages, field)
	return tax
}
func BuildAll(pages []*content.Page) map[string]Taxonomy {
	return map[string]Taxonomy{"tags": Build(pages, "tags")}
}
func BuildAllWithOriginalCase(pages []*content.Page) (map[string]Taxonomy, map[string]map[string]string) {
	t, o := BuildWithOriginalCase(pages, "tags")
	return map[string]Taxonomy{"tags": t}, map[string]map[string]string{"tags": o}
}

func BuildWithOriginalCase(pages []*content.Page, field string) (Taxonomy, map[string]string) {
	tax, orig := Taxonomy{}, map[string]string{}
	if field != "tags" {
		return tax, orig
	}
	for _, p := range pages {
		if p.Draft {
			continue
		}
		seen := map[string]bool{}
		for _, term := range p.Tags {
			if key := HugoUrlize(term); term != "" && key != "" && !seen[key] {
				seen[key] = true
				tax[key] = append(tax[key], p)
				if _, ok := orig[key]; !ok {
					orig[key] = term
				}
			}
		}
	}
	return tax, orig
}

func (t Taxonomy) entries(less func(a, b TermEntry) int) []TermEntry {
	out := make([]TermEntry, 0, len(t))
	for term, pages := range t {
		out = append(out, TermEntry{term, pages, len(pages)})
	}
	slices.SortFunc(out, less)
	return out
}

func (t Taxonomy) ByCount() []TermEntry {
	return t.entries(func(a, b TermEntry) int { return cmp.Or(cmp.Compare(b.Count, a.Count), cmp.Compare(a.Name, b.Name)) })
}
func (t Taxonomy) Alphabetical() []TermEntry {
	return t.entries(func(a, b TermEntry) int { return cmp.Compare(a.Name, b.Name) })
}
func (t Taxonomy) Count() int { return len(t) }

func HugoUrlize(s string) string {
	raw := strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + 32
		}
		if r == ' ' || r == '\t' || r == '\n' {
			return '-'
		}
		return r
	}, s)
	if !strings.Contains(raw, "..") && !strings.Contains(raw, "\\") {
		return raw
	}
	var parts []string
	for seg := range strings.SplitSeq(strings.ReplaceAll(raw, "\\", "/"), "/") {
		if seg != "" && seg != "." && seg != ".." {
			parts = append(parts, seg)
		}
	}
	return strings.Join(parts, "-")
}
