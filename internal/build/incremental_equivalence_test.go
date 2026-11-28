package build

// incremental_equivalence_test.go: the differential suite behind the central
// promise of snapshot builds. For every fixture site and every kind of edit,
// an incremental build must leave the publish directory byte-identical to a
// clean full build of the same source.

import (
	"crypto/sha256"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/iannil/huan/internal/build/snapshot"
	"github.com/iannil/huan/internal/config"
	iplugin "github.com/iannil/huan/internal/plugin"
)

// eqFixturesDir is the e2e fixture root relative to this package.
const eqFixturesDir = "../../tests/e2e/fixtures"

// eqPluginsDir is where scripts/build-plugins.sh writes the bundled .so
// plugins, relative to this package.
const eqPluginsDir = "../../release/plugins"

// eqCopySkipDirs are top-level fixture entries never copied: build output,
// snapshots and plugin binaries left behind by manual runs.
var eqCopySkipDirs = map[string]bool{"public": true, ".huan": true, ".huan-home": true, "plugins": true}

// eqSite names one fixture site and the files its scenarios edit. Paths are
// slash-separated and relative to the site root unless noted.
type eqSite struct {
	name string
	// page is a published page with title, date and tags front matter.
	page string
	// newPage is created by the add scenarios.
	newPage string
	// deletePage is removed by delete-page; deletedOut is its output file,
	// relative to the publish dir.
	deletePage string
	deletedOut string
	// renameFrom is moved to renameTo by rename-page.
	renameFrom string
	renameTo   string
	// draftPage is the page the draft toggles act on.
	draftPage string
	// bundleFrom (a.md) is moved to bundleTo (a/index.md) by page-to-bundle.
	bundleFrom string
	bundleTo   string
	// staticFile is an existing static file, or "" when the fixture has none.
	staticFile string
	// layout is a template that renders every regular page.
	layout string
	// pageOut is the output file of page, relative to the publish dir; set
	// where a check reads it.
	pageOut string
	// i18nFile holds i18nOld, which edit-i18n replaces with i18nNew; "" when
	// the site has no i18n file. dataFile, dataOld and dataNew do the same
	// for edit-data.
	i18nFile string
	i18nOld  string
	i18nNew  string
	dataFile string
	dataOld  string
	dataNew  string
	// write creates the site in a temp dir and returns it; nil copies the
	// fixture called name.
	write func(t *testing.T) string
	// only lists the scenarios run for the site; nil runs all of them.
	// The determinism check always runs.
	only map[string]bool
}

// Values of the synthetic site's i18n and data files before and after the
// edit-i18n and edit-data scenarios.
const (
	eqI18nOld = "Hello from i18n v1"
	eqI18nNew = "Hello from i18n v2"
	eqDataOld = "Motto from data v1"
	eqDataNew = "Motto from data v2"
)

