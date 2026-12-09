package build

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"html/template"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/iannil/huan/internal/config"
	"github.com/iannil/huan/internal/content"
	"github.com/iannil/huan/internal/i18n"
	tmpl "github.com/iannil/huan/internal/template"
	"gopkg.in/yaml.v3"
)

const assetFileExts = " .avif .bmp .css .csv .eot .epub .flac .gif .htm .html .ico .jpeg .jpg .js .json .map .m4a .mjs .mov .mp3 .mp4 .ogg .otf .pdf .png .svg .ttf .txt .wav .wasm .webm .webmanifest .webp .woff .woff2 .xml .zip "

var (
	hugoHTMLTagRe  = regexp.MustCompile(`^</?[A-Za-z]+>?$`)
	hugoHTMLAttrRe = regexp.MustCompile(`^[A-Za-z]+=["']`)
)

func ResolveRSSOutput(*content.Page) string { return "_default/rss.xml" }
func URLEscape(s string) string             { return urlEscape(s, true) }
func URLEscapeForURL(s string) string       { return urlEscape(s, false) }

func BuildSitemapContext(siteCtx *tmpl.SiteContext, _ map[*content.Page]*tmpl.Context, _ *content.Site, _ *config.Config) *tmpl.Context {
	return &tmpl.Context{Kind: "home", Site: siteCtx, Params: map[string]interface{}{}, Data: siteCtx.Data, Pages: siteCtx.Pages}
}

func FindHomeContext(lookup map[*content.Page]*tmpl.Context, site *content.Site) *tmpl.Context {
	for _, p := range site.Pages {
		if p.Kind == "home" {
			return lookup[p]
		}
	}
	return nil
}

func FilterMainSections(pages tmpl.PageSlice, mainSections []string) (result tmpl.PageSlice) {
	for _, item := range pages {
		if c := tmpl.AsCtx(item); c != nil && slices.Contains(mainSections, c.Section) {
			result = append(result, c)
		}
	}
	return result
}

func CloneContextForPagination(homeCtx *tmpl.Context, allItems tmpl.PageSlice, pageSize, pageNum, totalPages int) *tmpl.Context {
	sliceAt := func(num int) tmpl.PageSlice {
		s := min((num-1)*pageSize, len(allItems))
		return allItems[s:min(s+pageSize, len(allItems))]
	}
	urlFor := func(num int) string {
		if num <= 1 {
			return "/"
		}
		return fmt.Sprintf("/page/%d/", num)
	}
	ctx := *homeCtx
	ctx.Scratch = tmpl.NewScratch()
	pager := &tmpl.PaginatorContext{
		PageNumber: pageNum, URL: fmt.Sprintf("/page/%d/", pageNum), Pages: sliceAt(pageNum),
		TotalPages: totalPages, PagerSize: pageSize, HasPrev: pageNum > 1, HasNext: pageNum < totalPages,
	}
	pager.Prev, pager.Next = pager, pager
	if pager.HasPrev {
		pager.Prev = &tmpl.PaginatorContext{PageNumber: pageNum - 1, URL: urlFor(pageNum - 1), Pages: sliceAt(pageNum - 1), HasNext: true}
	}
	if pager.HasNext {
		pager.Next = &tmpl.PaginatorContext{PageNumber: pageNum + 1, URL: urlFor(pageNum + 1), Pages: sliceAt(pageNum + 1), HasPrev: true}
	}
	tmpl.SetPaginator(&ctx, pager)
	return &ctx
}

func DetectThemeName(sourceDir string) string {
	entries, _ := os.ReadDir(filepath.Join(sourceDir, "themes"))
	for _, e := range entries {
		if e.IsDir() {
			return e.Name()
		}
	}
	return ""
}

func urlEscape(s string, keepCJK bool) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case r == ' ':
			b.WriteByte('-')
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' || r == '/' ||
			(keepCJK && ((r >= 0x4E00 && r <= 0x9FFF) || (r >= 0x3040 && r <= 0x30FF) || (r >= 0x3400 && r <= 0x4DBF))):
			b.WriteRune(r)
		default:
			b.WriteString(url.PathEscape(string(r)))
		}
	}
	return b.String()
}

