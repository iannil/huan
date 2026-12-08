package config

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/iannil/huan/internal/testprop"
)

func TestProp_R2_Config_DotEnvIsolationAndMapAnyAnyRemovedKeys(t *testing.T) {
	testprop.Check(t, 30, func(t *testing.T, g *testprop.Gen) {
		varName := "HUAN_R2_ISO_" + g.FromAlphabet([]rune("ABCDEFGHIJKLMNOPQRSTUVWXYZ"), 6, 10)
		valA, valB := "A-"+g.ASCIIIdent(4, 8), "B-"+g.ASCIIIdent(4, 8)
		siteA, siteB := t.TempDir(), t.TempDir()
		_ = os.WriteFile(filepath.Join(siteA, ".env"), []byte(varName+"="+valA+"\n"), 0o644)
		_ = os.WriteFile(filepath.Join(siteA, "huan.yaml"), []byte(fmt.Sprintf("title: ${%s}\n", varName)), 0o644)
		_ = os.WriteFile(filepath.Join(siteB, ".env"), []byte(varName+"="+valB+"\n"), 0o644)
		_ = os.WriteFile(filepath.Join(siteB, "huan.yaml"), []byte(fmt.Sprintf("title: ${%s}\n", varName)), 0o644)

		cfgA, err := Load(siteA)
		if err != nil || cfgA.Title != valA {
			t.Fatalf("siteA Load: cfg=%v err=%v", cfgA, err)
		}
		cfgB, err := Load(siteB)
		if err != nil || cfgB.Title != valB {
			t.Fatalf("siteB leaked siteA .env: got %q want %q err=%v", cfgB.Title, valB, err)
		}
		if _, leaked := os.LookupEnv(varName); leaked {
			t.Fatalf("config.Load polluted global os.Environ with %s", varName)
		}

		// rejectRemovedKeys must catch removed keys inside map[any]any.
		raw := map[string]any{
			"languages": map[any]any{
				"en": map[any]any{1: "x", "skipProjectStatic": true},
			},
		}
		if err := rejectRemovedKeys(raw); err == nil {
			t.Fatalf("rejectRemovedKeys missed skipProjectStatic inside map[any]any")
		}
	})
}
