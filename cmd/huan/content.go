package main

import (
	"bytes"
	"encoding/csv"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/iannil/huan/internal/config"
	"github.com/iannil/huan/internal/content"
	"github.com/iannil/huan/internal/i18n"
	pkgplugin "github.com/iannil/huan/pkg/plugin"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

var (
	partNumberRE = regexp.MustCompile(`\d+`)
	replaceRE    = regexp.MustCompile(`{{\s*replace\s+(\S+)\s+"([^"]*)"\s+"([^"]*)"\s*\|\s*title\s*}}`)
	imageExts    = map[string]bool{".jpg": true, ".jpeg": true, ".png": true, ".gif": true, ".webp": true, ".avif": true, ".bmp": true, ".svg": true}
)

func listMarkdownFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".md") && e.Name() != "_index.md" {
			names = append(names, e.Name())
		}
	}
	return names, nil
}

func extractTitle(mdPath, fallbackTitle string) string {
	if data, err := os.ReadFile(mdPath); err == nil {
		if fm, _, err := content.ParseFrontmatter(data); err == nil {
			if t, ok := fm["title"].(string); ok && t != "" {
				return t
			}
		}
	}
	return fallbackTitle
}

// --- toc ---

func newTocCmd() *cobra.Command {
	return newCmd("toc", "Generate table-of-contents markdown for books/practices/products", cobra.NoArgs, func(*cobra.Command, []string) error {
		cfg, err := config.Load(sourceDir)
		if err != nil {
			return err
		}
		outDir := resolvePath(sourceDir, fallback(cfg.TocDir, "toc"))
		if err := os.MkdirAll(outDir, 0o755); err != nil {
			return fmt.Errorf("create toc dir: %w", err)
		}
		for _, kind := range []string{"books", "practices", "products"} {
			md, err := generateToc(sourceDir, kind)
			if err != nil {
				return err
			}
			p := filepath.Join(outDir, kind+"-toc.md")
			if err := os.WriteFile(p, []byte(md), 0o644); err != nil {
				return err
			}
			fmt.Printf("  ✓ %s\n", p)
		}
		return nil
	})
}

func generateToc(srcDir, kind string) (string, error) {
	if kind == "products" {
		dir := filepath.Join(srcDir, "content", "products")
		names, err := listMarkdownFiles(dir)
		if err != nil {
			return "# 产品目录\n\n*未找到产品数据*\n", nil
		}
		sort.Strings(names)
		var sb strings.Builder
		sb.WriteString("# 产品目录\n\n")
		for _, n := range names {
			fmt.Fprintf(&sb, "- %s\n", extractTitle(filepath.Join(dir, n), strings.TrimSuffix(n, ".md")))
		}
		return sb.String(), nil
	}
	yamlPath := filepath.Join(srcDir, "data", kind+".yaml")
	data, err := os.ReadFile(yamlPath)
	if err != nil {
		return fmt.Sprintf("# %s目录\n\n*未找到%s数据*\n", kind, kind), nil
	}
	type item struct {
		Slug  string `yaml:"slug"`
		Title string `yaml:"title"`
	}
	var c struct {
		Collection []struct {
			Volume    string `yaml:"volume"`
			Season    string `yaml:"season"`
			Books     []item `yaml:"books"`
			Practices []item `yaml:"practices"`
		} `yaml:"collection"`
		PartTitles map[string]map[string]string `yaml:"part_titles"`
	}
	if err := yaml.Unmarshal(data, &c); err != nil {
		return "", fmt.Errorf("parse %s: %w", yamlPath, err)
	}
	titleCn, dirPrefix := "书籍目录", "volume"
	if kind == "practices" {
		titleCn, dirPrefix = "实践目录", "season"
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "# %s\n\n", titleCn)
	for i, vol := range c.Collection {
		volDir := filepath.Join(srcDir, "content", kind, fmt.Sprintf("%s-%d", dirPrefix, i+1))
		fmt.Fprintf(&sb, "## %s\n\n", fallback(vol.Volume, vol.Season))
		entries := vol.Books
		if kind == "practices" {
			entries = vol.Practices
		}
		for _, e := range entries {
			fmt.Fprintf(&sb, "### %s\n\n", e.Title)
			entryDir := filepath.Join(volDir, e.Slug)
			if _, err := os.Stat(entryDir); os.IsNotExist(err) {
				sb.WriteString("*内容待添加*\n\n")
				continue
			}
			writeBookToc(&sb, entryDir, e.Slug, c.PartTitles)
		}
	}
	return strings.TrimSuffix(sb.String(), "\n"), nil
}