var eqSites = []eqSite{
	{
		name:       "minimal",
		page:       "content/posts/hello-huan.md",
		newPage:    "content/posts/added-page.md",
		deletePage: "content/posts/hello-huan.md",
		deletedOut: "posts/hello-huan/index.html",
		renameFrom: "content/posts/hello-huan.md",
		renameTo:   "content/posts/hello-renamed.md",
		draftPage:  "content/posts/draft-post.md",
		bundleFrom: "content/about.md",
		bundleTo:   "content/about/index.md",
		staticFile: "static/logo.svg",
		layout:     "layouts/_default/single.html",
	},
	{
		// Deleting the en sidecar proves stale removal below a non-default
		// language's output dir (public/en).
		name:       "multilang",
		page:       "content/posts/hello.zh-cn.md",
		newPage:    "content/posts/added.zh-cn.md",
		deletePage: "content/posts/hello.en.md",
		deletedOut: "en/posts/hello/index.html",
		renameFrom: "content/posts/zh-only.zh-cn.md",
		renameTo:   "content/posts/zh-only-renamed.zh-cn.md",
		draftPage:  "content/posts/zh-only.zh-cn.md",
		bundleFrom: "content/posts/zh-only.zh-cn.md",
		bundleTo:   "content/posts/zh-only/index.zh-cn.md",
		staticFile: "",
		layout:     "layouts/_default/single.html",
	},
	{
		name:       "with-plugins",
		page:       "content/posts/seo-post.md",
		newPage:    "content/posts/added-page.md",
		deletePage: "content/posts/seo-post.md",
		deletedOut: "posts/seo-post/index.html",
		renameFrom: "content/posts/seo-post.md",
		renameTo:   "content/posts/seo-post-renamed.md",
		draftPage:  "content/posts/seo-post.md",
		bundleFrom: "content/posts/seo-post.md",
		bundleTo:   "content/posts/seo-post/index.md",
		staticFile: "static/logo.svg",
		layout:     "layouts/_default/single.html",
	},
	{
		// No fixture has i18n or data files; this site is written by the
		// test and its layout renders one value of each on every page.
		name:       "synthetic-i18n-data",
		page:       "content/posts/first.md",
		pageOut:    "posts/first/index.html",
		staticFile: "static/site.css",
		layout:     "layouts/_default/single.html",
		i18nFile:   "i18n/en.yaml",
		i18nOld:    eqI18nOld,
		i18nNew:    eqI18nNew,
		dataFile:   "data/site.yaml",
		dataOld:    eqDataOld,
		dataNew:    eqDataNew,
		write:      eqWriteSyntheticSite,
		only:       map[string]bool{"edit-body": true, "edit-i18n": true, "edit-data": true},
	},
}

// eqWriteSyntheticSite writes a single-language site whose single layout
// renders the i18n key "greeting" (i18n/en.yaml) and .Site.Data.site.motto
// (data/site.yaml). Single-language builds load every file in i18n/
// (pipeline.loadI18nBundle) and data files on every build.
func eqWriteSyntheticSite(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "synthetic-i18n-data")
	eqWrite(t, dir, "huan.yaml", "baseURL: http://127.0.0.1:1313/\ntitle: Equivalence synthetic site\nlanguageCode: en\npublishDir: public\n")
	eqWrite(t, dir, "i18n/en.yaml", "greeting:\n  other: \""+eqI18nOld+"\"\n")
	eqWrite(t, dir, "data/site.yaml", "motto: \""+eqDataOld+"\"\n")
	eqWrite(t, dir, "layouts/_default/single.html", "<!DOCTYPE html>\n"+
		"<html><head><meta charset=\"utf-8\"><title>{{ .Title }} - {{ .Site.Title }}</title></head>\n"+
		"<body><p class=\"greeting\">{{ i18n \"greeting\" }}</p><p class=\"motto\">{{ .Site.Data.site.motto }}</p>"+
		"<h1 id=\"page-title\">{{ .Title }}</h1><article>{{ .Content }}</article></body></html>\n")
	eqWrite(t, dir, "layouts/_default/list.html", "<!DOCTYPE html>\n"+
		"<html><head><meta charset=\"utf-8\"><title>{{ .Title }} - {{ .Site.Title }}</title></head>\n"+
		"<body><h1>{{ .Title }}</h1>{{ range .Pages }}<a class=\"post-link\" href=\"{{ .RelPermalink }}\">{{ .Title }}</a>{{ end }}</body></html>\n")
	eqWrite(t, dir, "layouts/index.html", "<!DOCTYPE html>\n"+
		"<html><head><meta charset=\"utf-8\"><title>{{ .Site.Title }}</title></head>\n"+
		"<body><h1>{{ .Site.Title }}</h1>{{ range .Site.RegularPages }}<a class=\"post-link\" href=\"{{ .RelPermalink }}\">{{ .Title }}</a>{{ end }}</body></html>\n")
	eqWrite(t, dir, "content/posts/first.md", "---\ntitle: First\ndate: 2026-08-10\ntags: [alpha]\n---\nFirst body.\n")
	eqWrite(t, dir, "content/posts/second.md", "---\ntitle: Second\ndate: 2026-08-11\ntags: [beta]\n---\nSecond body.\n")
	eqWrite(t, dir, "static/site.css", "body{}\n")
	return dir
}