func newestPageDate(pages tmpl.PageSlice) (latest time.Time) {
	for _, item := range pages {
		if c := tmpl.AsCtx(item); c != nil {
			for _, t := range []time.Time{c.Lastmod, c.Date} {
				if t.After(latest) {
					latest = t
				}
			}
		}
	}
	return latest
}

func newTaxonomyCtx(kind, title, section, relURL string, date time.Time, siteCtx *tmpl.SiteContext, data *tmpl.DataAccessor, pages tmpl.PageSlice) *tmpl.Context {
	permURL := siteCtx.BaseURL + strings.TrimPrefix(relURL, "/")
	return &tmpl.Context{
		Kind: kind, Title: title, Section: section, Date: date, Site: siteCtx,
		Data: data, Scratch: tmpl.NewScratch(), RegularPages: pages, Pages: pages,
		RelPermalink: relURL, Permalink: permURL, OutputFormats: tmpl.DefaultPageOutputFormats(permURL, relURL),
	}
}

func BuildTaxonomyContext(siteCtx *tmpl.SiteContext, lookup map[*content.Page]*tmpl.Context, site *content.Site, cfg *config.Config) *tmpl.Context {
	tags := site.Taxonomies["tags"]
	if len(tags) == 0 {
		return nil
	}
	dataTerms := make([]tmpl.TermSummaryExternal, 0, len(tags))
	for term, pages := range tags {
		var ps tmpl.PageSlice
		for _, p := range pages {
			if c := lookup[p]; c != nil {
				ps = append(ps, c)
			}
		}
		dataTerms = append(dataTerms, tmpl.TermSummaryExternal{Name: term, Pages: ps, Count: len(ps)})
	}
	slices.SortFunc(dataTerms, func(a, b tmpl.TermSummaryExternal) int {
		return cmp.Or(cmp.Compare(b.Count, a.Count), cmp.Compare(a.Name, b.Name))
	})
	stubs := make(tmpl.PageSlice, 0, len(dataTerms))
	for _, e := range dataTerms {
		enc, eff := url.PathEscape(e.Name), newestPageDate(e.Pages)
		stubs = append(stubs, &tmpl.Context{
			Kind: "term", Title: e.Name, Date: eff, Lastmod: eff,
			RelPermalink: "/tags/" + enc + "/", Permalink: siteCtx.BaseURL + "tags/" + enc + "/", Site: siteCtx,
		})
	}
	coll := i18n.BuildCollator(cfg.LanguageCode)
	slices.SortStableFunc(stubs, func(ia, ib interface{}) int {
		a, b := tmpl.AsCtx(ia), tmpl.AsCtx(ib)
		if a == nil || b == nil {
			return 0
		}
		if !a.Date.Equal(b.Date) {
			return cmp.Compare(b.Date.UnixNano(), a.Date.UnixNano())
		}
		return coll.CompareString(a.Title, b.Title)
	})
	var taxDate time.Time
	if len(stubs) > 0 {
		if first := tmpl.AsCtx(stubs[0]); first != nil {
			taxDate = first.Date
		}
	}
	ctx := newTaxonomyCtx("taxonomy", "Tags", "tags", "/tags/", taxDate, siteCtx, &tmpl.DataAccessor{Terms: tmpl.TermsList(dataTerms), Plural: "tags"}, stubs)
	ctx.DataTerms = dataTerms
	return ctx
}

func BuildEmptyTaxonomyContext(siteCtx *tmpl.SiteContext, title, plural string) *tmpl.Context {
	return newTaxonomyCtx("taxonomy", title, plural, "/"+plural+"/", time.Time{}, siteCtx, &tmpl.DataAccessor{Terms: tmpl.TermsList{}, Plural: plural}, tmpl.PageSlice{})
}

func BuildTermContext(siteCtx *tmpl.SiteContext, _ map[*content.Page]*tmpl.Context, site *content.Site, cfg *config.Config, term string, pages tmpl.PageSlice) *tmpl.Context {
	listed := make(tmpl.PageSlice, 0, len(pages))
	for _, item := range pages {
		if c := tmpl.AsCtx(item); c != nil && c.Build.List != "never" {
			listed = append(listed, c)
		}
	}
	listed.SortDefault(i18n.BuildCollator(cfg.LanguageCode).CompareString)
	title := term
	if site != nil && site.TaxonomyOriginalCase["tags"][term] != "" {
		title = site.TaxonomyOriginalCase["tags"][term]
	}
	return newTaxonomyCtx("term", title, "tags", "/tags/"+URLEscapeForURL(term)+"/", newestPageDate(pages), siteCtx, &tmpl.DataAccessor{Pages: listed, Plural: "tags"}, listed)
}

