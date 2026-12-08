package contentindex

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/iannil/huan/internal/testprop"
)

func TestProp_R2_ContentIndex_ClearsOnMissingDirAndStripsURLWithoutBase(t *testing.T) {
	testprop.Check(t, 30, func(t *testing.T, g *testprop.Gen) {
		out := t.TempDir()
		apiDir := filepath.Join(out, "api")
		if err := os.MkdirAll(apiDir, 0o755); err != nil {
			t.Fatal(err)
		}
		slug := g.Slug(3, 8)
		payload := `[{"title":"T","url":"https://example.com/posts/` + slug + `/","date":"2026-01-01"}]`
		_ = os.WriteFile(filepath.Join(apiDir, "posts.json"), []byte(payload), 0o644)

		ci := NewContentIndex("") // empty baseURL
		if err := ci.LoadFromDir(out); err != nil {
			t.Fatal(err)
		}
		if ci.Len() != 1 {
			t.Fatalf("Len() = %d, want 1", ci.Len())
		}
		if _, ok := ci.GetByURL("/posts/" + slug + "/"); !ok {
			t.Fatalf("toRelative failed with empty baseURL")
		}
		// Remove api/ dir: reload must clear stale items.
		_ = os.RemoveAll(apiDir)
		if err := ci.LoadFromDir(out); err != nil {
			t.Fatal(err)
		}
		if ci.Len() != 0 {
			t.Fatalf("stale items retained after api/ removed: Len() = %d", ci.Len())
		}
	})
}
