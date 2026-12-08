package content

import (
	"fmt"
	"testing"

	"github.com/iannil/huan/internal/config"
	"github.com/iannil/huan/internal/testprop"
	"golang.org/x/text/collate"
	"golang.org/x/text/language"
)

// Property for fix commits: eeedb1f, 8f75376 (Hugo DefaultPageSort with zh-cn pinyin collator
// and deterministic tiebreaker is permutation-invariant and satisfies strict weak ordering).
func TestProp_DefaultPageSortPermutationInvariant(t *testing.T) {
	coll := collate.New(language.SimplifiedChinese)
	testprop.Check(t, 80, func(t *testing.T, g *testprop.Gen) {
		n := g.IntRange(2, 20)
		base := make([]*Page, n)
		dates := []int{0, 1, 2}
		for i := 0; i < n; i++ {
			weight := testprop.Pick(g, []int{0, 0, 1, 2, 10, -5})
			d := g.Date()
			if i > 0 && testprop.Pick(g, dates) == 0 {
				// Force frequent date ties to exercise title & RelPath tiebreakers.
				d = base[0].DateParsed
			}
			title := testprop.Pick(g, []string{
				g.CJK(2, 5),
				g.Word(3, 8),
				"相同标题",
			})
			base[i] = &Page{
				Weight:     weight,
				DateParsed: d,
				Title:      title,
				RelPath:    fmt.Sprintf("posts/%s-%02d.md", g.ASCIIIdent(2, 5), i),
			}
		}

		// Sort original order and a random permutation; results must be identical.
		a := append([]*Page(nil), base...)
		b := append([]*Page(nil), base...)
		g.R.Shuffle(len(b), func(i, j int) { b[i], b[j] = b[j], b[i] })

		sortPagesDefault(a, coll)
		sortPagesDefault(b, coll)

		for i := range a {
			if a[i].RelPath != b[i].RelPath {
				t.Fatalf("sort not permutation-invariant at index %d: %s vs %s", i, a[i].RelPath, b[i].RelPath)
			}
		}
		// Verify weight-0 always trails non-zero weights, and non-zero weights are non-decreasing.
		seenZero := false
		for i, p := range a {
			if p.Weight == 0 {
				seenZero = true
			} else if seenZero {
				t.Fatalf("non-zero weight %d appeared after weight 0 at index %d", p.Weight, i)
			} else if i > 0 && a[i-1].Weight != 0 && a[i-1].Weight > p.Weight {
				t.Fatalf("weights out of order: %d before %d", a[i-1].Weight, p.Weight)
			}
		}
	})
}

// Property for fix commits: 27ab9d5, 3a8254b, fe4d61c (build.list=never + cascade inheritance,
// recursive RegularPages, and auto-section title-casing before parent assignment).
func TestProp_CascadeListNeverAndRecursiveRegularPages(t *testing.T) {
	testprop.Check(t, 40, func(t *testing.T, g *testprop.Gen) {
		secName := "s" + g.ASCIIIdent(3, 6)
		subName := "sub" + g.ASCIIIdent(3, 6)
		autoSecName := "auto" + g.ASCIIIdent(3, 6)
		listNever := g.Bool()
		cascadeNever := g.Bool()

		sec := &Page{
			Title:   "Sec",
			RelPath: secName + "/_index.md",
		}
		if cascadeNever {
			sec.Cascade.Build.List = "never"
		}
		subSec := &Page{
			Title:   "Sub",
			RelPath: fmt.Sprintf("%s/%s/_index.md", secName, subName),
		}
		pages := []*Page{sec, subSec, {
			Title:   "AutoChild",
			RelPath: fmt.Sprintf("%s/child.md", autoSecName),
		}}

		nDirect := g.IntRange(1, 5)
		nNested := g.IntRange(1, 5)
		expectedInSec := 0
		for i := 0; i < nDirect; i++ {
			p := &Page{
				Title:   fmt.Sprintf("Direct %d", i),
				RelPath: fmt.Sprintf("%s/d%d.md", secName, i),
			}
			if i == 0 && listNever {
				p.Build.List = "never"
			}
			pages = append(pages, p)
			if p.Build.List != "never" && !cascadeNever {
				expectedInSec++
			}
		}
		for i := 0; i < nNested; i++ {
			p := &Page{
				Title:   fmt.Sprintf("Nested %d", i),
				RelPath: fmt.Sprintf("%s/%s/n%d.md", secName, subName, i),
			}
			pages = append(pages, p)
			if !cascadeNever {
				expectedInSec++
			}
		}
		expectedListed := expectedInSec + 1 // +1 for autoSecName/child.md

		cfg := config.Defaults()
		site, err := BuildTree(pages, cfg, "")
		if err != nil {
			t.Fatalf("BuildTree: %v", err)
		}

		// Property 1: No page with Build.List == "never" (direct or cascaded) ever enters site.RegularPages.
		for _, p := range site.RegularPages {
			if p.Build.List == "never" {
				t.Fatalf("build.list=never page %s leaked into site.RegularPages", p.RelPath)
			}
		}
		if len(site.RegularPages) != expectedListed {
			t.Fatalf("site.RegularPages len=%d want=%d (listNever=%v cascadeNever=%v)", len(site.RegularPages), expectedListed, listNever, cascadeNever)
		}

		// Property 2: Parent section's RegularPagesRecursive equals all listed descendants (3a8254b).
		if len(sec.RegularPagesRecursive) != expectedInSec {
			t.Fatalf("sec.RegularPagesRecursive len=%d want=%d", len(sec.RegularPagesRecursive), expectedInSec)
		}

		// Property 3: Auto-created top-level section exists with title-cased Title and is parent of its child (fe4d61c, 3a8254b).
		var foundAuto *Page
		for _, p := range site.Pages {
			if p.Kind == "section" && p.URL == fmt.Sprintf("/%s/", autoSecName) {
				foundAuto = p
				break
			}
		}
		if foundAuto == nil || foundAuto.Title == "" || len(foundAuto.RegularPages) != 1 {
			t.Fatalf("auto-created top-level section /%s/ malformed: %+v", autoSecName, foundAuto)
		}
	})
}