// eqSiteDir returns a fresh writable copy of the site.
func eqSiteDir(t *testing.T, site eqSite) string {
	t.Helper()
	if site.write != nil {
		return site.write(t)
	}
	return eqCopySite(t, site.name)
}

// eqEdit changes the source of a site copy at dir.
type eqEdit func(t *testing.T, site eqSite, dir string)

// eqCheck runs extra assertions after a step's tree comparison.
type eqCheck func(t *testing.T, site eqSite, publishDir string, s *snapshot.Session)

// eqSkip returns a non-empty reason when a scenario does not apply to a site.
type eqSkip func(t *testing.T, site eqSite, dir string) string

// eqStep is one edit followed by a build with the expected mode and a
// comparison with a clean full build. Unless mayBeUnchanged, the edit must
// change the clean full build, so a step cannot pass vacuously.
type eqStep struct {
	name           string
	edit           eqEdit
	incremental    bool
	mayBeUnchanged bool
	check          eqCheck
}

// eqScenario is a sequence of steps on one site copy that shares one
// snapshot dir. setup runs before the first (full) build.
type eqScenario struct {
	name  string
	setup eqEdit
	skip  eqSkip
	steps []eqStep
}

// eqOne is a scenario of a single step named like the scenario.
func eqOne(name string, incremental bool, edit eqEdit) eqScenario {
	return eqScenario{name: name, steps: []eqStep{{name: name, edit: edit, incremental: incremental}}}
}

// eqSteps is a scenario of several consecutive steps.
func eqSteps(name string, steps ...eqStep) eqScenario {
	return eqScenario{name: name, steps: steps}
}

func (sc eqScenario) withSetup(f eqEdit) eqScenario {
	sc.setup = f
	return sc
}

func (sc eqScenario) withSkip(f eqSkip) eqScenario {
	sc.skip = f
	return sc
}

// withCheck adds f to the last step.
func (sc eqScenario) withCheck(f eqCheck) eqScenario {
	sc.steps[len(sc.steps)-1].check = f
	return sc
}

// allowUnchanged marks every step as one whose edit leaves the output bytes
// unchanged by design.
func (sc eqScenario) allowUnchanged() eqScenario {
	for i := range sc.steps {
		sc.steps[i].mayBeUnchanged = true
	}
	return sc
}

// eqScenarios is the scenario table of the spec's test section (task 11).
func eqScenarios() []eqScenario {
	return []eqScenario{
		eqOne("edit-body", true, eqEditBody),
		eqOne("edit-title", true, eqSetPageField("title", "改过的标题")),
		eqOne("edit-tags", true, eqSetPageField("tags", "[changed-tag]")),
		eqOne("edit-date", true, eqSetPageField("date", "2026-08-05")),
		eqOne("add-page", true, eqAddPage),
		eqOne("delete-page", true, eqDeletePage).withCheck(eqCheckDeletedOutputGone),
		eqOne("rename-page", true, eqRenamePage),
		eqOne("draft-true-to-false", true, eqSetDraft("false")).withSetup(eqSetDraft("true")),
		eqOne("draft-false-to-true", true, eqSetDraft("true")).withSetup(eqSetDraft("false")),
		eqOne("add-static", true, eqAddStatic),
		eqOne("modify-static", true, eqModifyStatic).withSkip(eqNeedStatic),
		eqOne("delete-static", true, eqDeleteStatic).withSkip(eqNeedStatic),
		eqOne("edit-layout", true, eqEditLayout),
		eqOne("edit-i18n", true, eqEditI18n).withSkip(eqNeedI18n).withCheck(eqCheckPageShows(eqI18nValues)),
		eqOne("edit-data", true, eqEditData).withSkip(eqNeedData).withCheck(eqCheckPageShows(eqDataValues)),
		// Only mtimes change: the output must stay byte-identical.
		eqOne("touch-only", true, eqTouchOnly).withCheck(eqCheckNothingWritten).allowUnchanged(),
		eqSteps("five-consecutive-edits",
			eqStep{name: "edit-body", edit: eqEditBody, incremental: true},
			eqStep{name: "add-page", edit: eqAddPage, incremental: true},
			eqStep{name: "edit-layout", edit: eqEditLayout, incremental: true},
			eqStep{name: "rename-page", edit: eqRenamePage, incremental: true},
			eqStep{name: "delete-added-page", edit: eqDeleteNewPage, incremental: true},
		),
		eqOne("edit-config", false, eqEditConfig).withCheck(eqCheckReason(snapshot.ReasonConfig)),
		// a.md and a/index.md publish the same URL, so the output may be
		// identical; the scenario is about the source path changing under it.
		eqOne("page-to-bundle", true, eqPageToBundle).allowUnchanged(),
	}
}