func ResolveTemplateName(tmpls *template.Template, p *content.Page) string {
	var file string
	switch p.Kind {
	case "home":
		if tmpls.Lookup("index.html") != nil {
			return "index.html"
		}
		return "_default/list.html"
	case "section":
		file = "list.html"
	case "page":
		file = "single.html"
	default:
		return ""
	}
	for _, prefix := range []string{p.Type, p.Section, "_default"} {
		if prefix != "" && tmpls.Lookup(prefix+"/"+file) != nil {
			return prefix + "/" + file
		}
	}
	return ""
}

// --- HTML summary & word count ---

func TruncateHTMLByWords(htmlStr string, n int) string {
	if n <= 0 {
		return htmlStr
	}
	count, inWord := 0, false
	for i := 0; i < len(htmlStr); {
		r, w := utf8.DecodeRuneInString(htmlStr[i:])
		isBreak := r == '<' || r >= 0x4E00 || r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '　'
		if isBreak && count >= n && inWord {
			return closeUnclosedTags(htmlStr[:i])
		}
		switch {
		case r == '<':
			inWord = false
			gt := strings.IndexByte(htmlStr[i:], '>')
			if gt < 0 {
				return closeUnclosedTags(htmlStr)
			}
			i += gt + 1
		case r >= 0x4E00:
			count, inWord, i = count+1, false, i+w
			if count >= n {
				return closeUnclosedTags(htmlStr[:i])
			}
		case isBreak:
			inWord, i = false, i+w
		default:
			if !inWord {
				if count >= n {
					return closeUnclosedTags(htmlStr[:i])
				}
				count, inWord = count+1, true
			}
			i += w
		}
	}
	return htmlStr
}

func TruncateHTMLToBlockBoundary(htmlStr string, n int) string {
	if n <= 0 {
		return htmlStr
	}
	for j, count := 0, 0; j < len(htmlStr); {
		idx := strings.Index(htmlStr[j:], "</p>")
		if idx < 0 {
			break
		}
		seg, wi := htmlStr[j:j+idx], 0
		for i, r := range seg {
			if unicode.IsSpace(r) || i+utf8.RuneLen(r) == len(seg) {
				count += hugoCountWord(seg[wi:i])
				wi = i
				if count >= n {
					return closeUnclosedTags(htmlStr[:j+idx+4])
				}
			}
		}
		j += idx + 3
	}
	return htmlStr
}

func closeUnclosedTags(truncated string) string {
	var stack []string
	for i := 0; i < len(truncated); {
		lt := strings.IndexByte(truncated[i:], '<')
		if lt < 0 {
			break
		}
		start := i + lt
		if strings.HasPrefix(truncated[start:], "<!--") {
			end := strings.Index(truncated[start+4:], "-->")
			if end < 0 {
				break
			}
			i = start + 7 + end
			continue
		}
		gt := strings.IndexByte(truncated[start:], '>')
		if gt < 0 {
			break
		}
		trimmed := strings.TrimSpace(truncated[start+1 : start+gt])
		if rest, ok := strings.CutPrefix(trimmed, "/"); ok {
			closeName := strings.ToLower(strings.TrimSpace(rest))
			for k := len(stack) - 1; k >= 0; k-- {
				if stack[k] == closeName {
					stack = stack[:k]
					break
				}
			}
		} else if trimmed != "" && !strings.HasPrefix(trimmed, "!") && !strings.HasPrefix(trimmed, "?") && !strings.HasSuffix(trimmed, "/") {
			name, _, _ := strings.Cut(trimmed, " ")
			name, _, _ = strings.Cut(name, "/")
			if name = strings.ToLower(name); name != "" && !strings.Contains(" br hr img input meta link area base col embed param source track wbr ", " "+name+" ") {
				stack = append(stack, name)
			}
		}
		i = start + gt + 1
	}
	if len(stack) == 0 {
		return truncated
	}
	var b strings.Builder
	b.WriteString(truncated)
	for j := len(stack) - 1; j >= 0; j-- {
		b.WriteString("</" + stack[j] + ">")
	}
	return b.String()
}

