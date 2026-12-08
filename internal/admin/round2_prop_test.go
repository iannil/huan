package admin

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/iannil/huan/internal/testprop"
)

func TestProp_R2_Admin_ConfineToRootBlocksDanglingSymlinksAndAllowsNewRoot(t *testing.T) {
	testprop.Check(t, 40, func(t *testing.T, g *testprop.Gen) {
		base := t.TempDir()
		root := filepath.Join(base, "static")
		outside := filepath.Join(base, "outside-"+g.ASCIIIdent(3, 6)+".png")

		// Non-existent root must still accept legitimate relative paths (no false 403).
		rel := g.ASCIIIdent(3, 8) + ".png"
		if _, err := confineToRoot(root, rel, false); err != nil {
			t.Fatalf("confineToRoot failed on non-existent root for valid rel %q: %v", rel, err)
		}
		if err := os.MkdirAll(root, 0o755); err != nil {
			t.Fatal(err)
		}

		// Dangling symlink inside root pointing outside must ALWAYS be rejected.
		dangling := "dang-" + g.ASCIIIdent(3, 6) + ".png"
		if err := os.Symlink(outside, filepath.Join(root, dangling)); err != nil {
			t.Fatal(err)
		}
		if _, err := confineToRoot(root, dangling, false); err == nil {
			t.Fatalf("confineToRoot allowed dangling symlink %q -> %q", dangling, outside)
		}

		// Traversal must always fail.
		if _, err := confineToRoot(root, "../"+g.ASCIIIdent(3, 6)+".md", false); err == nil {
			t.Fatalf("confineToRoot allowed traversal")
		}
	})
}

func TestProp_R2_Admin_UpdateSettingsInsertsMissingKeysAtomically(t *testing.T) {
	testprop.Check(t, 25, func(t *testing.T, g *testprop.Gen) {
		dir := t.TempDir()
		initial := testprop.Pick(g, []string{
			"# comment only\n",
			"baseURL: https://example.com/\n",
			"title: Old\n",
		})
		if err := os.WriteFile(filepath.Join(dir, "huan.yaml"), []byte(initial), 0o644); err != nil {
			t.Fatal(err)
		}
		wantTitle := "Title-" + g.Word(3, 10)
		wantDesc := "Desc-" + g.Word(3, 10)
		wantPag := g.IntRange(5, 50)
		s := &SiteSettings{
			Title: wantTitle, Paginate: wantPag, SummaryLen: 120,
		}
		s.Params.Description = wantDesc
		if err := updateSettings(dir, s); err != nil {
			t.Fatalf("updateSettings: %v", err)
		}
		loaded, err := readSettings(dir)
		if err != nil {
			t.Fatalf("readSettings: %v", err)
		}
		if loaded.Title != wantTitle || loaded.Paginate != wantPag || loaded.Params.Description != wantDesc {
			t.Fatalf("settings lost on update: got %+v, want title=%q pag=%d desc=%q", loaded, wantTitle, wantPag, wantDesc)
		}
	})
}