func TestIncrementalEqualsCleanFull(t *testing.T) {
	t.Setenv("HUAN_HOME", t.TempDir())
	for _, site := range eqSites {
		t.Run(site.name, func(t *testing.T) {
			t.Run("determinism", func(t *testing.T) { eqRunDeterminism(t, site) })
			for _, sc := range eqScenarios() {
				if site.only != nil && !site.only[sc.name] {
					continue
				}
				t.Run(sc.name, func(t *testing.T) { eqRunScenario(t, site, sc) })
			}
		})
	}
}

// eqRunDeterminism builds the unedited source twice without a session: the
// comparisons of every scenario are meaningful only if this is equal.
func eqRunDeterminism(t *testing.T, site eqSite) {
	dir := eqSiteDir(t, site)
	reg := eqRegistry(t, dir)
	first := eqCleanBuild(t, dir, reg)
	second := eqCleanBuild(t, dir, reg)
	snapAssertSameTree(t, second, first)
}

// eqRunScenario builds a fresh site copy in full, then for each step applies
// the edit, rebuilds with a new session, checks the mode and compares the
// publish dir with a clean full build of the same source. It also requires
// the edit to change that clean build (unless mayBeUnchanged) and an
// incremental build to leave some output untouched.
func eqRunScenario(t *testing.T, site eqSite, sc eqScenario) {
	dir := eqSiteDir(t, site)
	if sc.skip != nil {
		if why := sc.skip(t, site, dir); why != "" {
			t.Skip(why)
		}
	}
	reg := eqRegistry(t, dir)
	if sc.setup != nil {
		sc.setup(t, site, dir)
	}
	publishDir := eqPublishDir(t, dir)
	snapDir := t.TempDir()

	first := eqBuild(t, dir, publishDir, snapDir, reg)
	if first.Incremental() || first.Reason() != snapshot.ReasonNoSnapshot {
		t.Fatalf("first build: Incremental()=%v Reason()=%q, want a full build with reason %q",
			first.Incremental(), first.Reason(), snapshot.ReasonNoSnapshot)
	}
	before := eqCleanBuild(t, dir, reg)
	for i, step := range sc.steps {
		step.edit(t, site, dir)
		s := eqBuild(t, dir, publishDir, snapDir, reg)
		if s.Incremental() != step.incremental {
			t.Fatalf("step %d (%s): Incremental()=%v, want %v (reason %q)",
				i+1, step.name, s.Incremental(), step.incremental, s.Reason())
		}
		// No scenario rewrites every output: each leaves at least an
		// untouched page, list, feed, JSON or static file. An incremental
		// build that skipped nothing did not run with the recorder attached.
		if st := s.Stats(); step.incremental && st.Skipped == 0 {
			t.Errorf("step %d (%s): incremental build skipped no output (stats %+v)", i+1, step.name, st)
		}
		t.Logf("step %d (%s): reason=%q stats=%+v; comparing with a clean full build",
			i+1, step.name, s.Reason(), s.Stats())
		after := eqCleanBuild(t, dir, reg)
		snapAssertSameTree(t, publishDir, after)
		if !step.mayBeUnchanged {
			eqAssertChanged(t, before, after, fmt.Sprintf("step %d (%s)", i+1, step.name))
		}
		if step.check != nil {
			step.check(t, site, publishDir, s)
		}
		before = after
	}
}

// eqAssertChanged fails when the clean full builds before and after an edit
// are equal: the edit did not reach the output and the comparison with the
// incremental build would prove nothing.
func eqAssertChanged(t *testing.T, before, after, label string) {
	t.Helper()
	d, err := snapshot.CompareTrees(before, after, nil)
	if err != nil {
		t.Fatalf("%s: compare clean builds: %v", label, err)
	}
	if d.Empty() {
		t.Errorf("%s: the edit did not change the clean full build; the comparison would pass vacuously", label)
	}
}