func cjkWordCount(w string) int {
	if rc := utf8.RuneCountInString(w); len(w) != rc {
		return rc
	}
	return 1
}

func hugoCountWord(word string) int {
	word = strings.TrimSpace(word)
	if word == "" || word == ">" {
		return 0
	}
	if strings.IndexByte(word, '<') >= 0 || strings.IndexByte(word, '>') >= 0 || strings.IndexByte(word, '=') >= 0 {
		if hugoHTMLTagRe.MatchString(word) || hugoHTMLAttrRe.MatchString(word) {
			return 0
		}
		word = StripHTMLTagsForSummary(word)
	}
	return cjkWordCount(word)
}

func StripHTMLTagsForSummary(s string) string {
	if strings.IndexByte(s, '<') < 0 && strings.IndexByte(s, '>') < 0 {
		return s
	}
	var sb strings.Builder
	sb.Grow(len(s))
	inTag := false
	segStart := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '<' {
			if !inTag && i > segStart {
				sb.WriteString(s[segStart:i])
			}
			inTag = true
		} else if c == '>' {
			if inTag {
				inTag = false
				segStart = i + 1
			} else {
				if i > segStart {
					sb.WriteString(s[segStart:i])
				}
				segStart = i + 1
			}
		}
	}
	if !inTag && segStart < len(s) {
		sb.WriteString(s[segStart:])
	}
	return sb.String()
}

func CountWordsInPlain(s string) (count int) {
	inWord := false
	start := 0
	for i, r := range s {
		if unicode.IsSpace(r) {
			if inWord {
				count += cjkWordCount(s[start:i])
				inWord = false
			}
		} else if !inWord {
			start = i
			inWord = true
		}
	}
	if inWord {
		count += cjkWordCount(s[start:])
	}
	return count
}

// --- asset integrity gates ---

type assetRefs struct {
	mu   sync.Mutex
	seen map[string]struct{}
}

func newAssetRefs() *assetRefs { return &assetRefs{seen: map[string]struct{}{}} }

func stripQueryFrag(s string) string {
	s, _, _ = strings.Cut(s, "?")
	s, _, _ = strings.Cut(s, "#")
	return s
}

func (a *assetRefs) record(urlPath string) {
	if a != nil && looksLikeAsset(urlPath) {
		a.mu.Lock()
		a.seen[urlPath] = struct{}{}
		a.mu.Unlock()
	}
}

func looksLikeAsset(urlPath string) bool {
	if !strings.HasPrefix(urlPath, "/") || strings.HasPrefix(urlPath, "//") {
		return false
	}
	ext := strings.ToLower(filepath.Ext(stripQueryFrag(urlPath)))
	return ext != "" && strings.Contains(assetFileExts, " "+ext+" ")
}

func assetCheckDisabled() bool {
	v := strings.TrimSpace(os.Getenv("HUAN_ASSET_CHECK"))
	return strings.EqualFold(v, "off") || strings.EqualFold(v, "warn") || v == "0"
}

func (a *assetRefs) findMissing(exists func(string) bool) (missing []string) {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	refs := slices.Sorted(maps.Keys(a.seen))
	a.mu.Unlock()
	for _, ref := range refs {
		clean := stripQueryFrag(ref)
		if strings.Contains(clean, "%") {
			if unescaped, err := url.PathUnescape(clean); err == nil {
				clean = unescaped
			}
		}
		rel := strings.TrimPrefix(clean, "/")
		if rel == "" || strings.HasPrefix(filepath.Clean(rel), "..") || !exists(rel) {
			missing = append(missing, ref)
		}
	}
	return missing
}

func (p *pipeline) checkReferencedAssets() error {
	missing := p.assetRefs.findMissing(p.outputHasFile)
	p.result.MissingAssets = len(missing)
	return p.reportMissingGate(missing, "referenced assets are missing",
		"asset check failed for %s: %d referenced asset(s) are not in the output",
		"Every language output must carry the assets its own pages reference; fix the reference or copy into static/ (or static/<staticRoot>/).")
}

