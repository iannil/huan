package template

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/iannil/huan/internal/testprop"
)

// Property for fix commits: 6f77abd (plainify StripHTML), 3be8934 (float64 math funcs),
// 936a809 (sort without field arg), e193645 (GroupByDate within-group sort),
// 75de1b2 (replace args, Scratch PageSlice, index slice keys), 79673e4, 0f90b4a, 6e36b8a.
func TestProp_PlainifyStripHTMLAndIdempotence(t *testing.T) {
	testprop.Check(t, 100, func(t *testing.T, g *testprop.Gen) {
		w1 := g.Word(2, 8)
		w2 := g.CJK(2, 5)
		w3 := g.Word(2, 8)
		htmlIn := "<p><b>" + w1 + "</b><br>" + w2 + ` <a href="https://example.com">` + w3 + "</a></p>"
		out1 := string(plainify(htmlIn))
		out2 := string(plainify(out1))

		// No closed HTML tags remain.
		if strings.Contains(out1, "<p>") || strings.Contains(out1, "<b>") || strings.Contains(out1, "<a ") || strings.Contains(out1, "</a>") {
			t.Fatalf("HTML tags remained after plainify: %q", out1)
		}
		// All text tokens preserved.
		for _, tok := range []string{w1, w2, w3} {
			if !strings.Contains(out1, tok) {
				t.Fatalf("plainify dropped token %q: %q", tok, out1)
			}
		}
		// Idempotent on tag-free output.
		if out1 != out2 {
			t.Fatalf("plainify not idempotent: %q vs %q", out1, out2)
		}
	})
}

func TestProp_MathFuncsFloat64Algebra(t *testing.T) {
	fm := FuncMap("https://example.com/")
	add := fm["add"].(func(a, b interface{}) interface{})
	sub := fm["sub"].(func(a, b interface{}) interface{})
	mul := fm["mul"].(func(a, b interface{}) interface{})
	div := fm["div"].(func(a, b interface{}) interface{})

	testprop.Check(t, 120, func(t *testing.T, g *testprop.Gen) {
		a := g.Float64Range(-1000, 1000)
		b := g.Float64Range(-1000, 1000)
		if g.Bool() {
			a = float64(g.IntRange(-500, 500))
		}
		// Commutativity of add and mul.
		if math.Abs(add(a, b).(float64)-add(b, a).(float64)) > 1e-9 {
			t.Fatalf("add not commutative for %v, %v", a, b)
		}
		if math.Abs(mul(a, b).(float64)-mul(b, a).(float64)) > 1e-6 {
			t.Fatalf("mul not commutative for %v, %v", a, b)
		}
		// sub(add(a, b), b) == a.
		if math.Abs(sub(add(a, b), b).(float64)-a) > 1e-6 {
			t.Fatalf("sub(add(%v,%v),%v) != %v", a, b, b, a)
		}
		// div by zero never panics and returns 0.
		if div(a, 0).(float64) != 0 {
			t.Fatalf("div(%v, 0) should return 0", a)
		}
	})
}

func TestProp_SortGroupByDateReplaceAndScratch(t *testing.T) {
	fm := FuncMap("https://example.com/")
	sortFn := fm["sort"].(func(slice interface{}, args ...string) ([]interface{}, error))
	replaceFn := fm["replace"].(func(string, string, string) string)
	indexFn := fm["index"].(func(item interface{}, keys ...interface{}) (interface{}, error))

	testprop.Check(t, 80, func(t *testing.T, g *testprop.Gen) {
		// 1. sort without field arg sorts strings ascending (936a809).
		n := g.IntRange(2, 15)
		raw := make([]interface{}, n)
		for i := range raw {
			raw[i] = g.ASCIIIdent(2, 8)
		}
		sorted, err := sortFn(raw)
		if err != nil {
			t.Fatalf("sort: %v", err)
		}
		for i := 1; i < len(sorted); i++ {
			if sorted[i-1].(string) > sorted[i].(string) {
				t.Fatalf("sort without field arg out of order: %v", sorted)
			}
		}

		// 2. GroupByDate within-group sort is Date descending (e193645).
		year := g.IntRange(2020, 2026)
		var ps PageSlice
		for i := 0; i < g.IntRange(2, 10); i++ {
			ps = append(ps, &Context{
				Title: g.Word(3, 6),
				Date:  time.Date(year, time.Month(g.IntRange(1, 12)), g.IntRange(1, 28), g.IntRange(0, 23), 0, 0, 0, time.UTC),
			})
		}
		groups := ps.GroupByDate("2006")
		if len(groups) != 1 {
			t.Fatalf("expected 1 year group, got %d", len(groups))
		}
		for i := 1; i < len(groups[0].Pages); i++ {
			prev := groups[0].Pages[i-1].(*Context)
			curr := groups[0].Pages[i].(*Context)
			if prev.Date.Before(curr.Date) {
				t.Fatalf("GroupByDate within-group not descending: %v before %v", prev.Date, curr.Date)
			}
		}

		// 3. replace obeys Hugo arg order (s, old, new) and removes all occurrences when new=="" (75de1b2).
		needle := g.ASCIIIdent(3, 5)
		hay := needle + "-" + g.Word(2, 4) + "-" + needle
		rep := replaceFn(hay, needle, "X")
		if strings.Contains(rep, needle) {
			t.Fatalf("replace failed to replace %q in %q -> %q", needle, hay, rep)
		}

		// 4. Scratch stores PageSlice and index retrieves valid slice elements (75de1b2).
		sc := NewScratch()
		sc.Set("pages", ps)
		got, err := indexFn(sc.Get("pages"), 0)
		if err != nil || got != ps[0] {
			t.Fatalf("Scratch PageSlice + index(0) failed: got=%v err=%v", got, err)
		}
	})
}