// --- builds ---

// eqOpen opens a file-backed session whose header fingerprints the current
// bytes of huan.yaml, so a config edit changes the header.
func eqOpen(t *testing.T, srcDir, publishDir, snapDir string, reg *iplugin.Registry) *snapshot.Session {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(srcDir, "huan.yaml"))
	if err != nil {
		t.Fatalf("read huan.yaml: %v", err)
	}
	header := snapshot.Header{
		Format:     snapshot.FormatVersion,
		Executable: "incremental-equivalence-test",
		ConfigHash: snapshot.Hash(sha256.Sum256(raw)),
	}
	return snapshot.Open(snapshot.SessionOptions{
		Dir:        snapDir,
		PublishDir: publishDir,
		Header:     header,
		Blockers:   snapshot.Blockers{NonIncrementalPlugin: NonIncrementalOutputPlugin(reg)},
		Logf:       snapQuietLogf,
	})
}

// eqBuild builds srcDir into publishDir with a new session and finishes it.
// The build must succeed without page errors.
func eqBuild(t *testing.T, srcDir, publishDir, snapDir string, reg *iplugin.Registry) *snapshot.Session {
	t.Helper()
	s := eqOpen(t, srcDir, publishDir, snapDir, reg)
	if err := eqRunBuild(srcDir, publishDir, reg, s); err != nil {
		_ = s.Finish(err)
		t.Fatalf("build: %v", err)
	}
	if err := s.Finish(nil); err != nil {
		t.Fatalf("Finish: %v", err)
	}
	// Invalidate (untracked language dir, failed write or hook) leaves
	// Incremental() true but saves nothing; such a build may have run as a
	// plain full build and would match the clean build trivially.
	if s.Result() == nil {
		t.Fatalf("Finish saved no snapshot: the session was invalidated during the build (reason %q, stats %+v)",
			s.Reason(), s.Stats())
	}
	return s
}

// eqCleanBuild builds srcDir without a session into a fresh directory.
func eqCleanBuild(t *testing.T, srcDir string, reg *iplugin.Registry) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), "public")
	if err := eqRunBuild(srcDir, out, reg, nil); err != nil {
		t.Fatalf("clean full build: %v", err)
	}
	return out
}

// eqRunBuild runs BuildMultiSite for a multi-language config and BuildSite
// otherwise, with the same options for incremental and clean builds. Page
// errors count as a failed build.
func eqRunBuild(srcDir, outDir string, reg *iplugin.Registry, s *snapshot.Session) error {
	cfg, err := config.Load(srcDir)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	opts := Options{SourceDir: srcDir, OutputDir: outDir, PluginRegistry: reg, Snapshot: s, Logf: snapQuietLogf}
	if !cfg.IsMultiLanguage() {
		res, err := BuildSite(opts)
		if err == nil && res != nil && res.Errors > 0 {
			err = fmt.Errorf("%d page errors", res.Errors)
		}
		return err
	}
	res, err := BuildMultiSite(opts)
	if err != nil {
		return err
	}
	for _, lang := range res.PerLanguage {
		if lang.Result != nil && lang.Result.Errors > 0 {
			return fmt.Errorf("language %s: %d page errors", lang.Code, lang.Result.Errors)
		}
	}
	return nil
}

// eqPublishDir is the configured publish dir of the site copy at dir.
func eqPublishDir(t *testing.T, dir string) string {
	t.Helper()
	cfg := eqLoadConfig(t, dir)
	if filepath.IsAbs(cfg.PublishDir) {
		return cfg.PublishDir
	}
	return filepath.Join(dir, cfg.PublishDir)
}

func eqLoadConfig(t *testing.T, dir string) *config.Config {
	t.Helper()
	cfg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("load config of %s: %v", dir, err)
	}
	return cfg
}