func (p *pipeline) checkStaticParity() error {
	var expected []string
	if p.inputs != nil && len(p.inputs.staticFiles) > 0 {
		rootPrefix := ""
		if p.opts.StaticRoot != "" {
			rootPrefix = strings.Trim(p.opts.StaticRoot, "/") + "/"
		}
		expected = make([]string, 0, len(p.inputs.staticFiles))
		for _, sf := range p.inputs.staticFiles {
			rel := sf.Rel
			if rootPrefix != "" && strings.HasPrefix(rel, rootPrefix) {
				expected = append(expected, strings.TrimPrefix(rel, rootPrefix))
			} else if !slices.ContainsFunc(p.opts.StaticExclude, func(ex string) bool { return ex != "" && strings.HasPrefix(rel, ex) }) {
				expected = append(expected, rel)
			}
		}
	} else {
		var err error
		expected, err = expectedStaticFiles(p.opts.SourceDir, p.opts.StaticRoot, p.opts.StaticExclude)
		if err != nil {
			return err
		}
	}
	missFlags := make([]bool, len(expected))
	runWorkers(len(expected), min(p.workerCount(), 8), func(i int) {
		if !p.outputHasFile(expected[i]) {
			missFlags[i] = true
		}
	})
	var missing []string
	for i, m := range missFlags {
		if m {
			missing = append(missing, expected[i])
		}
	}
	p.result.MissingStatic = len(missing)
	return p.reportMissingGate(missing, "shared static files missing",
		"static parity check failed for %s: %d shared static file(s) are missing",
		"Every language output must contain the same shared static tree (differing only via staticRoot / staticExclude).")
}

func (p *pipeline) reportMissingGate(missing []string, warnDesc, errFmt, guidance string) error {
	if len(missing) == 0 {
		return nil
	}
	label := "the default language"
	if p.cfg != nil && p.cfg.LanguageCode != "" {
		label = "language " + p.cfg.LanguageCode
	}
	if assetCheckDisabled() {
		p.logf("  WARN: %d %s from %s: %s (HUAN_ASSET_CHECK=off)\n", len(missing), warnDesc, label, strings.Join(missing[:min(len(missing), 5)], ", "))
		return nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, errFmt+"\n  output: %s\n", label, len(missing), p.opts.OutputDir)
	for _, m := range missing[:min(len(missing), 20)] {
		fmt.Fprintf(&b, "  - %s\n", m)
	}
	if len(missing) > 20 {
		fmt.Fprintf(&b, "  ... and %d more\n", len(missing)-20)
	}
	fmt.Fprintf(&b, "\n%s\n\nSet HUAN_ASSET_CHECK=off to downgrade this to a warning.", guidance)
	return fmt.Errorf("%s", b.String())
}

func expectedStaticFiles(sourceDir, staticRoot string, excludes []string) ([]string, error) {
	root := filepath.Join(sourceDir, "static")
	if _, err := os.Stat(root); err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	rootPrefix := ""
	if staticRoot != "" {
		rootPrefix = strings.Trim(staticRoot, "/") + "/"
	}
	var out []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		if rel = filepath.ToSlash(rel); rootPrefix != "" && strings.HasPrefix(rel, rootPrefix) {
			out = append(out, strings.TrimPrefix(rel, rootPrefix))
		} else if !slices.ContainsFunc(excludes, func(ex string) bool { return ex != "" && strings.HasPrefix(rel, ex) }) {
			out = append(out, rel)
		}
		return nil
	})
	sort.Strings(out)
	return out, err
}

// --- i18n strict stale-translation checks ---

type I18nStaleReport struct {
	Checked, Stale, Missing      int
	StaleFiles, MissingHashFiles []string
}

func (r *I18nStaleReport) Error() string {
	if r == nil || (r.Stale == 0 && r.Missing == 0) {
		return ""
	}
	var b strings.Builder
	b.WriteString("i18n stale translation sidecars detected:\n")
	writeList := func(label string, count int, files []string) {
		if count > 0 {
			fmt.Fprintf(&b, "  %s: %d\n", label, count)
			for _, f := range files {
				b.WriteString("    - " + f + "\n")
			}
		}
	}
	writeList("stale (source changed but sidecar not re-translated)", r.Stale, r.StaleFiles)
	writeList("missing source_hash frontmatter", r.Missing, r.MissingHashFiles)
	b.WriteString("\nRe-translate or manually update the listed sidecars to match the current\nsource, then stamp the matching source_hash into their frontmatter.\n\nOr set HUAN_STRICT_I18N=false to bypass (not recommended in CI).")
	return b.String()
}

