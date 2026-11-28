package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/iannil/huan/internal/build/snapshot"
	"github.com/iannil/huan/internal/config"
	"github.com/iannil/huan/internal/plugin"
)

const snapshotSiteYAML = "baseURL: https://example.com/\ntitle: Snapshot Test\nlanguageCode: en\n"

// writeSnapshotSite creates a minimal buildable site: huan.yaml (base plus
// extraYAML), two layouts, two content pages and one static file. The
// publish dir is the default "docs".
func writeSnapshotSite(t *testing.T, extraYAML string) string {
	t.Helper()
	site := t.TempDir()
	files := map[string]string{
		"huan.yaml": snapshotSiteYAML + extraYAML,
		"layouts/_default/single.html": "<!DOCTYPE html><html><head><title>{{ .Title }}</title></head>\n" +
			"<body><article><h1>{{ .Title }}</h1><div class=\"body\">{{ .Content }}</div></article></body></html>\n",
		"layouts/_default/list.html": "<!DOCTYPE html><html><head><title>{{ .Title }}</title></head>\n" +
			"<body><section><h1>{{ .Title }}</h1>{{ range .Data.Pages }}<a href=\"{{ .Permalink }}\">{{ .Title }}</a>{{ end }}</section></body></html>\n",
		"content/posts/alpha.md": "---\ntitle: \"Alpha\"\ndate: 2026-07-01T00:00:00Z\n---\nAlpha body.\n",
		"content/posts/beta.md":  "---\ntitle: \"Beta\"\ndate: 2026-07-02T00:00:00Z\n---\nBeta body.\n",
		"static/robots.txt":      "User-agent: *\n",
	}
	for name, data := range files {
		writeSnapshotSiteFile(t, site, name, data)
	}
	return site
}

func writeSnapshotSiteFile(t *testing.T, site, name, data string) {
	t.Helper()
	path := filepath.Join(site, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

// snapshotTestEnv isolates a test from the user's plugins and environment.
func snapshotTestEnv(t *testing.T) {
	t.Helper()
	t.Setenv("HUAN_HOME", t.TempDir())
	t.Setenv("HUAN_PARALLEL_LANGS", "")
	t.Setenv("HUAN_STRICT_I18N", "")
}

// runSnapshotBuild runs the real build command on site with args and returns
// its stdout.
func runSnapshotBuild(t *testing.T, site string, args ...string) string {
	t.Helper()
	old := sourceDir
	defer func() { sourceDir = old }()
	sourceDir = site
	cmd := newBuildCmd()
	if err := cmd.ParseFlags(args); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	if err := cmd.RunE(cmd, nil); err != nil {
		t.Fatalf("build %v: %v\nstdout:\n%s\nstderr:\n%s", args, err, out.String(), errOut.String())
	}
	return out.String()
}

// snapshotSummary returns the "Snapshot: mode=..." line of a build's stdout.
func snapshotSummary(t *testing.T, out string) string {
	t.Helper()
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "Snapshot: mode=") {
			return line
		}
	}
	t.Fatalf("no snapshot summary line in output:\n%s", out)
	return ""
}

func assertSnapshotSummary(t *testing.T, out, want string) {
	t.Helper()
	if got := snapshotSummary(t, out); !strings.Contains(got, want) {
		t.Fatalf("summary %q does not contain %q", got, want)
	}
}

func siteSnapshotDir(site string) string {
	return snapshot.Dir(site, filepath.Join(site, "docs"))
}

func TestBuildCreatesSnapshotUnderProjectRoot(t *testing.T) {
	snapshotTestEnv(t)
	site := writeSnapshotSite(t, "")
	out := runSnapshotBuild(t, site)
	assertSnapshotSummary(t, out, "mode=full reason=no_snapshot")

	dir := siteSnapshotDir(site)
	if want := filepath.Join(site, ".huan", "snapshots", "docs"); dir != want {
		t.Fatalf("snapshot dir %q, want %q", dir, want)
	}
	snap, err := snapshot.Load(dir)
	if err != nil {
		t.Fatalf("load snapshot: %v", err)
	}
	if len(snap.Entries) == 0 {
		t.Fatal("snapshot has no entries")
	}
	if snapshot.InProgress(dir) {
		t.Fatal("in-progress marker left after a successful build")
	}
}

func TestSecondBuildIsIncremental(t *testing.T) {
	snapshotTestEnv(t)
	site := writeSnapshotSite(t, "")
	runSnapshotBuild(t, site)
	out := runSnapshotBuild(t, site)
	assertSnapshotSummary(t, out, "mode=incremental reason=- written=0")
}

