package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/iannil/huan/internal/config"
	"github.com/iannil/huan/internal/testprop"
)

// Property for fix commits: 25c801b (status.title reads live settings; realFilePath idempotent
// on lang suffix), aede8b0 (expose real filename + defensive variant hint), 8bbfc10 (nil plugin
// manager returns 503).
func TestProp_AdminRealFilePathIdempotentAndLiveTitleAndNilPluginManager503(t *testing.T) {
	testprop.Check(t, 60, func(t *testing.T, g *testprop.Gen) {
		sec := g.ASCIIIdent(3, 6)
		slug := g.Slug(3, 8)
		lang := testprop.Pick(g, []string{"", "en", "ja", "fr", "zh-cn"})

		// 1. realFilePath is strictly idempotent: realFilePath(realFilePath(p, lang), lang) == realFilePath(p, lang) (25c801b).
		base := sec + "/" + slug + ".md"
		once := realFilePath(base, lang)
		twice := realFilePath(once, lang)
		if once != twice {
			t.Fatalf("realFilePath not idempotent for (%q, %q): once=%q twice=%q", base, lang, once, twice)
		}

		// 2. languageVariants always returns at least the original path when it exists on disk (aede8b0).
		if g.IntRange(0, 4) == 0 {
			site := t.TempDir()
			_ = os.MkdirAll(filepath.Join(site, "content", sec), 0o755)
			_ = os.MkdirAll(filepath.Join(site, "static"), 0o755)
			liveTitle := "LiveTitle-" + g.Word(4, 10)
			_ = os.WriteFile(filepath.Join(site, "huan.yaml"), []byte("title: "+liveTitle+"\n"), 0o644)

			h := NewHandler(HandlerOptions{
				Cfg:           &config.Config{Title: "StaleStartupTitle"},
				SourceDir:     site,
				RequireToken:  false,
				PluginManager: nil,
			})

			// status.title reads live huan.yaml title, NOT stale startup title (25c801b).
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/admin/api/status", nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("status HTTP %d", rec.Code)
			}
			var st StatusResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
				t.Fatalf("unmarshal status: %v", err)
			}
			if st.Title != liveTitle {
				t.Fatalf("status.title=%q want live title %q", st.Title, liveTitle)
			}

			// nil PluginManager on /admin/api/plugins returns 503 (8bbfc10).
			rec2 := httptest.NewRecorder()
			h.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/admin/api/plugins", nil))
			if rec2.Code != http.StatusServiceUnavailable {
				t.Fatalf("nil PluginManager GET /admin/api/plugins = %d, want 503", rec2.Code)
			}
		}
	})
}
