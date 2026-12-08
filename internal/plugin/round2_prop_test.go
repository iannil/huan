package plugin

import (
	"slices"
	"testing"

	"github.com/iannil/huan/internal/testprop"
)

func TestProp_R2_Plugin_ReloadConfinementAndValidateConfigDeterminism(t *testing.T) {
	testprop.Check(t, 40, func(t *testing.T, g *testprop.Gen) {
		dir := t.TempDir()
		mgr := NewLifecycleManager(NewRegistry(), NewLoader(dir), nil)
		// Reload must reject paths escaping pluginDir (and never panic with nil bus).
		if err := mgr.Reload("any", "/tmp/outside-"+g.ASCIIIdent(3, 6)+".so", nil); err == nil {
			t.Fatalf("Reload accepted outside path")
		}

		// ValidateConfig must accept required bool=false, accept []string, reject mixed []any, and be deterministic.
		schema := Schema{Fields: []FieldSchema{
			{Key: "enabled", Type: "bool", Required: true},
			{Key: "items", Type: "string_slice", Required: false},
		}}
		raw := map[string]any{
			"enabled": false,
			"items":   []string{g.Word(2, 5)},
			"z_unk":   1,
			"a_unk":   2,
		}
		first := ValidateConfig("p", schema, raw)
		for _, iss := range first {
			if iss == `plugin "p": required field "enabled" is empty` {
				t.Fatalf("required bool=false rejected as empty")
			}
		}
		for i := 0; i < 5; i++ {
			again := ValidateConfig("p", schema, raw)
			if !slices.Equal(first, again) {
				t.Fatalf("ValidateConfig non-deterministic: %v vs %v", first, again)
			}
		}
		bad := ValidateConfig("p", schema, map[string]any{"enabled": true, "items": []any{123, true}})
		if len(bad) == 0 {
			t.Fatalf("ValidateConfig accepted non-string []any as string_slice")
		}
	})
}
