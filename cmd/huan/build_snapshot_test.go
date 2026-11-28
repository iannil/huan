package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/iannil/huan/internal/build/snapshot"
	"github.com/iannil/huan/internal/config"
	"github.com/iannil/huan/internal/observability"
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
// its stdout; the build must succeed.
func runSnapshotBuild(t *testing.T, site string, args ...string) string {
	t.Helper()
	out, errOut, err := runSnapshotBuildResult(t, site, args...)
	if err != nil {
		t.Fatalf("build %v: %v\nstdout:\n%s\nstderr:\n%s", args, err, out, errOut)
	}
	return out
}

// runSnapshotBuildResult runs the real build command on site with args and
// returns its stdout, stderr and error.
func runSnapshotBuildResult(t *testing.T, site string, args ...string) (stdout, stderr string, err error) {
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
	err = cmd.RunE(cmd, nil)
	return out.String(), errOut.String(), err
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

func TestSnapshotPluginIDsFailClosed(t *testing.T) {
	snapshotTestEnv(t)
	cfg := config.Defaults()
	pluginsDir := t.TempDir()
	params := snapshot.Params{}

	// A plugin whose .so is found by its conventional file name is
	// identified by the file's content hash.
	soBytes := []byte("fake shared object")
	if err := os.WriteFile(filepath.Join(pluginsDir, "my-plugin.so"), soBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	reg := plugin.NewRegistry()
	if err := reg.Register(&stubPlainPlugin{name: "my_plugin"}); err != nil {
		t.Fatal(err)
	}
	h, err := snapshotHeader(cfg, reg, pluginsDir, params)
	if err != nil {
		t.Fatalf("resolvable plugin: %v", err)
	}
	sum := sha256.Sum256(soBytes)
	want := []snapshot.PluginID{{Name: "my_plugin", Hash: hex.EncodeToString(sum[:])}}
	if !reflect.DeepEqual(h.Plugins, want) {
		t.Fatalf("plugins %+v, want %+v", h.Plugins, want)
	}

	// A plugin whose .so cannot be found must not be fingerprinted at all.
	if err := reg.Register(&stubPlainPlugin{name: "myPlugin"}); err != nil {
		t.Fatal(err)
	}
	if _, err := snapshotHeader(cfg, reg, pluginsDir, params); err == nil || !strings.Contains(err.Error(), `"myPlugin"`) {
		t.Fatalf("unresolvable plugin: err=%v, want an error naming the plugin", err)
	}
}

func TestPanicDuringBuildKeepsMarker(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "snapshot")
	session := snapshot.Open(snapshot.SessionOptions{Dir: dir, PublishDir: t.TempDir()})
	if session.Disabled() || !snapshot.InProgress(dir) {
		t.Fatalf("session not recording (reason %q)", session.Reason())
	}
	cmd := newBuildCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	bs := &buildSnapshot{cmd: cmd, session: session, logger: observability.NewLoggerWithWriter("", io.Discard)}

	var buildErr error
	recovered := func() (r any) {
		defer func() { r = recover() }()
		defer finishSnapshot(bs, &buildErr)
		panic("boom")
	}()
	if recovered != "boom" {
		t.Fatalf("panic not re-raised: recovered %v", recovered)
	}
	if !snapshot.InProgress(dir) {
		t.Fatal("in-progress marker cleared by a panicking build")
	}
	if _, err := snapshot.Load(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("snapshot saved by a panicking build (load err=%v)", err)
	}
	if strings.Contains(out.String(), "Snapshot:") {
		t.Fatalf("summary printed for a panicking build: %s", out.String())
	}
}

func TestFailedBuildKeepsMarker(t *testing.T) {
	snapshotTestEnv(t)
	site := writeSnapshotSite(t, "")
	runSnapshotBuild(t, site)
	dir := siteSnapshotDir(site)

	broken := filepath.Join(site, "content", "broken.md")
	writeSnapshotSiteFile(t, site, "content/broken.md", "---\ntitle: [\n---\nBroken")
	out, _, err := runSnapshotBuildResult(t, site)
	if err == nil {
		t.Fatal("expected invalid content error")
	}
	if strings.Contains(out, "Snapshot: mode=") {
		t.Fatalf("summary printed for a failed build:\n%s", out)
	}
	if !snapshot.InProgress(dir) {
		t.Fatal("in-progress marker cleared by a failed build")
	}

	if err := os.Remove(broken); err != nil {
		t.Fatal(err)
	}
	out = runSnapshotBuild(t, site)
	assertSnapshotSummary(t, out, "mode=full reason=previous_build_incomplete")
}