// eqRegistry returns nil for a site without plugins. Otherwise it loads the
// declared .so plugins from release/plugins through the CLI's registry path
// and skips the test when one is missing or does not load.
func eqRegistry(t *testing.T, dir string) *iplugin.Registry {
	t.Helper()
	cfg := eqLoadConfig(t, dir)
	if len(cfg.Plugins) == 0 {
		return nil
	}
	pluginDir, err := filepath.Abs(eqPluginsDir)
	if err != nil {
		t.Fatalf("plugin dir: %v", err)
	}
	names := make([]string, 0, len(cfg.Plugins))
	for name := range cfg.Plugins {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		so := filepath.Join(pluginDir, iplugin.SoFileName(name))
		if _, err := os.Stat(so); err != nil {
			t.Skipf("plugin %s not available (%v); build the plugins from this source tree first: bash scripts/build-plugins.sh", so, err)
		}
	}
	reg, err := iplugin.NewRegistryFromConfig(cfg, dir, pluginDir)
	if err != nil {
		t.Fatalf("load plugins from %s: %v", pluginDir, err)
	}
	for _, name := range names {
		if _, ok := reg.Get(name); !ok {
			t.Skipf("plugin %s did not load from %s (warnings: %v); a Go plugin loads only into a test binary built from the same tree with the same flags: run bash scripts/build-plugins.sh, then go test without -race",
				name, pluginDir, reg.Warnings)
		}
	}
	return reg
}

// --- fixture files ---

// eqCopySite copies a fixture site into a temp dir and returns the copy.
func eqCopySite(t *testing.T, name string) string {
	t.Helper()
	src := filepath.Join(eqFixturesDir, name)
	dst := filepath.Join(t.TempDir(), name)
	err := filepath.WalkDir(src, func(full string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, full)
		if err != nil {
			return err
		}
		if d.IsDir() {
			if eqCopySkipDirs[filepath.ToSlash(rel)] {
				return filepath.SkipDir
			}
			return os.MkdirAll(filepath.Join(dst, rel), 0o755)
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("%s is not a regular file", full)
		}
		data, err := os.ReadFile(full)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dst, rel), data, 0o644)
	})
	if err != nil {
		t.Fatalf("copy fixture %s: %v", name, err)
	}
	return dst
}

func eqRead(t *testing.T, dir, rel string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return string(data)
}

func eqWrite(t *testing.T, dir, rel, text string) {
	t.Helper()
	writeFile(t, dir, filepath.FromSlash(rel), text)
}

func eqRemove(t *testing.T, dir, rel string) {
	t.Helper()
	if err := os.Remove(filepath.Join(dir, filepath.FromSlash(rel))); err != nil {
		t.Fatalf("remove %s: %v", rel, err)
	}
}

func eqMove(t *testing.T, dir, from, to string) {
	t.Helper()
	dst := filepath.Join(dir, filepath.FromSlash(to))
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatalf("mkdir for %s: %v", to, err)
	}
	if err := os.Rename(filepath.Join(dir, filepath.FromSlash(from)), dst); err != nil {
		t.Fatalf("move %s to %s: %v", from, to, err)
	}
}

