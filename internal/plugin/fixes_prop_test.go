package plugin

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iannil/huan/internal/testprop"
)

// Property for fix commits: 735769d, 975991f, d1a4e88, 89d6c87, f071661.
func TestProp_PluginLoaderPrecedenceAndConfigValidation(t *testing.T) {
	testprop.Check(t, 50, func(t *testing.T, g *testprop.Gen) {
		home := t.TempDir()
		proj := t.TempDir()
		t.Setenv("HUAN_HOME", home)

		homePlugins := filepath.Join(home, "plugins")
		projPlugins := filepath.Join(proj, "plugins")
		_ = os.MkdirAll(homePlugins, 0o755)
		_ = os.MkdirAll(projPlugins, 0o755)

		rawName := g.ASCIIIdent(3, 6) + "_" + g.ASCIIIdent(3, 6)
		soFile := SoFileName(rawName)
		// SoFileName always replaces '_' with '-' and appends ".so".
		if strings.Contains(soFile, "_") || !strings.HasSuffix(soFile, ".so") {
			t.Fatalf("SoFileName(%q) = %q invalid", rawName, soFile)
		}

		homePath := filepath.Join(homePlugins, soFile)
		projPath := filepath.Join(projPlugins, soFile)
		inHome := g.Bool()
		inProj := g.Bool()
		if inHome {
			_ = os.WriteFile(homePath, []byte("home"), 0o644)
		}
		if inProj {
			_ = os.WriteFile(projPath, []byte("proj"), 0o644)
		}

		// Property 1 (735769d, 975991f, d1a4e88): $HUAN_HOME/plugins always wins over project plugins.
		loader := NewLoader(projPlugins)
		got := loader.Resolve(soFile)
		switch {
		case inHome:
			if got != homePath {
				t.Fatalf("Resolve(%q) = %q, want $HUAN_HOME/plugins path %q", soFile, got, homePath)
			}
		case inProj:
			if got != projPath {
				t.Fatalf("Resolve(%q) = %q, want project path %q", soFile, got, projPath)
			}
		default:
			if got != "" {
				t.Fatalf("Resolve(%q) = %q, want empty", soFile, got)
			}
		}

		// Property 2 (89d6c87): ValidateConfig always rejects missing required string fields
		// and wrong types, and accepts valid typed configs.
		schema := Schema{
			Fields: []FieldSchema{
				{Key: "endpoint", Type: "string", Required: true},
				{Key: "retries", Type: "int", Required: false},
			},
		}
		if errs := ValidateConfig(rawName, schema, map[string]any{}); len(errs) == 0 {
			t.Fatalf("ValidateConfig failed to flag missing required field")
		}
		if errs := ValidateConfig(rawName, schema, map[string]any{
			"endpoint": "https://example.com/" + g.ASCIIIdent(3, 6),
			"retries":  g.IntRange(1, 10),
		}); len(errs) != 0 {
			t.Fatalf("ValidateConfig rejected valid config: %v", errs)
		}
		if errs := ValidateConfig(rawName, schema, map[string]any{
			"endpoint": g.IntRange(1, 100), // wrong type
		}); len(errs) == 0 {
			t.Fatalf("ValidateConfig failed to flag wrong field type")
		}
	})
}
