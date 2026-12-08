package build

import (
	"fmt"
	"html/template"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/iannil/huan/internal/build/snapshot"
	"github.com/iannil/huan/internal/config"
	"github.com/iannil/huan/internal/content"
	tmpl "github.com/iannil/huan/internal/template"
	"github.com/iannil/huan/internal/testprop"
)

func TestProp_R2_TemplateDepsAST_SiteExpressions(t *testing.T) {
	variants := []string{
		`{{ range (.Site).RegularPages }}{{ .Title }}{{ end }}`,
		`{{ range (site).RegularPages }}{{ .Title }}{{ end }}`,
		`{{ $s := (.Site) }}{{ range $s.RegularPages }}{{ .Title }}{{ end }}`,
		`{{ define "sub" }}{{ range .RegularPages }}{{ .Title }}{{ end }}{{ end }}{{ template "sub" .Site }}`,
		`{{ block "blk" .Site }}{{ range .RegularPages }}{{ .Title }}{{ end }}{{ end }}`,
		`{{ define "partials/p.html" }}{{ range .site.RegularPages }}{{ .Title }}{{ end }}{{ end }}{{ partial "p.html" (dict "site" .Site) }}`,
	}
	testprop.Check(t, 60, func(t *testing.T, g *testprop.Gen) {
		body := testprop.Pick(g, variants)
		noise := g.Word(1, 8)
		src := fmt.Sprintf("<div class=%q>%s</div>", noise, body)
		root, err := template.New("single.html").Funcs(template.FuncMap{
			"site":    func() any { return nil },
			"dict":    func(a ...any) any { return nil },
			"partial": func(a ...any) any { return "" },
		}).Parse(src)
		if err != nil {
			t.Fatalf("parse %q: %v", src, err)
		}
		deps, _ := analyzeTemplateDeps(root)
		if deps["single.html"] != depSitePages {
			t.Fatalf("expected depSitePages for %q, got %v", body, deps["single.html"])
		}
	})
}

func TestProp_R2_CloneContextForPagination_IsolatedScratchAndRaceFree(t *testing.T) {
	testprop.Check(t, 25, func(t *testing.T, g *testprop.Gen) {
		n := g.IntRange(6, 20)
		items := make(tmpl.PageSlice, n)
		for i := range items {
			items[i] = &tmpl.Context{Title: fmt.Sprintf("P%d", i)}
		}
		home := &tmpl.Context{Kind: "home", Scratch: tmpl.NewScratch()}
		home.Scratch.Set("origin", "home")
		var wg sync.WaitGroup
		totalPages := (n + 1) / 2
		for p := 2; p <= totalPages; p++ {
			wg.Add(1)
			go func(pageNum int) {
				defer wg.Done()
				cl := CloneContextForPagination(home, items, 2, pageNum, totalPages)
				cl.Scratch.Set("page", pageNum)
				if got := cl.Scratch.Get("page"); got != pageNum {
					t.Errorf("page %d scratch polluted: got %v", pageNum, got)
				}
			}(p)
		}
		wg.Wait()
		if home.Scratch.Get("page") != nil || home.Scratch.Get("origin") != "home" {
			t.Fatalf("home Scratch mutated by pagination clones")
		}
	})
}