type staleTranslationFile struct {
	hash, sourceHash         string
	bodyEmpty, hasSourceHash bool
}

type staleTranslationSnapshot struct {
	files    map[string]staleTranslationFile
	sidecars []string
}

func newStaleTranslationSnapshot() *staleTranslationSnapshot {
	return &staleTranslationSnapshot{files: map[string]staleTranslationFile{}}
}

func (s *staleTranslationSnapshot) observe(path string, data []byte) {
	sum, md := sha256.Sum256(data), string(data)
	file := staleTranslationFile{hash: hex.EncodeToString(sum[:]), bodyEmpty: markdownBodyIsEmpty(md)}
	if detectSidecarLang(filepath.Base(path)) != "" {
		file.sourceHash, file.hasSourceHash = extractSourceHash(md)
		s.sidecars = append(s.sidecars, path)
	}
	s.files[path] = file
}

func (s *staleTranslationSnapshot) report(contentDir string) *I18nStaleReport {
	report := &I18nStaleReport{}
	for _, path := range s.sidecars {
		source, ok := s.files[stripSidecarLangSuffix(path, detectSidecarLang(filepath.Base(path)))]
		if !ok || source.bodyEmpty {
			continue
		}
		rel, _ := filepath.Rel(contentDir, path)
		sidecar := s.files[path]
		if !sidecar.hasSourceHash {
			report.Missing++
			report.MissingHashFiles = append(report.MissingHashFiles, rel)
			continue
		}
		report.Checked++
		if source.hash != sidecar.sourceHash {
			report.Stale++
			report.StaleFiles = append(report.StaleFiles, rel)
		}
	}
	return report
}

func checkStaleTranslations(contentDir string) (*I18nStaleReport, error) {
	snap := newStaleTranslationSnapshot()
	err := filepath.WalkDir(contentDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if lang := detectSidecarLang(d.Name()); lang != "" {
			srcPath := stripSidecarLangSuffix(path, lang)
			if _, ok := snap.files[srcPath]; !ok {
				if srcData, err := os.ReadFile(srcPath); err == nil {
					snap.observe(srcPath, srcData)
				}
			}
			if _, ok := snap.files[srcPath]; ok {
				if data, err := os.ReadFile(path); err == nil {
					snap.observe(path, data)
				}
			}
		}
		return nil
	})
	return snap.report(contentDir), err
}

func detectSidecarLang(name string) string { return content.DetectLanguageFromFilename(name) }
func stripSidecarLangSuffix(path, lang string) string {
	if trimmed, ok := strings.CutSuffix(path, "."+lang+".md"); ok {
		return trimmed + ".md"
	}
	return path
}
func splitFrontmatter(markdown string) (fm, body string, ok bool) {
	trimmed := strings.TrimSpace(markdown)
	if rest, ok := strings.CutPrefix(trimmed, "---\n"); ok {
		if fm, after, ok := strings.Cut(rest, "\n---"); ok {
			_, body, _ = strings.Cut(after, "\n")
			return fm, body, true
		}
	}
	return "", trimmed, false
}
func extractSourceHash(markdown string) (string, bool) {
	fmText, _, ok := splitFrontmatter(markdown)
	if !ok {
		return "", false
	}
	var fm struct {
		SourceHash string `yaml:"source_hash"`
	}
	if err := yaml.Unmarshal([]byte(fmText), &fm); err != nil || fm.SourceHash == "" {
		return "", false
	}
	return fm.SourceHash, true
}
func markdownBodyIsEmpty(markdown string) bool {
	_, body, _ := splitFrontmatter(markdown)
	return strings.TrimSpace(body) == ""
}
func sha256HexString(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
func strictI18nEnabled() bool {
	v := strings.ToLower(os.Getenv("HUAN_STRICT_I18N"))
	return v == "true" || v == "1" || v == "yes"
}
