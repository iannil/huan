package main

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Property for fix commits: 73100ef (InitPlugin initializes logf via New, no nil-logf panic),
// ef7e96f (recursive WalkDir scans HTML at arbitrary depth).
func TestProp_SEOInjectorInitNoPanicAndRecursiveScan(t *testing.T) {
	r := rand.New(rand.NewPCG(0x5e0101, 0x4444))
	for trial := 0; trial < 20; trial++ {
		raw, err := InitPlugin(map[string]any{
			"injectOG":      true,
			"injectTwitter": true,
		})
		if err != nil {
			t.Fatalf("InitPlugin: %v", err)
		}
		p := raw.(*SEOInjector)

		outDir := t.TempDir()
		depth := 1 + r.IntN(4)
		parts := []string{outDir}
		for d := 0; d < depth; d++ {
			parts = append(parts, fmt.Sprintf("sec%d", d))
		}
		dir := filepath.Join(parts...)
		_ = os.MkdirAll(dir, 0o755)
		file := filepath.Join(dir, "index.html")
		_ = os.WriteFile(file, []byte("<html><head><title>PropPage</title></head><body><p>Body text</p></body></html>"), 0o644)

		if err := p.OnOutputWritten(context.Background(), outDir); err != nil {
			t.Fatalf("OnOutputWritten depth=%d: %v", depth, err)
		}
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(data), `og:title`) {
			t.Fatalf("recursive SEO scan missed depth=%d file %s", depth, file)
		}
	}
}
