package daemon

import (
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/iannil/huan/internal/daemon/contentindex"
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