func TestProp_R2_IncrementalEngine_RandomEditsMatchCleanFull(t *testing.T) {
	testprop.Check(t, 12, func(t *testing.T, g *testprop.Gen) {
		siteDir := t.TempDir()
		incOut := filepath.Join(t.TempDir(), "inc")
		cleanOut := filepath.Join(t.TempDir(), "clean")
		for _, sub := range []string{"content/posts", "layouts/_default", "layouts", "static/css"} {
			if err := os.MkdirAll(filepath.Join(siteDir, sub), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		cfgYAML := "baseURL: https://example.com/\ntitle: PropSite\npaginate: 2\nai:\n  contentAPI: true\nparams:\n  mainSections:\n    - posts\n"
		_ = os.WriteFile(filepath.Join(siteDir, "huan.yaml"), []byte(cfgYAML), 0o644)
		_ = os.WriteFile(filepath.Join(siteDir, "layouts/index.html"), []byte(`<html><body>{{ range .Paginator.Pages }}<a href="{{ .RelPermalink }}">{{ .Title }}|{{ .Description }}|{{ .Summary }}</a>{{ end }}</body></html>`), 0o644)
		_ = os.WriteFile(filepath.Join(siteDir, "layouts/_default/single.html"), []byte(`<html><body><h1>{{ .Title }}</h1><p>{{ .Description }}</p><span>rt={{ .ReadingTime }}</span>{{ .Content }}</body></html>`), 0o644)
		_ = os.WriteFile(filepath.Join(siteDir, "layouts/_default/list.html"), []byte(`<html><body>{{ range .RegularPages }}<li>{{ .Title }}:{{ .Description }}</li>{{ end }}</body></html>`), 0o644)
		_ = os.WriteFile(filepath.Join(siteDir, "layouts/_default/index.searchindex.json"), []byte(`[{{ range $i, $p := .Site.RegularPages }}{{ if $i }},{{ end }}{"t":{{ $p.Title | jsonify }},"d":{{ $p.Description | jsonify }}}{{ end }}]`), 0o644)
		_ = os.WriteFile(filepath.Join(siteDir, "static/css/app.css"), []byte("body{color:#111}"), 0o644)

		tagPool := []string{"Go", "Été", "Web Dev"}
		postPaths := make([]string, 4)
		for i := range postPaths {
			p := filepath.Join(siteDir, "content/posts", fmt.Sprintf("p%d.md", i))
			postPaths[i] = p
			body := fmt.Sprintf("---\ntitle: \"Post %d\"\ndate: 2026-01-0%d\ndescription: \"desc %d\"\ntags: [%q]\n---\nIntro %d\n\n<!--more-->\n\nBody %s\n",
				i, i+1, i, tagPool[i%len(tagPool)], i, g.Word(5, 15))
			_ = os.WriteFile(p, []byte(body), 0o644)
		}

		eng := NewIncrementalEngine(Options{SourceDir: siteDir, OutputDir: incOut, Logf: func(string, ...any) {}})
		if _, err := eng.FullBuild(); err != nil {
			t.Fatalf("FullBuild: %v", err)
		}

		// Apply a randomized edit (body-only, description-only, title+summary, or batch title crossing)
		kind := g.IntRange(0, 3)
		var changed []string
		switch kind {
		case 0: // body only
			idx := g.IntRange(0, len(postPaths)-1)
			raw, _ := os.ReadFile(postPaths[idx])
			_ = os.WriteFile(postPaths[idx], []byte(string(raw)+"\nExtra "+g.Word(4, 12)+"\n"), 0o644)
			changed = []string{postPaths[idx]}
		case 1: // description only (must update search.json + lists)
			idx := g.IntRange(0, len(postPaths)-1)
			raw, _ := os.ReadFile(postPaths[idx])
			updated := strings.Replace(string(raw), fmt.Sprintf(`description: "desc %d"`, idx), fmt.Sprintf(`description: "newdesc %s"`, g.Word(3, 8)), 1)
			_ = os.WriteFile(postPaths[idx], []byte(updated), 0o644)
			changed = []string{postPaths[idx]}
		case 2: // title + summary
			idx := g.IntRange(0, len(postPaths)-1)
			raw, _ := os.ReadFile(postPaths[idx])
			updated := strings.Replace(string(raw), fmt.Sprintf(`title: "Post %d"`, idx), fmt.Sprintf(`title: "Updated %s"`, g.Word(3, 8)), 1)
			_ = os.WriteFile(postPaths[idx], []byte(updated), 0o644)
			changed = []string{postPaths[idx]}
		case 3: // batch edit 2 posts simultaneously
			for _, idx := range []int{0, 1} {
				raw, _ := os.ReadFile(postPaths[idx])
				updated := strings.Replace(string(raw), fmt.Sprintf(`title: "Post %d"`, idx), fmt.Sprintf(`title: "Batch %s"`, g.Word(3, 8)), 1)
				_ = os.WriteFile(postPaths[idx], []byte(updated), 0o644)
				changed = append(changed, postPaths[idx])
			}
		}

		if _, err := eng.Rebuild(changed); err != nil {
			t.Fatalf("Rebuild(kind=%d): %v", kind, err)
		}
		if _, err := BuildSite(Options{SourceDir: siteDir, OutputDir: cleanOut, Logf: func(string, ...any) {}}); err != nil {
			t.Fatalf("clean BuildSite: %v", err)
		}
		diff, err := snapshot.CompareTrees(incOut, cleanOut, nil)
		if err != nil {
			t.Fatalf("CompareTrees: %v", err)
		}
		if !diff.Empty() {
			t.Fatalf("incremental != clean full (kind=%d): onlyA=%v onlyB=%v diff=%v", kind, diff.OnlyInA, diff.OnlyInB, diff.Different)
		}
	})
}

func TestProp_R2_MultisiteMerge_NeverWipesSourceOrUncleanPublishDir(t *testing.T) {
	testprop.Check(t, 20, func(t *testing.T, g *testprop.Gen) {
		root := t.TempDir()
		sentinelName := "keep-" + g.ASCIIIdent(3, 8) + ".txt"
		sentinelContent := g.Word(5, 20)
		if err := os.WriteFile(filepath.Join(root, sentinelName), []byte(sentinelContent), 0o644); err != nil {
			t.Fatal(err)
		}
		stage := t.TempDir()
		_ = os.WriteFile(filepath.Join(stage, "index.html"), []byte("<html>ok</html>"), 0o644)
		specs := []languageSpec{{code: "zh-cn", isDefault: true, stagingDir: stage}}

		// Case A: OutputDir == SourceDir even with cleanPublishDir=true must NEVER wipe SourceDir.
		if err := mergeStagedLanguageOutputs(root, root, true, specs); err != nil {
			t.Fatalf("merge sameDir: %v", err)
		}
		got, err := os.ReadFile(filepath.Join(root, sentinelName))
		if err != nil || string(got) != sentinelContent {
			t.Fatalf("sentinel lost when finalDir==sourceDir: err=%v got=%q", err, got)
		}

		// Case B: cleanPublishDir=false must preserve pre-existing files in finalDir.
		pub := t.TempDir()
		_ = os.WriteFile(filepath.Join(pub, sentinelName), []byte(sentinelContent), 0o644)
		stage2 := t.TempDir()
		_ = os.WriteFile(filepath.Join(stage2, "index.html"), []byte("<html>ok2</html>"), 0o644)
		if err := mergeStagedLanguageOutputs(pub, root, false, []languageSpec{{code: "zh-cn", isDefault: true, stagingDir: stage2}}); err != nil {
			t.Fatalf("merge unclean: %v", err)
		}
		got2, err := os.ReadFile(filepath.Join(pub, sentinelName))
		if err != nil || string(got2) != sentinelContent {
			t.Fatalf("sentinel lost when cleanPublishDir=false: err=%v got=%q", err, got2)
		}
	})
}

func TestProp_R2_AvailableTranslations_ExcludesDraftsAndIncludesNeutralSections(t *testing.T) {
	testprop.Check(t, 30, func(t *testing.T, g *testprop.Gen) {
		cfg := config.Defaults()
		cfg.DefaultContentLanguage = "zh"
		cfg.Languages = map[string]config.LanguageConfig{
			"zh": {Weight: 1},
			"en": {Weight: 2, BaseURL: "/en/", NeutralSections: []string{"archive"}},
		}
		slug := g.Slug(3, 10)
		pages := []*content.Page{
			{RelPath: "posts/" + slug + ".md", Language: "zh", Draft: false},
			{RelPath: "posts/" + slug + ".md", Language: "en", Draft: true},
			{RelPath: "archive/" + slug + ".md", Language: "zh", Draft: false},
		}
		avail := availableTranslationsFromPages(pages, cfg)
		if avail["posts/"+slug+".md"]["en"] {
			t.Fatalf("draft en translation leaked into availableTranslations")
		}
		if !avail["archive/"+slug+".md"]["en"] {
			t.Fatalf("neutralSection page missing en availability")
		}
	})
}

func TestProp_R2_Stage3_MultiLangPersistentIncrementalEqualsCleanFull(t *testing.T) {
	src := t.TempDir()
	out := filepath.Join(t.TempDir(), "out")
	snapDir := filepath.Join(t.TempDir(), "snap")
	write := func(rel, data string) {
		t.Helper()
		p := filepath.Join(src, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("huan.yaml", `title: 中文站
baseURL: "https://example.com/"
publishDir: public
ai:
  contentAPI: true
languages:
  zh-cn:
    title: 中文站
    languageCode: zh-CN
    weight: 1
    default: true
  en:
    title: English Site
    languageCode: en
    baseURL: "/en/"
    weight: 2
    neutralSections: ["papers"]
`)
	write("layouts/_default/list.html", `<html><body><h1>{{ .Title }}</h1>{{ range .Pages }}<a href="{{ .RelPermalink }}">{{ .Title }}</a>{{ end }}</body></html>`)
	write("layouts/_default/single.html", `<html><body><h1>{{ .Title }}</h1><div>{{ .Content }}</div></body></html>`)
	write("content/_index.md", "---\ntitle: Home\n---\n")
	write("content/_index.en.md", "---\ntitle: Home EN\n---\n")
	write("content/posts/hello.md", "---\ntitle: 你好\ndate: 2026-01-01\n---\n摘要A\n<!--more-->\n初始正文A\n")
	write("content/posts/hello.en.md", "---\ntitle: Hello\ndate: 2026-01-01\n---\nSummaryB\n<!--more-->\nInitial body B\n")
	write("content/papers/p1.md", "---\ntitle: Paper 1\ndate: 2026-01-02\n---\nPaper sum\n<!--more-->\nNeutral body 1\n")
	write("static/css/app.css", "body{color:black}")

	hdr := snapshot.Header{ConfigHash: snapshot.Hash{1}}
	opts := Options{
		SourceDir: src, OutputDir: out, ParallelLanguages: true,
		PersistentSnapDir: snapDir, PersistentHeader: &hdr,
		Logf: func(string, ...any) {},
	}
	if _, err := BuildMultiSite(opts); err != nil {
		t.Fatalf("initial BuildMultiSite: %v", err)
	}

	assertMatchesClean := func(label string) {
		t.Helper()
		cleanOut := filepath.Join(t.TempDir(), "clean")
		if _, err := BuildMultiSite(Options{SourceDir: src, OutputDir: cleanOut, ParallelLanguages: true, Logf: func(string, ...any) {}}); err != nil {
			t.Fatalf("%s clean BuildMultiSite: %v", label, err)
		}
		if diffs, err := snapshot.CompareTrees(cleanOut, out, nil); err != nil || !diffs.Empty() {
			t.Fatalf("%s differs from clean full build: err=%v diffs=%v", label, err, diffs)
		}
	}

	// 1. No-op
	handled, res, err := TryPersistentIncremental(opts, snapDir, hdr)
	if !handled || err != nil || res.Mode != "stage3-noop" {
		t.Fatalf("noop: handled=%v mode=%q err=%v", handled, res.Mode, err)
	}

	// 2. Default-language body-only edit
	write("content/posts/hello.md", "---\ntitle: 你好\ndate: 2026-01-01\n---\n摘要A\n<!--more-->\n更新正文A2\n")
	handled, res, err = TryPersistentIncremental(opts, snapDir, hdr)
	if !handled || err != nil || res.Mode != "stage3" {
		t.Fatalf("zh body edit: handled=%v mode=%q reason=%q err=%v", handled, res.Mode, res.Reason, err)
	}
	assertMatchesClean("zh body edit")

	// 3. Non-default-language body-only edit
	write("content/posts/hello.en.md", "---\ntitle: Hello\ndate: 2026-01-01\n---\nSummaryB\n<!--more-->\nUpdated body B2\n")
	handled, res, err = TryPersistentIncremental(opts, snapDir, hdr)
	if !handled || err != nil || res.Mode != "stage3" {
		t.Fatalf("en body edit: handled=%v mode=%q reason=%q err=%v", handled, res.Mode, res.Reason, err)
	}
	assertMatchesClean("en body edit")

	// 4. Neutral-section body-only edit (affects BOTH zh-cn and en!)
	write("content/papers/p1.md", "---\ntitle: Paper 1\ndate: 2026-01-02\n---\nPaper sum\n<!--more-->\nNeutral body updated\n")
	handled, res, err = TryPersistentIncremental(opts, snapDir, hdr)
	if !handled || err != nil || res.Mode != "stage3" {
		t.Fatalf("neutral edit: handled=%v mode=%q reason=%q err=%v", handled, res.Mode, res.Reason, err)
	}
	assertMatchesClean("neutral edit")

	// 5. Static CSS edit (affects BOTH zh-cn and en!)
	write("static/css/app.css", "body{color:navy}")
	handled, res, err = TryPersistentIncremental(opts, snapDir, hdr)
	if !handled || err != nil || res.Mode != "stage3" {
		t.Fatalf("static edit: handled=%v mode=%q reason=%q err=%v", handled, res.Mode, res.Reason, err)
	}
	assertMatchesClean("static edit")

	// 6. Metadata edit must fail-closed (fallback)
	write("content/posts/hello.en.md", "---\ntitle: Hello Renamed\ndate: 2026-01-01\n---\nSummaryB\n<!--more-->\nUpdated body B2\n")
	handled, res, err = TryPersistentIncremental(opts, snapDir, hdr)
	if handled || err != nil || res.Reason != "metadata_changed" {
		t.Fatalf("metadata edit expected fallback: handled=%v reason=%q err=%v", handled, res.Reason, err)
	}
}