func writeBookToc(sb *strings.Builder, entryDir, slug string, partTitles map[string]map[string]string) {
	items, err := os.ReadDir(entryDir)
	if err != nil {
		return
	}
	var intros, outros, partDirs []string
	for _, item := range items {
		name := item.Name()
		if item.IsDir() {
			if strings.HasPrefix(name, "part-") {
				partDirs = append(partDirs, name)
			}
		} else if strings.HasSuffix(name, ".md") && name != "_index.md" {
			base := strings.TrimSuffix(name, ".md")
			switch base {
			case "introduction":
				intros = append(intros, extractTitle(filepath.Join(entryDir, name), base))
			case "epilogue", "appendix":
				outros = append(outros, extractTitle(filepath.Join(entryDir, name), base))
			}
		}
	}
	sort.Strings(partDirs)
	for _, t := range intros {
		fmt.Fprintf(sb, "- %s\n", t)
	}
	if len(intros) > 0 {
		sb.WriteString("\n")
	}
	rank := map[string]int{"introduction": -1, "epilogue": 1, "appendix": 1}
	for _, partDir := range partDirs {
		partPath := filepath.Join(entryDir, partDir)
		files, _ := listMarkdownFiles(partPath)
		if len(files) == 0 {
			continue
		}
		sort.SliceStable(files, func(i, j int) bool {
			a, b := strings.TrimSuffix(files[i], ".md"), strings.TrimSuffix(files[j], ".md")
			if rank[a] != rank[b] {
				return rank[a] < rank[b]
			}
			na, _ := strconv.Atoi(partNumberRE.FindString(a))
			nb, _ := strconv.Atoi(partNumberRE.FindString(b))
			if na != nb {
				return na < nb
			}
			return a < b
		})
		fmt.Fprintf(sb, "#### %s\n\n", fallback(partTitles[slug][partDir], partDir))
		for _, fn := range files {
			fmt.Fprintf(sb, "- %s\n", extractTitle(filepath.Join(partPath, fn), strings.TrimSuffix(fn, ".md")))
		}
		sb.WriteString("\n")
	}
	for _, t := range outros {
		fmt.Fprintf(sb, "- %s\n", t)
	}
	sb.WriteString("\n")
}

// --- export ---

func newExportCmd() *cobra.Command {
	csvCmd := newCmd("csv", "Export content/posts/*.md to a CSV archive", cobra.NoArgs, runExport)
	cmd := newCmd("export", "Export content (default: posts CSV archive; 'ebook' for ebook formats)", cobra.NoArgs, runExport, csvCmd, newExportEbookCmd())
	for _, c := range []*cobra.Command{cmd, csvCmd} {
		c.Flags().String("output-dir", "archive", "CSV output directory (relative to source, or absolute); defaults to csvOutputDir in huan.yaml")
		c.Flags().String("filename-prefix", "posts-", "literal CSV filename prefix (non-empty, without path separators)")
	}
	return cmd
}

