package content

import (
	"fmt"
	"testing"

	"github.com/iannil/huan/internal/config"
	"github.com/iannil/huan/internal/testprop"
)

func TestProp_R2_BuildTree_DeterministicSectionsCascadeAndDraftExclusion(t *testing.T) {
	testprop.Check(t, 40, func(t *testing.T, g *testprop.Gen) {
		cfg := config.Defaults()
		mkPages := func(reverse bool) []*Page {
			subA := &Page{RelPath: "docs/a/_index.md", Title: "Alpha"}
			subB := &Page{RelPath: "docs/b/_index.md", Title: "Beta"}
			pA := &Page{RelPath: "docs/a/p1.md", Title: "P1", Date: "2026-01-01"}
			pB := &Page{RelPath: "docs/b/p2.md", Title: "P2", Date: "2026-01-02"}
			root := &Page{
				RelPath: "docs/_index.md", Title: "Docs",
				Cascade: config.CascadeConfig{
					Build:   config.BuildConfig{List: "local", Render: "never"},
					Sitemap: config.SitemapPageConfig{Disable: true},
				},
			}
			draftOnly := &Page{RelPath: "secret/d-" + g.ASCIIIdent(3, 6) + ".md", Title: "Secret", Draft: true}
			list := []*Page{root, subA, pA, subB, pB, draftOnly}
			if reverse {
				list = []*Page{draftOnly, pB, subB, pA, subA, root}
			}
			return list
		}
		s1, err := BuildTree(mkPages(false), cfg, "")
		if err != nil {
			t.Fatal(err)
		}
		s2, err := BuildTree(mkPages(true), cfg, "")
		if err != nil {
			t.Fatal(err)
		}
		// Pure-draft directory must NOT synthesize a published section.
		if _, leaked := s1.Sections["secret"]; leaked {
			t.Fatalf("pure-draft dir synthesized published section 'secret'")
		}
		// Section order & RegularPagesRecursive must be identical regardless of input permutation.
		d1, d2 := s1.Sections["docs"], s2.Sections["docs"]
		if len(d1.Sections) != 2 || d1.Sections[0].RelPath != d2.Sections[0].RelPath || d1.Sections[1].RelPath != d2.Sections[1].RelPath {
			t.Fatalf("non-deterministic p.Sections ordering")
		}
		if len(d1.RegularPagesRecursive) != len(d2.RegularPagesRecursive) ||
			d1.RegularPagesRecursive[0].RelPath != d2.RegularPagesRecursive[0].RelPath {
			t.Fatalf("non-deterministic RegularPagesRecursive")
		}
		// Cascade must propagate Build.Render and Sitemap.Disable.
		for _, p := range d1.RegularPagesRecursive {
			if p.Build.Render != "never" || !p.Sitemap.Disable {
				t.Fatalf("cascade failed to propagate to %s: render=%q sitemapDisable=%v", p.RelPath, p.Build.Render, p.Sitemap.Disable)
			}
		}
	})
}

func TestProp_R2_ConvertYAMLToMap_NestedStringAndInterfaceMaps(t *testing.T) {
	testprop.Check(t, 50, func(t *testing.T, g *testprop.Gen) {
		k1, k2 := g.ASCIIIdent(2, 6), g.IntRange(1, 9999)
		raw := map[string]interface{}{
			k1: map[interface{}]interface{}{
				k2: map[interface{}]interface{}{"val": g.Word(3, 8)},
			},
		}
		conv := convertYAMLToMap(raw)
		outer, ok := conv.(map[string]interface{})
		if !ok {
			t.Fatalf("outer type = %T", conv)
		}
		mid, ok := outer[k1].(map[string]interface{})
		if !ok {
			t.Fatalf("mid map[interface{}]interface{} not converted: %T", outer[k1])
		}
		if _, ok := mid[fmt.Sprintf("%d", k2)].(map[string]interface{}); !ok {
			t.Fatalf("inner map[interface{}]interface{} not converted")
		}
	})
}
