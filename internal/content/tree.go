package content

import (
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/text/cases"
	"golang.org/x/text/collate"
	"golang.org/x/text/language"

	"github.com/iannil/huan/internal/config"
	"github.com/iannil/huan/internal/i18n"
)

// BuildTree assembles pages into a Hugo-compatible site content tree.
func BuildTree(pages []*Page, cfg *config.Config, _ string) (*Site, error) {
	site := &Site{
		Title: cfg.Title, BaseURL: cfg.BaseURL, Language: cfg.LanguageCode,
		Params: paramsToMap(cfg), Menus: cfg.Menu, Config: cfg,
		Sections: make(map[string]*Page), Data: make(map[string]interface{}),
	}

	sectionMap := map[string]*Page{}
	topLevelHasNonIndex := map[string]bool{}
	for _, p := range pages {
		computePageMeta(p)
		if filepath.Base(p.RelPath) == "_index.md" {
			dir := filepath.Dir(p.RelPath)
			p.Kind = "section"
			if dir == "." {
				p.Kind = "home"
			}
			sectionMap[dir] = p
		} else if p.Kind == "page" {
			if parts := strings.Split(filepath.ToSlash(p.RelPath), "/"); len(parts) > 1 && parts[len(parts)-1] != "index.md" {
				topLevelHasNonIndex[parts[0]] = true
			}
		}
	}
	topDirs := make([]string, 0, len(topLevelHasNonIndex))
	for dir := range topLevelHasNonIndex {
		topDirs = append(topDirs, dir)
	}
	sort.Strings(topDirs)
	for _, dir := range topDirs {
		if _, exists := sectionMap[dir]; !exists {
			title := cases.Title(language.English).String(strings.NewReplacer("-", " ", "_", " ").Replace(dir))
			sp := &Page{Title: title, Kind: "section", Section: dir, URL: "/" + dir + "/", RelPath: dir + "/_index.md"}
			computePageMeta(sp)
			sectionMap[dir] = sp
			pages = append(pages, sp)
		}
	}
	for _, p := range pages {
		if p.Kind == "home" {
			continue
		}
		search := filepath.Dir(p.RelPath)
		if filepath.Base(p.RelPath) == "_index.md" {
			search = filepath.Dir(search)
		}
		for search != "." && search != "" {
			if sec, ok := sectionMap[search]; ok {
				if p.Parent == nil {
					p.Parent = sec
					if filepath.Base(p.RelPath) != "_index.md" {
						p.Kind = "page"
					}
				}
				if p.Kind == "page" && p.Build.List == "" && sec.Cascade.Build.List != "" {
					p.Build.List = sec.Cascade.Build.List
				}
				if p.Parent != nil && (p.Kind != "page" || p.Build.List != "") {
					break
				}
			}
			search = filepath.Dir(search)
		}
	}
	for _, p := range pages {
		if p.Parent == nil || (p.Kind == "page" && p.Build.List == "never") {
			continue
		}
		p.Parent.Pages = append(p.Parent.Pages, p)
		switch p.Kind {
		case "page":
			p.Parent.RegularPages = append(p.Parent.RegularPages, p)
		case "section":
			p.Parent.Sections = append(p.Parent.Sections, p)
		}
	}

	coll := i18n.BuildCollator(cfg.LanguageCode)
	for _, p := range pages {
		if len(p.Pages) > 1 {
			sortPagesDefault(p.Pages, coll)
		}
		if len(p.RegularPages) > 1 {
			sortPagesDefault(p.RegularPages, coll)
		}
	}
	homeExists := false
	for _, p := range pages {
		if p.Kind == "section" || p.Kind == "home" {
			p.RegularPagesRecursive = collectRegularPagesRecursive(p)
		}
		homeExists = homeExists || p.Kind == "home"
		site.Pages = append(site.Pages, p)
		if p.Kind == "page" && p.Build.List != "never" {
			site.RegularPages = append(site.RegularPages, p)
		}
	}
	if len(site.RegularPages) > 1 {
		sortPagesDefault(site.RegularPages, coll)
	}
	if !homeExists {
		hp := &Page{
			Title: site.Title, Kind: "home", URL: "/", RelPath: "_index.md",
			RegularPages: site.RegularPages, RegularPagesRecursive: site.RegularPages,
			Pages: append([]*Page(nil), site.RegularPages...),
		}
		site.Pages = append([]*Page{hp}, site.Pages...)
	}
	secDirs := make([]string, 0, len(sectionMap))
	for dir := range sectionMap {
		if dir != "." {
			secDirs = append(secDirs, dir)
		}
	}
	sort.Strings(secDirs)
	for _, dir := range secDirs {
		slashDir := filepath.ToSlash(dir)
		top := strings.Split(slashDir, "/")[0]
		if _, exists := site.Sections[top]; !exists || top == slashDir {
			site.Sections[top] = sectionMap[dir]
		}
	}
	return site, nil
}