func newExportEbookCmd() *cobra.Command {
	cmd := newCmd("ebook", "Export books/practices to ebook formats (epub/pdf/docx) via an exporter plugin", cobra.NoArgs, func(cmd *cobra.Command, _ []string) error {
		cfg, err := config.Load(sourceDir)
		if err != nil {
			return fmt.Errorf("load config: %w", err)
		}
		exporter, err := findCapabilityPlugin[pkgplugin.Exporter](cfg, flagStr(cmd, "plugin-dir"), "plugin.Exporter", "exporter", "an exporter")
		if err != nil {
			return err
		}
		res, err := exporter.Export(cmdCtx(cmd), pkgplugin.ExportRequest{
			SourceDir: sourceDir, Type: flagStr(cmd, "type"), Format: flagStr(cmd, "format"),
			Level: normalizeExportLevel(flagStr(cmd, "level")), Slug: flagStr(cmd, "slug"),
			Volume: flagInt(cmd, "volume"), Force: flagBool(cmd, "force"), Jobs: flagInt(cmd, "jobs"),
		})
		if err != nil {
			return err
		}
		fmt.Printf("export ebook: %d ok, %d failed, %d skipped, %d warnings\n", len(res.Succeeded), len(res.Failed), len(res.Skipped), len(res.Warnings))
		for _, f := range res.Failed {
			fmt.Printf("  failed: %s: %s\n", f.Item.Path, f.Err)
		}
		for _, w := range res.Warnings {
			fmt.Printf("  warning: %s\n", w)
		}
		if len(res.Failed) > 0 {
			return fmt.Errorf("%d item(s) failed", len(res.Failed))
		}
		return nil
	})
	f := cmd.Flags()
	f.String("type", "all", "content type filter: books, practices, all")
	f.String("format", "all", "output format filter: epub, pdf, docx, all")
	f.String("level", "all", "granularity filter: individual, volumes (alias: seasons), complete, all")
	f.String("slug", "", "restrict to a single book/practice slug")
	f.Int("volume", 0, "restrict to one volume/season number, 1-based (0 = all)")
	f.Bool("force", false, "regenerate even when the manifest hash matches")
	f.Int("jobs", 0, "parallelism for per-book generation (0 = NumCPU-1)")
	f.String("plugin-dir", "", "directory containing .so plugin files (default: <source>/plugins)")
	return cmd
}

func normalizeExportLevel(level string) string {
	if level == "seasons" {
		return "volumes"
	}
	return level
}

func runExport(cmd *cobra.Command, _ []string) error {
	prefix := flagStr(cmd, "filename-prefix")
	if strings.TrimSpace(prefix) == "" || strings.ContainsAny(prefix, "/\\\x00") {
		return fmt.Errorf("filename-prefix must be non-empty and contain no path separators or NUL")
	}
	postsDir, outputDir := filepath.Join(sourceDir, "content", "posts"), flagStr(cmd, "output-dir")
	if !cmd.Flags().Changed("output-dir") {
		if cfg, err := config.Load(sourceDir); err == nil {
			outputDir = fallback(strings.TrimSpace(cfg.CsvOutputDir), outputDir)
		}
	}
	outputDir = resolvePath(sourceDir, outputDir)
	if _, err := os.Stat(postsDir); os.IsNotExist(err) {
		return fmt.Errorf("posts directory does not exist: %s", postsDir)
	}
	if err := os.MkdirAll(outputDir, 0o755); err != nil {
		return fmt.Errorf("create output dir: %w", err)
	}
	var rows [][]string
	if err := filepath.Walk(postsDir, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(p, ".md") {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		fm, body, err := content.ParseFrontmatter(data)
		if err != nil {
			return nil
		}
		date, _ := fm["date"].(string)
		if date == "" {
			if t, ok := fm["date"].(time.Time); ok {
				date = t.Format(time.RFC3339)
			}
		}
		for _, old := range []string{"\n", "\r", "> ", "*", "<!--more-->"} {
			body = strings.ReplaceAll(body, old, "")
		}
		if body = strings.TrimSpace(body); date != "" && body != "" {
			rows = append(rows, []string{date, body})
		}
		return nil
	}); err != nil {
		return err
	}
	if len(rows) == 0 {
		fmt.Println("export: no eligible posts found")
		return nil
	}
	coll := i18n.BuildCollator("zh-cn")
	sort.SliceStable(rows, func(i, j int) bool {
		return coll.CompareString(rows[i][0]+","+rows[i][1], rows[j][0]+","+rows[j][1]) > 0
	})
	csvName := prefix + time.Now().Format("20060102") + ".csv"
	csvPath := filepath.Join(outputDir, csvName)
	var buf bytes.Buffer
	buf.Write([]byte{0xEF, 0xBB, 0xBF})
	_ = csv.NewWriter(&buf).WriteAll(rows)
	if err := os.WriteFile(csvPath, buf.Bytes(), 0o644); err != nil {
		return err
	}
	pattern := regexp.MustCompile(`^` + regexp.QuoteMeta(prefix) + `[0-9]{8}\.csv$`)
	removed := 0
	if entries, err := os.ReadDir(outputDir); err == nil {
		for _, e := range entries {
			if e.Name() != csvName && pattern.MatchString(e.Name()) {
				if info, err := e.Info(); err == nil && info.Mode().IsRegular() && os.Remove(filepath.Join(outputDir, e.Name())) == nil {
					removed++
				}
			}
		}
	}
	fmt.Printf("export: %d posts → %s (removed %d old CSVs)\n", len(rows), csvPath, removed)
	return nil
}

