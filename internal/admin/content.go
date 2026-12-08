package admin

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/iannil/huan/internal/content"
	"gopkg.in/yaml.v3"
)

func pageToItem(p *content.Page, relPath string) ContentItem {
	lang := coalesce(p.Language, detectLanguage(relPath))
	return ContentItem{
		Title: p.Title, RelPath: relPath, FilePath: realFilePath(relPath, lang),
		Section: coalesce(p.Section, detectSection(relPath)), Kind: coalesce(p.Kind, detectKind(relPath)),
		Draft: p.Draft, Hidden: p.Hidden, Date: p.Date, Tags: p.Tags,
		Description: p.Description, Slug: p.Slug, Language: lang, URL: p.URL,
	}
}

func (h *apiHandler) listContentFiles() (map[string][]ContentItem, []ContentItem, error) {
	pages, err := content.LoadDir(h.contentDir)
	if err != nil {
		return nil, nil, fmt.Errorf("load content: %w", err)
	}
	sections, all := make(map[string][]ContentItem), make([]ContentItem, 0, len(pages))
	for _, p := range pages {
		if p.RelPath == "" {
			continue
		}
		item := pageToItem(p, p.RelPath)
		sec := coalesce(item.Section, "_root")
		sections[sec] = append(sections[sec], item)
		all = append(all, item)
	}
	return sections, all, nil
}

func (h *apiHandler) readContentFile(relPath string) (*ContentDetail, error) {
	data, err := os.ReadFile(filepath.Join(h.contentDir, relPath))
	if err != nil {
		return nil, fmt.Errorf("read file: %w", err)
	}
	fm, body, err := content.ParseFrontmatter(data)
	if err != nil {
		return nil, fmt.Errorf("parse frontmatter: %w", err)
	}
	var p content.Page
	if b, err := yaml.Marshal(fm); err != nil {
		return nil, fmt.Errorf("build page: %w", err)
	} else if err := yaml.Unmarshal(b, &p); err != nil {
		return nil, fmt.Errorf("build page: %w", err)
	}
	p.Language, p.Section, p.Kind = detectLanguage(relPath), detectSection(relPath), detectKind(relPath)
	return &ContentDetail{ContentItem: pageToItem(&p, relPath), RawContent: body, Frontmatter: fm}, nil
}

func writeMarkdown(fullPath string, fm map[string]any, body string) error {
	fmBytes, err := yaml.Marshal(fm)
	if err != nil {
		return fmt.Errorf("marshal frontmatter: %w", err)
	}
	if body != "" && !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	return os.WriteFile(fullPath, []byte("---\n"+string(fmBytes)+"---\n"+body), 0o644)
}

func (h *apiHandler) confineContent(rel string) (string, error) {
	fullPath, err := confineToRoot(h.contentDir, rel, false)
	if err != nil {
		return "", fmt.Errorf("path traversal denied: %w", err)
	}
	return fullPath, nil
}

func (h *apiHandler) createContentFile(req CreateContentRequest) (*ContentDetail, error) {
	filename := req.Filename
	if !strings.HasSuffix(filename, ".md") {
		filename += ".md"
	}
	rel := filename
	if req.Section != "" && req.Section != "_root" {
		rel = filepath.Join(req.Section, filename)
	}
	fullPath, err := h.confineContent(rel)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(fullPath); err == nil {
		return nil, fmt.Errorf("file already exists: %s", fullPath)
	}
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
		return nil, fmt.Errorf("create directory: %w", err)
	}
	fm := map[string]any{"title": req.Title, "date": time.Now().Format(time.RFC3339), "draft": req.Draft}
	if err := writeMarkdown(fullPath, fm, ""); err != nil {
		return nil, err
	}
	relPath, _ := filepath.Rel(h.contentDir, fullPath)
	return h.readContentFile(relPath)
}

func (h *apiHandler) updateContentFile(relPath string, req UpdateContentRequest) (*ContentDetail, error) {
	fullPath, err := h.confineContent(relPath)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(fullPath); err != nil {
		return nil, fmt.Errorf("file not found: %w", err)
	}
	if err := writeMarkdown(fullPath, req.Frontmatter, req.RawContent); err != nil {
		return nil, err
	}
	return h.readContentFile(relPath)
}

