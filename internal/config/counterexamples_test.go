package config

import (
	"testing"
)

// Regression for C1-B: POSIX ${VAR:-default} falls back when VAR is set to empty string "".
func TestRegression_C1B_InterpolateHonorsPOSIXEmptyDefault(t *testing.T) {
	t.Setenv("HUAN_CE_EMPTY_VAR", "")
	out, err := Interpolate(map[string]any{"k": "${HUAN_CE_EMPTY_VAR:-fallback}"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out["k"] != "fallback" {
		t.Fatalf("expected 'fallback' for empty env var under :-, got %q", out["k"])
	}
}

// Regression for C1-D: map[any]any subtrees are walked and interpolated like map[string]any.
func TestRegression_C1D_InterpolateWalksMapAnyAny(t *testing.T) {
	in := map[string]any{
		"nested": map[any]any{
			404: "${HUAN_DEFINITELY_UNSET_VAR_XYZ}",
		},
	}
	if _, err := Interpolate(in); err == nil {
		t.Fatalf("expected unset env var inside map[any]any to return error")
	}
}
