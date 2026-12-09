package content

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/iannil/huan/internal/testprop"
)

// TestProp_R5_TryParsePageFastMatchesYAMLv3 verifies that tryParsePageFast
// produces field-for-field identical *Page output to yaml.v3 + loadPageFromFrontmatter
// across randomized flat and complex frontmatter inputs.
func TestProp_R5_TryParsePageFastMatchesYAMLv3(t *testing.T) {
	testprop.Check(t, 40, func(t *testing.T, g *testprop.Gen) {
		var lines []string
		lines = append(lines, "---")
		title := "Title " + g.Ident(6)
		if g.Bool() {
			lines = append(lines, fmt.Sprintf(`title: "%s"`, title))
		} else {
			lines = append(lines, fmt.Sprintf("title: %s", title))
		}
		if g.Bool() {
			lines = append(lines, fmt.Sprintf("date: 2026-0%d-1%d", g.IntRange(1, 9), g.IntRange(0, 9)))
		} else {
			lines = append(lines, fmt.Sprintf(`date: "2026-0%d-1%dT08:00:00+08:00"`, g.IntRange(1, 9), g.IntRange(0, 9)))
		}
		if g.Bool() {
			lines = append(lines, fmt.Sprintf("draft: %v", g.Bool()))
		}
		if g.Bool() {
			lines = append(lines, fmt.Sprintf("weight: %d", g.IntRange(-50, 200)))
		}
		switch g.Intn(4) {
		case 0:
			lines = append(lines, "tags: []")
		case 1:
			lines = append(lines, fmt.Sprintf(`tags: [%s, "%s"]`, g.Ident(4), g.Ident(5)))
		case 2:
			lines = append(lines, "tags:", "  - "+g.Ident(4), "  - "+g.Ident(5))
		}
		if g.Bool() {
			lines = append(lines, "slug: "+g.Ident(6))
		}
		if g.Bool() {
			lines = append(lines, "description: "+g.Ident(10))
		}
		if g.Bool() {
			lines = append(lines, "source_hash: "+g.Ident(16))
		}
		// Occasionally include nested build/cascade YAML to verify safe fallback.
		if g.Intn(5) == 0 {
			lines = append(lines, "build:", "  list: never")
		}
		lines = append(lines, "---", "", "Body "+g.Ident(12))
		raw := []byte(strings.Join(lines, "\n"))

		fm, body, err := ParseFrontmatter(raw)
		if err != nil {
			t.Fatalf("ParseFrontmatter: %v\n%s", err, string(raw))
		}
		want := loadPageFromFrontmatter(fm, body, "posts/test.md")
		got, err := LoadPageFromFrontmatterData(raw, "posts/test.md")
		if err != nil {
			t.Fatalf("LoadPageFromFrontmatterData: %v", err)
		}
		if got.Title != want.Title || got.Date != want.Date || !got.DateParsed.Equal(want.DateParsed) ||
			got.Draft != want.Draft || got.Weight != want.Weight || got.Slug != want.Slug ||
			got.Description != want.Description || got.RawContent != want.RawContent ||
			got.Build != want.Build || !slices.Equal(got.Tags, want.Tags) ||
			(got.Tags == nil) != (want.Tags == nil) {
			t.Fatalf("fast frontmatter mismatch:\ngot:  %+v\nwant: %+v\nraw:\n%s", got, want, string(raw))
		}
	})
}