func (h *apiHandler) removeContentFile(relPath string) error {
	fullPath, err := h.confineContent(relPath)
	if err != nil {
		return err
	}
	if err := os.Remove(fullPath); err != nil {
		if os.IsNotExist(err) {
			if variants := h.languageVariants(relPath); len(variants) > 0 {
				return fmt.Errorf("no such file: %s (language variants exist: %s) — delete via the real filename",
					relPath, strings.Join(variants, ", "))
			}
		}
		return err
	}
	return nil
}

func (h *apiHandler) languageVariants(relPath string) []string {
	ext, dir := filepath.Ext(relPath), filepath.Dir(relPath)
	base := relPath[:len(relPath)-len(ext)]
	entries, _ := os.ReadDir(filepath.Join(h.contentDir, dir))
	var out []string
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() && strings.HasSuffix(name, ext) {
			n := strings.TrimSuffix(name, ext)
			if i := strings.LastIndex(n, "."); i > 0 && base == filepath.Join(dir, n[:i]) {
				out = append(out, filepath.Join(dir, name))
			}
		}
	}
	return out
}

func (h *apiHandler) contentSiblings(relPath string) ([]LanguageInfo, error) {
	dir, baseName := filepath.Dir(relPath), filepath.Base(relPath)
	parts := strings.SplitN(strings.TrimSuffix(baseName, filepath.Ext(baseName)), ".", 2)
	if len(parts) < 2 {
		return nil, nil
	}
	entries, err := os.ReadDir(filepath.Join(h.contentDir, dir))
	if err != nil {
		return nil, fmt.Errorf("read dir: %w", err)
	}
	result := []LanguageInfo{}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".md") || name == baseName {
			continue
		}
		if ep := strings.SplitN(strings.TrimSuffix(name, ".md"), ".", 2); len(ep) < 2 || ep[0] != parts[0] {
			continue
		}
		sibPath := filepath.Join(dir, name)
		if d, err := h.readContentFile(sibPath); err == nil {
			result = append(result, LanguageInfo{Language: d.Language, RelPath: sibPath, Title: d.Title, Draft: d.Draft})
		}
	}
	return result, nil
}

func buildTree(items []ContentItem) []*TreeNode {
	nodes := map[string]*TreeNode{}
	for _, item := range items {
		for dir := filepath.Dir(item.RelPath); dir != "." && dir != "/"; dir = filepath.Dir(dir) {
			if nodes[dir] == nil {
				nodes[dir] = &TreeNode{Name: filepath.Base(dir), Path: dir, Type: "folder", Children: []*TreeNode{}}
			}
			nodes[dir].Count++
		}
	}
	topLevel := []*TreeNode{}
	for p, n := range nodes {
		if parent := filepath.Dir(p); parent != "." && nodes[parent] != nil {
			nodes[parent].Children = append(nodes[parent].Children, n)
		} else {
			topLevel = append(topLevel, n)
		}
	}
	var sortNodes func([]*TreeNode)
	sortNodes = func(ns []*TreeNode) {
		sort.Slice(ns, func(i, j int) bool { return ns[i].Name < ns[j].Name })
		for _, n := range ns {
			if len(n.Children) > 0 {
				sortNodes(n.Children)
			}
		}
	}
	sortNodes(topLevel)
	return topLevel
}

func coalesce(s ...string) string {
	for _, v := range s {
		if v != "" {
			return v
		}
	}
	return ""
}

func detectSection(relPath string) string {
	if parts := strings.SplitN(relPath, string(filepath.Separator), 2); len(parts) >= 2 {
		return parts[0]
	}
	return "_root"
}

func detectKind(relPath string) string {
	if filepath.Base(relPath) == "_index.md" {
		return "section"
	}
	return "page"
}

func detectLanguage(relPath string) string {
	name := filepath.Base(relPath)
	if parts := strings.Split(strings.TrimSuffix(name, filepath.Ext(name)), "."); len(parts) > 1 {
		return parts[len(parts)-1]
	}
	return ""
}

func realFilePath(relPath, lang string) string {
	if lang == "" {
		return relPath
	}
	ext := filepath.Ext(relPath)
	trimmed := relPath[:len(relPath)-len(ext)]
	if strings.HasSuffix(trimmed, "."+lang) {
		return relPath
	}
	return trimmed + "." + lang + ext
}