// eqFilesUnder lists the regular files below dir/sub as slash paths relative
// to dir, in lexical order; nil when sub does not exist.
func eqFilesUnder(t *testing.T, dir, sub string) []string {
	t.Helper()
	root := filepath.Join(dir, sub)
	if _, err := os.Stat(root); os.IsNotExist(err) {
		return nil
	}
	var rels []string
	err := filepath.WalkDir(root, func(full string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		rel, err := filepath.Rel(dir, full)
		if err != nil {
			return err
		}
		rels = append(rels, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	return rels
}

// eqSetKeyLine sets the top-level "key: value" line of a YAML block,
// appending it when the key is absent.
func eqSetKeyLine(block, key, value string) string {
	lines := strings.Split(block, "\n")
	for i, line := range lines {
		if strings.HasPrefix(line, key+":") {
			lines[i] = key + ": " + value
			return strings.Join(lines, "\n")
		}
	}
	return strings.Join(append(lines, key+": "+value), "\n")
}

// eqSetFrontMatter sets key to value in the YAML front matter of the page
// at rel.
func eqSetFrontMatter(t *testing.T, dir, rel, key, value string) {
	t.Helper()
	const delim = "---\n"
	text := eqRead(t, dir, rel)
	if !strings.HasPrefix(text, delim) {
		t.Fatalf("%s: no YAML front matter", rel)
	}
	end := strings.Index(text[len(delim):], "\n"+delim)
	if end < 0 {
		t.Fatalf("%s: unterminated YAML front matter", rel)
	}
	front := text[len(delim) : len(delim)+end]
	rest := text[len(delim)+end:]
	eqWrite(t, dir, rel, delim+eqSetKeyLine(front, key, value)+rest)
}

// eqReplaceIn replaces the first occurrence of old in the file at rel.
func eqReplaceIn(t *testing.T, dir, rel, old, repl string) {
	t.Helper()
	text := eqRead(t, dir, rel)
	if !strings.Contains(text, old) {
		t.Fatalf("%s does not contain %q", rel, old)
	}
	eqWrite(t, dir, rel, strings.Replace(text, old, repl, 1))
}

// --- edits ---

func eqEditBody(t *testing.T, site eqSite, dir string) {
	t.Helper()
	eqWrite(t, dir, site.page, eqRead(t, dir, site.page)+"\n增量等价性测试追加的段落。\n")
}

func eqSetPageField(key, value string) eqEdit {
	return func(t *testing.T, site eqSite, dir string) {
		t.Helper()
		eqSetFrontMatter(t, dir, site.page, key, value)
	}
}

func eqSetDraft(value string) eqEdit {
	return func(t *testing.T, site eqSite, dir string) {
		t.Helper()
		eqSetFrontMatter(t, dir, site.draftPage, "draft", value)
	}
}

func eqAddPage(t *testing.T, site eqSite, dir string) {
	t.Helper()
	eqWrite(t, dir, site.newPage, "---\ntitle: 新增页面\ndate: 2026-08-14\ntags: [added]\n---\n新增页面的正文。\n")
}

func eqDeleteNewPage(t *testing.T, site eqSite, dir string) {
	t.Helper()
	eqRemove(t, dir, site.newPage)
}

// eqDeletePage removes site.deletePage after checking that its output exists,
// so the stale-removal check that follows is not vacuous.
func eqDeletePage(t *testing.T, site eqSite, dir string) {
	t.Helper()
	out := filepath.Join(eqPublishDir(t, dir), filepath.FromSlash(site.deletedOut))
	if _, err := os.Stat(out); err != nil {
		t.Fatalf("fixture: %s must exist before its source is deleted: %v", site.deletedOut, err)
	}
	eqRemove(t, dir, site.deletePage)
}

func eqRenamePage(t *testing.T, site eqSite, dir string) {
	t.Helper()
	eqMove(t, dir, site.renameFrom, site.renameTo)
}

func eqPageToBundle(t *testing.T, site eqSite, dir string) {
	t.Helper()
	eqMove(t, dir, site.bundleFrom, site.bundleTo)
}

// eqAddStatic adds a static file; for a fixture without static/ it is the
// first one.
func eqAddStatic(t *testing.T, site eqSite, dir string) {
	t.Helper()
	eqWrite(t, dir, "static/css/added.css", "body{color:#c33}\n")
}

// eqModifyStatic appends to the static file, which also changes its size.
func eqModifyStatic(t *testing.T, site eqSite, dir string) {
	t.Helper()
	eqWrite(t, dir, site.staticFile, eqRead(t, dir, site.staticFile)+"\n<!-- edited by the equivalence test -->\n")
}

func eqDeleteStatic(t *testing.T, site eqSite, dir string) {
	t.Helper()
	eqRemove(t, dir, site.staticFile)
}

func eqEditLayout(t *testing.T, site eqSite, dir string) {
	t.Helper()
	text := eqRead(t, dir, site.layout)
	if !strings.Contains(text, "</body>") {
		t.Fatalf("%s has no </body> to edit", site.layout)
	}
	eqWrite(t, dir, site.layout, strings.Replace(text, "</body>", "<footer>edited by the equivalence test</footer></body>", 1))
}

func eqEditI18n(t *testing.T, site eqSite, dir string) {
	t.Helper()
	eqReplaceIn(t, dir, site.i18nFile, site.i18nOld, site.i18nNew)
}

func eqEditData(t *testing.T, site eqSite, dir string) {
	t.Helper()
	eqReplaceIn(t, dir, site.dataFile, site.dataOld, site.dataNew)
}

func eqEditConfig(t *testing.T, site eqSite, dir string) {
	t.Helper()
	eqWrite(t, dir, "huan.yaml", eqSetKeyLine(eqRead(t, dir, "huan.yaml"), "title", "等价性测试改过的站点标题"))
}

// eqTouchOnly changes the mtimes of every content and layout file and of the
// static file without changing any bytes.
func eqTouchOnly(t *testing.T, site eqSite, dir string) {
	t.Helper()
	stamp := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	rels := append(eqFilesUnder(t, dir, "content"), eqFilesUnder(t, dir, "layouts")...)
	if site.staticFile != "" {
		rels = append(rels, site.staticFile)
	} else {
		t.Logf("fixture %s has no static file; touching content and layouts only", site.name)
	}
	for _, rel := range rels {
		if err := os.Chtimes(filepath.Join(dir, filepath.FromSlash(rel)), stamp, stamp); err != nil {
			t.Fatalf("touch %s: %v", rel, err)
		}
	}
}

// --- skips ---

func eqNeedStatic(t *testing.T, site eqSite, dir string) string {
	if site.staticFile == "" {
		return fmt.Sprintf("fixture %s has no static file to modify or delete (add-static covers creating the first one)", site.name)
	}
	return ""
}

func eqNeedI18n(t *testing.T, site eqSite, dir string) string {
	if site.i18nFile == "" {
		return fmt.Sprintf("fixture %s has no i18n/ file to edit (the synthetic-i18n-data site covers i18n edits)", site.name)
	}
	return ""
}

func eqNeedData(t *testing.T, site eqSite, dir string) string {
	if site.dataFile == "" {
		return fmt.Sprintf("fixture %s has no data/ file to edit (the synthetic-i18n-data site covers data edits)", site.name)
	}
	return ""
}

// --- checks ---

func eqCheckDeletedOutputGone(t *testing.T, site eqSite, publishDir string, s *snapshot.Session) {
	t.Helper()
	gone := filepath.Join(publishDir, filepath.FromSlash(site.deletedOut))
	if _, err := os.Stat(gone); !os.IsNotExist(err) {
		t.Errorf("%s must be removed by the incremental build after its source was deleted (stat err=%v, stats %+v)",
			site.deletedOut, err, s.Stats())
	}
}

func eqCheckNothingWritten(t *testing.T, site eqSite, publishDir string, s *snapshot.Session) {
	t.Helper()
	if st := s.Stats(); st.Written != 0 || st.Skipped == 0 {
		t.Errorf("touch-only build: stats %+v, want Written == 0 and Skipped > 0", st)
	}
}

func eqCheckReason(want snapshot.Reason) eqCheck {
	return func(t *testing.T, site eqSite, publishDir string, s *snapshot.Session) {
		t.Helper()
		if got := s.Reason(); got != want {
			t.Errorf("Reason() = %q, want %q", got, want)
		}
	}
}

func eqI18nValues(site eqSite) (before, after string) { return site.i18nOld, site.i18nNew }

func eqDataValues(site eqSite) (before, after string) { return site.dataOld, site.dataNew }

// eqCheckPageShows requires the incremental output of site.pageOut to render
// the edited value and no longer the old one.
func eqCheckPageShows(values func(site eqSite) (before, after string)) eqCheck {
	return func(t *testing.T, site eqSite, publishDir string, s *snapshot.Session) {
		t.Helper()
		before, after := values(site)
		page, err := os.ReadFile(filepath.Join(publishDir, filepath.FromSlash(site.pageOut)))
		if err != nil {
			t.Fatalf("read %s: %v", site.pageOut, err)
		}
		if !strings.Contains(string(page), after) || strings.Contains(string(page), before) {
			t.Errorf("%s must show %q instead of %q after the edit:\n%s", site.pageOut, after, before, page)
		}
	}
}