func collectRegularPagesRecursive(section *Page) []*Page {
	result := append([]*Page(nil), section.RegularPages...)
	for _, sub := range section.Sections {
		result = append(result, collectRegularPagesRecursive(sub)...)
	}
	return result
}

func sortPagesDefault(pages []*Page, coll *collate.Collator) {
	sort.SliceStable(pages, func(i, j int) bool {
		a, b := pages[i], pages[j]
		if (a.Weight == 0) != (b.Weight == 0) {
			return b.Weight == 0
		}
		if a.Weight != b.Weight {
			return a.Weight < b.Weight
		}
		if !a.DateParsed.Equal(b.DateParsed) {
			return a.DateParsed.After(b.DateParsed)
		}
		if c := coll.CompareString(a.Title, b.Title); c != 0 {
			return c < 0
		}
		return a.RelPath < b.RelPath
	})
}

func computePageMeta(p *Page) {
	rel := filepath.ToSlash(p.RelPath)
	base, dir := filepath.Base(rel), filepath.Dir(rel)
	switch {
	case (base == "_index.md" || base == "index.md") && dir == ".":
		p.Kind, p.Section = "home", ""
	case base == "_index.md":
		p.Kind = "section"
	default:
		p.Kind = "page"
	}
	if p.Kind != "home" {
		if parts := strings.Split(rel, "/"); len(parts) > 1 && base != "index.md" {
			p.Section = parts[0]
		}
	}
	if base == "_index.md" || base == "index.md" {
		if dir == "." {
			p.URL = "/"
		} else {
			p.URL = "/" + dir + "/"
		}
		return
	}
	seg := strings.TrimSuffix(base, ".md")
	if p.Slug != "" {
		var safe []string
		for _, s := range strings.Split(strings.ReplaceAll(p.Slug, "\\", "/"), "/") {
			if s = strings.TrimSpace(s); s != "" && s != "." && s != ".." {
				safe = append(safe, s)
			}
		}
		seg = strings.Join(safe, "/")
	}
	if dir == "." {
		p.URL = "/" + seg + "/"
	} else {
		p.URL = "/" + dir + "/" + seg + "/"
	}
}

func paramsToMap(cfg *config.Config) map[string]interface{} {
	social := make([]interface{}, 0, len(cfg.Social))
	for _, s := range cfg.Social {
		social = append(social, map[string]interface{}{"name": s.Name, "url": s.URL, "weight": s.Weight})
	}
	author := map[string]interface{}{"name": cfg.Params.Author.Name}
	return map[string]interface{}{
		"subTitle": cfg.Params.SubTitle, "subtitle": cfg.Params.SubTitle,
		"SubTitle": cfg.Params.SubTitle, "Subtitle": cfg.Params.SubTitle, "SUBTITLE": cfg.Params.SubTitle,
		"footerSlogan": cfg.Params.FooterSlogan, "FooterSlogan": cfg.Params.FooterSlogan,
		"keywords": cfg.Params.Keywords, "description": cfg.Params.Description,
		"copyrights": cfg.Params.Copyrights, "enableMathJax": cfg.Params.EnableMathJax,
		"enableSummary": cfg.Params.EnableSummary, "mainSections": cfg.Params.MainSections,
		"googleAnalytics": cfg.Params.GoogleAnalytics, "cdnURL": cfg.Params.CDNURL,
		"author": author, "Author": author,
		"social": social, "Social": append([]interface{}{}, social...),
	}
}
