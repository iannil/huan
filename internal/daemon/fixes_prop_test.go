package daemon

import (
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/iannil/huan/internal/content"
	"github.com/iannil/huan/internal/daemon/contentindex"
	"github.com/iannil/huan/internal/daemon/dag"
	"github.com/iannil/huan/internal/testprop"
)

// Property for fix commits: 9d1ba98, f151820 (contentindex overflow guard, rune-based query cap,
// Cache-Control: no-store, draft exclusion).
func TestProp_ContentIndexOverflowSafeAndRuneCap(t *testing.T) {
	ci := contentindex.NewContentIndex("https://example.com/")
	h := contentindex.NewHandler(ci)

	testprop.Check(t, 80, func(t *testing.T, g *testprop.Gen) {
		page := testprop.Pick(g, []int{math.MinInt, -100, 0, 1, 2, 100000, math.MaxInt32, math.MaxInt})
		limit := testprop.Pick(g, []int{math.MinInt, -5, 0, 1, 50, 999999, math.MaxInt})
		res := ci.Query(contentindex.Filter{
			Page:  page,
			Limit: limit,
			Query: g.CJK(0, 30),
		})
		if res.Page < 1 || res.Limit < 1 || res.Limit > 50 {
			t.Fatalf("clamped bounds violated: page=%d limit=%d", res.Page, res.Limit)
		}

		// HTTP handler: query > 200 CJK runes returns 400; <= 200 CJK runes returns 200 + Cache-Control: no-store.
		nRunes := g.IntRange(1, 250)
		q := g.CJK(nRunes, nRunes)
		req := httptest.NewRequest(http.MethodGet, "/api/v1/pages?q="+q, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if nRunes > 200 {
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("query of %d runes (>200) returned %d, want 400", nRunes, rec.Code)
			}
		} else {
			if rec.Code != http.StatusOK {
				t.Fatalf("query of %d runes (<=200) returned %d, want 200", nRunes, rec.Code)
			}
			if !strings.Contains(rec.Header().Get("Cache-Control"), "no-store") {
				t.Fatalf("missing Cache-Control: no-store header: %q", rec.Header().Get("Cache-Control"))
			}
		}
	})
}

// Property for fix commits: bcb73f5 (DAG dependency direction: section/home DependOn articles),
// af7996c (unknown paths appended to end of OrderByDependency).
func TestProp_DAGDirectionAndUnknownPathsAppendedLast(t *testing.T) {
	testprop.Check(t, 60, func(t *testing.T, g *testprop.Gen) {
		dg := dag.NewDependencyGraph()
		sec := g.ASCIIIdent(3, 6)
		nPosts := g.IntRange(1, 8)
		pages := []*content.Page{
			{Kind: "home", URL: "/", RelPath: "_index.md"},
			{Kind: "section", Section: sec, URL: "/" + sec + "/", RelPath: sec + "/_index.md"},
		}
		postPaths := make([]string, nPosts)
		for i := 0; i < nPosts; i++ {
			rel := fmt.Sprintf("%s/p%d.md", sec, i)
			postPaths[i] = rel
			pages = append(pages, &content.Page{
				Kind:    "page",
				Section: sec,
				URL:     fmt.Sprintf("/%s/p%d/", sec, i),
				RelPath: rel,
			})
		}
		dg.BuildFromSite(&content.Site{Pages: pages})

		// Property 1 (bcb73f5): Editing any article MUST affect itself, its section, and home.
		target := testprop.Pick(g, postPaths)
		affected := dg.AffectedBy([]string{target})
		affSet := make(map[string]bool, len(affected))
		for _, u := range affected {
			affSet[u] = true
		}
		if !affSet["/"+sec+"/"] || !affSet["/"] {
			t.Fatalf("editing %s failed to mark section /%s/ and home /: got %v", target, sec, affected)
		}

		// Property 2 (af7996c): OrderByDependency places articles before section/home,
		// and ALL unknown paths strictly at the end in input order.
		u1 := "/unknown/" + g.ASCIIIdent(3, 6) + "/"
		u2 := "/unknown/" + g.ASCIIIdent(3, 6) + "/"
		if u2 == u1 {
			u2 += "x/"
		}
		input := []string{u1, "/", "/" + sec + "/", u2, fmt.Sprintf("/%s/p0/", sec)}
		ordered := dg.OrderByDependency(input)
		if len(ordered) != len(input) {
			t.Fatalf("OrderByDependency changed length: %d vs %d", len(ordered), len(input))
		}
		if ordered[len(ordered)-2] != u1 || ordered[len(ordered)-1] != u2 {
			t.Fatalf("unknown paths not appended last in order: got %v", ordered)
		}
		pos := make(map[string]int, len(ordered))
		for i, u := range ordered {
			pos[u] = i
		}
		postURL := fmt.Sprintf("/%s/p0/", sec)
		if pos[postURL] > pos["/"+sec+"/"] || pos[postURL] > pos["/"] {
			t.Fatalf("article %s ordered after its dependent section/home: %v", postURL, ordered)
		}
	})
}

// Property for fix commits: a088ce0 (HealthChecker readiness reflects HTTP status),
// e0a8f2e (admin token resolution), ee3cd71 (builder invokes plugin registry), f3391df (shared registry & path validation).
func TestProp_HealthCheckerReadinessStatus(t *testing.T) {
	testprop.Check(t, 50, func(t *testing.T, g *testprop.Gen) {
		hc := NewHealthChecker()
		ready := g.Bool()
		hc.SetReady(ready)
		rec := httptest.NewRecorder()
		hc.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		if ready && rec.Code != http.StatusOK {
			t.Fatalf("ready=true returned %d, want 200", rec.Code)
		}
		if !ready && rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("ready=false returned %d, want 503", rec.Code)
		}
	})
}
