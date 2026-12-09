package content

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iannil/huan/internal/testprop"
)

// TestProp_R4_Content_CacheEvictionNoTornReadAndSlugFallback locks R4-C7 & R4-C8:
// LoadDirWithCache never returns a torn Page whose RawFileBytes differs from its parsed
// Title/Content on tight-budget eviction, and invalid Slugs that sanitize to empty fall
// back to the filename stem instead of producing double-slash URLs.
func TestProp_R4_Content_CacheEvictionNoTornReadAndSlugFallback(t *testing.T) {
	testprop.Check(t, 12, func(t *testing.T, g *testprop.Gen) {
		dir := t.TempDir()
		posts := filepath.Join(dir, "posts")
		if err := os.MkdirAll(posts, 0o755); err != nil {
			t.Fatal(err)
		}
		badSlugs := []string{"..", "../..", "/", "   ", "\\/.."}
		for i := range 4 {
			stem := fmt.Sprintf("post-%d-%s", i, g.Ident(4))
			slug := badSlugs[g.Intn(len(badSlugs))]
			body := fmt.Sprintf("---\ntitle: T-%d\nslug: %q\n---\nbody %s\n", i, slug, g.Ident(8))
			if err := os.WriteFile(filepath.Join(posts, stem+".md"), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		// Tiny cache forces eviction between entries.
		cache := NewParseCache(64)
		pages, err := LoadDirWithCache(dir, cache, nil)
		if err != nil {
			t.Fatalf("LoadDirWithCache: %v", err)
		}
		for _, p := range pages {
			if strings.Contains(p.URL, "//") {
				t.Fatalf("double-slash URL %q from bad slug %q", p.URL, p.Slug)
			}
			if !strings.Contains(string(p.RawFileBytes), p.Title) {
				t.Fatalf("torn read: Title=%q not present in RawFileBytes=%q", p.Title, string(p.RawFileBytes))
			}
		}
	})
}
