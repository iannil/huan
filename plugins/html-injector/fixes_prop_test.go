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
func TestProp_HTMLInjectorInitNoPanicAndRecursiveScan(t *testing.T) {
	r := rand.New(rand.NewPCG(0x471101, 0x3333))
	for trial := 0; trial < 20; trial++ {
		marker := fmt.Sprintf("<!--prop-%d-%d-->", trial, r.IntN(10000))
		raw, err := InitPlugin(map[string]any{
			"head": []any{marker},
		})
		if err != nil {
			t.Fatalf("InitPlugin: %v", err)
		}
		p := raw.(*HTMLInjector)

		outDir := t.TempDir()
		depth := 1 + r.IntN(4)
		parts := []string{outDir}
		for d := 0; d < depth; d++ {
			parts = append(parts, fmt.Sprintf("lvl%d", d))
		}
		dir := filepath.Join(parts...)
		_ = os.MkdirAll(dir, 0o755)
		file := filepath.Join(dir, "index.html")
		_ = os.WriteFile(file, []byte("<html><head><title>T</title></head><body>Hi</body></html>"), 0o644)

		if err := p.OnOutputWritten(context.Background(), outDir); err != nil {
			t.Fatalf("OnOutputWritten depth=%d: %v", depth, err)
		}
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(data), marker) {
			t.Fatalf("recursive scan missed depth=%d file %s", depth, file)
		}
	}
}
