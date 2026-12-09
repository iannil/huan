package admin

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/iannil/huan/internal/testprop"
	"gopkg.in/yaml.v3"
)

// TestProp_R4_Admin_ConfineToRootBlocksIndirectDanglingSymlinks locks R4-C1:
// confineToRoot must reject indirect dangling symlinks (a -> escape/new.png where escape -> /outside).
func TestProp_R4_Admin_ConfineToRootBlocksIndirectDanglingSymlinks(t *testing.T) {
	testprop.Check(t, 12, func(t *testing.T, g *testprop.Gen) {
		root := t.TempDir()
		staticDir := filepath.Join(root, "static")
		outside := filepath.Join(root, "outside")
		if err := os.MkdirAll(staticDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(outside, 0o755); err != nil {
			t.Fatal(err)
		}
		escName := "esc-" + g.Ident(5)
		linkName := g.Ident(5) + ".png"
		if err := os.Symlink(outside, filepath.Join(staticDir, escName)); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}
		if err := os.Symlink(filepath.Join(escName, "pwn.png"), filepath.Join(staticDir, linkName)); err != nil {
			t.Fatal(err)
		}
		if got, err := confineToRoot(staticDir, linkName, false); err == nil {
			t.Fatalf("indirect dangling symlink %s should be rejected, got %q", linkName, got)
		}
	})
}

// TestProp_R4_Admin_SetScalarFieldConvertsNonMappingIntermediates locks R4-C10:
// setScalarField must convert null/scalar/sequence intermediate nodes to MappingNode
// so encoding the resulting YAML always succeeds and round-trips cleanly.
func TestProp_R4_Admin_SetScalarFieldConvertsNonMappingIntermediates(t *testing.T) {
	testprop.Check(t, 12, func(t *testing.T, g *testprop.Gen) {
		cases := []string{
			"title: Site\nparams:\n",
			"title: Site\nparams: null\n",
			"title: Site\nparams: scalar\n",
			"title: Site\nparams: [a, b]\n",
		}
		raw := cases[g.Intn(len(cases))]
		var doc yaml.Node
		if err := yaml.Unmarshal([]byte(raw), &doc); err != nil {
			t.Fatal(err)
		}
		val := g.Ident(8)
		setScalarField(doc.Content[0], val, "params", "subTitle")
		out, err := yaml.Marshal(&doc)
		if err != nil {
			t.Fatalf("yaml.Marshal failed after setScalarField: %v", err)
		}
		var parsed struct {
			Params struct {
				SubTitle string `yaml:"subTitle"`
			} `yaml:"params"`
		}
		if err := yaml.Unmarshal(out, &parsed); err != nil || parsed.Params.SubTitle != val {
			t.Fatalf("round-trip failed: err=%v got=%q want=%q\nyaml:\n%s", err, parsed.Params.SubTitle, val, string(out))
		}
	})
}
