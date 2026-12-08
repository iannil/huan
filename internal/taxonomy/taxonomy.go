// Package taxonomy builds tag/category taxonomies from page frontmatter.
package taxonomy

import (
	"sort"
	"strings"

	"github.com/iannil/huan/internal/content"
)

// Taxonomy maps a urlized term to the pages tagged with it.
type Taxonomy map[string]WeightedPages

// WeightedPages is a slice of pages associated with a taxonomy term.
type WeightedPages []*content.Page

// TermEntry represents a single term with its pages.
type TermEntry struct {
	Name  string
	Pages WeightedPages
	Count int
}

// Build constructs a taxonomy map from pages for the given frontmatter field.
func Build(pages []*content.Page, field string) Taxonomy {
	tax, _ := BuildWithOriginalCase(pages, field)
	return tax
}

// BuildWithOriginalCase builds a taxonomy map and records first-seen original casing per key.
func BuildWithOriginalCase(pages []*content.Page, field string) (Taxonomy, map[string]string) {
	tax := Taxonomy{}
	original := map[string]string{}
	if field != "tags" {
		return tax, original
	}
	for _, p := range pages {
		if p.Draft {
			continue
		}
		for _, term := range p.Tags {
			if term == "" {
				continue
			}
			key := hugoUrlize(term)
			tax[key] = append(tax[key], p)
			if _, exists := original[key]; !exists {
				original[key] = term
			}
		}
	}
	return tax, original
}

// BuildAll builds all supported taxonomies ("tags").
func BuildAll(pages []*content.Page) map[string]Taxonomy {
	return map[string]Taxonomy{"tags": Build(pages, "tags")}
}

// BuildAllWithOriginalCase builds all taxonomies and their original-casing maps.
func BuildAllWithOriginalCase(pages []*content.Page) (map[string]Taxonomy, map[string]map[string]string) {
	tagsTax, tagsOrig := BuildWithOriginalCase(pages, "tags")
	return map[string]Taxonomy{"tags": tagsTax}, map[string]map[string]string{"tags": tagsOrig}
}

func (t Taxonomy) entries() []TermEntry {
	out := make([]TermEntry, 0, len(t))
	for term, pages := range t {
		out = append(out, TermEntry{Name: term, Pages: pages, Count: len(pages)})
	}
	return out
}

// ByCount returns term entries sorted by page count descending, then name ascending.
func (t Taxonomy) ByCount() []TermEntry {
	entries := t.entries()
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Count != entries[j].Count {
			return entries[i].Count > entries[j].Count
		}
		return entries[i].Name < entries[j].Name
	})
	return entries
}

// Alphabetical returns term entries sorted alphabetically by name.
func (t Taxonomy) Alphabetical() []TermEntry {
	entries := t.entries()
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
	return entries
}

// Count returns the number of unique terms.
func (t Taxonomy) Count() int { return len(t) }

func hugoUrlize(s string) string {
	b := make([]rune, 0, len(s))
	for _, r := range s {
		switch {
		case r >= 'A' && r <= 'Z':
			b = append(b, r+32)
		case r == ' ' || r == '\t' || r == '\n':
			b = append(b, '-')
		default:
			b = append(b, r)
		}
	}
	raw := string(b)
	if strings.Contains(raw, "..") || strings.Contains(raw, "\\") {
		var parts []string
		for _, seg := range strings.Split(strings.ReplaceAll(raw, "\\", "/"), "/") {
			if seg != "" && seg != "." && seg != ".." {
				parts = append(parts, seg)
			}
		}
		return strings.Join(parts, "-")
	}
	return raw
}