// --- list, new, sync ---

func newListCmd() *cobra.Command {
	cmd := newCmd("list", "List content", nil, nil)
	for _, s := range []struct {
		name   string
		keep   func(*content.Page, time.Time) bool
		before func(*content.Page, *content.Page) bool
	}{
		{"drafts", func(p *content.Page, _ time.Time) bool { return p.Draft }, func(a, b *content.Page) bool { return a.RelPath < b.RelPath }},
		{"future", func(p *content.Page, now time.Time) bool {
			return !p.PublishDateParsed.IsZero() && p.PublishDateParsed.After(now)
		}, func(a, b *content.Page) bool { return a.PublishDateParsed.Before(b.PublishDateParsed) }},
		{"expired", func(p *content.Page, now time.Time) bool {
			return !p.ExpiryDateParsed.IsZero() && p.ExpiryDateParsed.Before(now)
		}, func(a, b *content.Page) bool { return a.ExpiryDateParsed.After(b.ExpiryDateParsed) }},
		{"all", func(*content.Page, time.Time) bool { return true }, func(a, b *content.Page) bool { return a.RelPath < b.RelPath }},
	} {
		s := s
		cmd.AddCommand(newCmd(s.name, "list "+s.name+" content", nil, func(*cobra.Command, []string) error {
			pages, err := content.LoadDir(filepath.Join(sourceDir, "content"))
			if err != nil {
				return fmt.Errorf("load content: %w", err)
			}
			now := time.Now()
			var out []*content.Page
			for _, p := range pages {
				if s.keep(p, now) {
					out = append(out, p)
				}
			}
			sort.Slice(out, func(i, j int) bool { return s.before(out[i], out[j]) })
			for _, p := range out {
				fmt.Printf("%s\t%s\t%s\n", p.RelPath, p.Date, p.Title)
			}
			return nil
		}))
	}
	return cmd
}

func newNewCmd() *cobra.Command {
	return newCmd("new <kind>/<path>", "Create new content from archetype", cobra.ExactArgs(1), func(_ *cobra.Command, args []string) error {
		targetPath := filepath.Join(sourceDir, "content", args[0])
		if _, err := os.Stat(targetPath); err == nil {
			return fmt.Errorf("file already exists: %s", targetPath)
		}
		if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
			return fmt.Errorf("create dir: %w", err)
		}
		body, err := renderArchetype(args[0])
		if err != nil {
			return err
		}
		if err := os.WriteFile(targetPath, []byte(body), 0o644); err != nil {
			return fmt.Errorf("write file: %w", err)
		}
		fmt.Printf("Created %s\n", targetPath)
		return nil
	})
}