func TestFullFlagForcesFull(t *testing.T) {
	snapshotTestEnv(t)
	site := writeSnapshotSite(t, "")
	runSnapshotBuild(t, site)
	out := runSnapshotBuild(t, site, "--full")
	assertSnapshotSummary(t, out, "mode=full reason=forced_full")
}

func TestNoCacheDisablesSnapshot(t *testing.T) {
	snapshotTestEnv(t)
	site := writeSnapshotSite(t, "")
	out := runSnapshotBuild(t, site, "--noCache")
	if strings.Contains(out, "Snapshot:") {
		t.Fatalf("snapshot output with --noCache:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(site, ".huan", "snapshots")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("snapshot dir created with --noCache (stat err=%v)", err)
	}
}

func TestConfigChangeForcesFull(t *testing.T) {
	snapshotTestEnv(t)
	site := writeSnapshotSite(t, "")
	runSnapshotBuild(t, site)
	writeSnapshotSiteFile(t, site, "huan.yaml", strings.Replace(snapshotSiteYAML, "Snapshot Test", "Renamed Site", 1))
	out := runSnapshotBuild(t, site)
	assertSnapshotSummary(t, out, "mode=full reason=config_changed")
}

func TestParamChangeForcesFull(t *testing.T) {
	snapshotTestEnv(t)
	site := writeSnapshotSite(t, "")
	runSnapshotBuild(t, site)
	out := runSnapshotBuild(t, site, "--buildDrafts")
	assertSnapshotSummary(t, out, "mode=full reason=params_changed")
}

func TestCleanDisabledKeepsTodayBehavior(t *testing.T) {
	snapshotTestEnv(t)
	site := writeSnapshotSite(t, "cleanPublishDir: false\n")
	keep := filepath.Join(site, "docs", "unrelated.txt")
	writeSnapshotSiteFile(t, site, "docs/unrelated.txt", "keep me")
	for i := 0; i < 2; i++ {
		out := runSnapshotBuild(t, site)
		assertSnapshotSummary(t, out, "mode=full reason=clean_disabled")
	}
	if data, err := os.ReadFile(keep); err != nil || string(data) != "keep me" {
		t.Fatalf("unrelated publish-dir file lost: data=%q err=%v", data, err)
	}
	if _, err := os.Stat(filepath.Join(site, ".huan", "snapshots")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("snapshot dir created with cleanPublishDir: false (stat err=%v)", err)
	}
}

func TestInterruptedBuildForcesFull(t *testing.T) {
	snapshotTestEnv(t)
	site := writeSnapshotSite(t, "")
	runSnapshotBuild(t, site)
	dir := siteSnapshotDir(site)
	if err := snapshot.MarkInProgress(dir); err != nil {
		t.Fatal(err)
	}
	out := runSnapshotBuild(t, site)
	assertSnapshotSummary(t, out, "mode=full reason=previous_build_incomplete")
	if snapshot.InProgress(dir) {
		t.Fatal("in-progress marker survived a successful build")
	}
}

func TestSnapshotHeaderStable(t *testing.T) {
	snapshotTestEnv(t)
	newCfg := func() *config.Config {
		cfg := config.Defaults()
		cfg.Plugins = map[string]config.PluginConfig{
			"zeta":  {Category: "static", Config: map[string]any{"b": 2, "a": "x", "c": []any{"p", "q"}}},
			"alpha": {Category: "mixed", Config: map[string]any{"nested": map[string]any{"y": 1, "x": 2}}},
		}
		return cfg
	}
	reg := plugin.NewRegistry()
	pluginsDir := t.TempDir()
	params := snapshot.Params{IncludeDrafts: true, MinifyOverride: "false"}

	h1, err := snapshotHeader(newCfg(), reg, pluginsDir, params)
	if err != nil {
		t.Fatal(err)
	}
	h2, err := snapshotHeader(newCfg(), reg, pluginsDir, params)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(h1, h2) {
		t.Fatalf("header not stable:\n%+v\n%+v", h1, h2)
	}
	if h1.Format != snapshot.FormatVersion || h1.Executable == "" || h1.Params != params {
		t.Fatalf("unexpected header %+v", h1)
	}

	changed := newCfg()
	changed.Plugins["zeta"].Config["b"] = 3
	h3, err := snapshotHeader(changed, reg, pluginsDir, params)
	if err != nil {
		t.Fatal(err)
	}
	if h3.ConfigHash == h1.ConfigHash {
		t.Fatal("plugin config change did not change ConfigHash")
	}
}
