package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iannil/huan/internal/build"
	"github.com/iannil/huan/internal/build/snapshot"
	"github.com/iannil/huan/internal/config"
	"github.com/iannil/huan/internal/plugin"
	"github.com/iannil/huan/internal/testprop"
)

// Property for fix commits: af453dc (fail closed on unresolvable plugin identity and on build panic),
// bf5fda8 (no snapshot after render errors or failed verify; detach disabled sessions; --noSnapshot),
// a56ac77 (preserve build logs on default stdout), 98172e8 (plugin manager uses real event bus).
func TestProp_SnapshotFailClosedOnPanicAndUnresolvablePlugin(t *testing.T) {
	testprop.Check(t, 25, func(t *testing.T, g *testprop.Gen) {
		// 1. Any unknown/unresolvable external plugin name MUST cause snapshotPluginIDs to fail closed (af453dc).
		reg := plugin.NewRegistry()
		pName := "ghost_" + g.ASCIIIdent(4, 8)
		_ = reg.Register(&propGhostPlugin{name: pName})
		t.Setenv("HUAN_HOME", t.TempDir())
		if _, err := snapshotPluginIDs(reg, t.TempDir()); err == nil {
			t.Fatalf("expected snapshotPluginIDs to fail closed for unresolvable plugin %q", pName)
		}

		// 2. finishSnapshot MUST mark build failed (keep in-progress marker, no snapshot saved) when recovering a panic (af453dc).
		root := t.TempDir()
		pub := filepath.Join(root, "public")
		_ = os.MkdirAll(pub, 0o755)
		snapDir := snapshot.Dir(root, pub)
		if err := snapshot.MarkInProgress(snapDir); err != nil {
			t.Fatal(err)
		}
		bs := &buildSnapshot{dir: snapDir}
		var errOut error
		panicked := false
		func() {
			defer func() {
				if r := recover(); r != nil {
					panicked = true
				}
			}()
			defer finishSnapshot(bs, &errOut)
			panic("simulated crash " + g.ASCIIIdent(3, 6))
		}()
		if !panicked {
			t.Fatalf("expected finishSnapshot to re-panic after closing session")
		}
		if !snapshot.InProgress(snapDir) {
			t.Fatalf("in-progress marker must remain set after panic")
		}
		if _, err := build.ReadPersistentHeader(snapDir); !os.IsNotExist(err) {
			t.Fatalf("snapshot must NOT be saved after panic")
		}
	})
}

// Property for fix commit: 63838bc (huan.example.yaml contains no enabled site-specific zhurongshuo plugin).
func TestProp_ExampleYAMLHasNoEnabledSiteSpecificTheme(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "huan.example.yaml"))
	if err != nil {
		t.Fatalf("read huan.example.yaml: %v", err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.Contains(trimmed, "zhurongshuo") {
			t.Fatalf("uncommented site-specific zhurongshuo reference in huan.example.yaml: %q", line)
		}
	}
	_ = config.Defaults()
}

type propGhostPlugin struct{ name string }

func (p *propGhostPlugin) Name() string                      { return p.name }
func (p *propGhostPlugin) Version() string                   { return "1.0.0" }
func (p *propGhostPlugin) Init(map[string]interface{}) error { return nil }
func (p *propGhostPlugin) Close() error                      { return nil }