func renderArchetype(relPath string) (string, error) {
	candidates := []string{"default"}
	if kind := archetypeKind(relPath); kind != "" && kind != "default" {
		candidates = []string{kind, "default"}
	}
	name, now := strings.TrimSuffix(filepath.Base(relPath), filepath.Ext(relPath)), time.Now().Format(time.RFC3339)
	for _, kind := range candidates {
		if tmpl, err := os.ReadFile(filepath.Join(sourceDir, "archetypes", kind+".md")); err == nil {
			out := replaceRE.ReplaceAllStringFunc(strings.ReplaceAll(string(tmpl), "{{ .Date }}", now), func(match string) string {
				m := replaceRE.FindStringSubmatch(match)
				if len(m) != 4 {
					return match
				}
				val := m[1]
				if val == ".Name" {
					val = name
				}
				return strings.Title(strings.ReplaceAll(val, m[2], m[3]))
			})
			return strings.ReplaceAll(out, "{{ .Name }}", name), nil
		}
	}
	return fmt.Sprintf("---\ntitle: %q\ndate: %s\ndraft: true\n---\n", strings.Title(strings.ReplaceAll(name, "-", " ")), now), nil
}

func archetypeKind(relPath string) string {
	s := filepath.ToSlash(relPath)
	if idx := strings.IndexByte(s, '/'); idx > 0 {
		return s[:idx]
	}
	return ""
}

func newSyncCmd() *cobra.Command {
	return newCmd("sync", "Scaffold content from existing assets", nil, nil,
		newCmd("gallery", "Generate content/gallery/*.md for new images in static/images/gallery/", cobra.NoArgs, func(*cobra.Command, []string) error {
			galleryDir := filepath.Join(sourceDir, "static", "images", "gallery")
			if _, err := os.Stat(galleryDir); os.IsNotExist(err) {
				return fmt.Errorf("gallery directory does not exist: %s", galleryDir)
			}
			total, generated, skipped, err := syncGalleryDir(galleryDir, filepath.Join(sourceDir, "content", "gallery"))
			if err != nil {
				return err
			}
			fmt.Printf("Gallery sync: %d images, %d new markdown, %d existing\n", total, generated, skipped)
			return nil
		}))
}

func syncGalleryDir(galleryDir, contentDir string) (total, generated, skipped int, err error) {
	if err := os.MkdirAll(contentDir, 0o755); err != nil {
		return 0, 0, 0, fmt.Errorf("create content dir: %w", err)
	}
	err = filepath.Walk(galleryDir, func(imgPath string, info os.FileInfo, walkErr error) error {
		if walkErr != nil || info.IsDir() || strings.HasPrefix(info.Name(), ".") || !imageExts[strings.ToLower(filepath.Ext(info.Name()))] {
			return walkErr
		}
		total++
		stem := strings.TrimSuffix(info.Name(), filepath.Ext(info.Name()))
		relImg, err := filepath.Rel(galleryDir, imgPath)
		if err != nil {
			return err
		}
		mdPath := filepath.Join(contentDir, stem+".md")
		if _, err := os.Stat(mdPath); err == nil {
			skipped++
			return nil
		}
		body := fmt.Sprintf("---\ntitle: %q\ndate: %s\ndraft: false\ntype: gallery\nfeatured_image: %q\ndescription: \"\"\ntags: []\n---\n",
			stem, time.Now().Format(time.RFC3339), "/images/gallery/"+filepath.ToSlash(relImg))
		if err := os.WriteFile(mdPath, []byte(body), 0o644); err != nil {
			return fmt.Errorf("write %s: %w", mdPath, err)
		}
		fmt.Printf("  ✓ %s.md\n", stem)
		generated++
		return nil
	})
	return total, generated, skipped, err
}
