package build

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"html/template"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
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

// ResolveRSSOutput returns the RSS template name for a section/home page.
func ResolveRSSOutput(*content.Page) string { return "_default/rss.xml" }

// BuildSitemapContext creates a root context for sitemap rendering.
func BuildSitemapContext(siteCtx *tmpl.SiteContext, _ map[*content.Page]*tmpl.Context, _ *content.Site, _ *config.Config) *tmpl.Context {
	return &tmpl.Context{Kind: "home", Site: siteCtx, Params: map[string]interface{}{}, Data: siteCtx.Data, Pages: siteCtx.Pages}
}

// FindHomeContext returns the home page context.
func FindHomeContext(lookup map[*content.Page]*tmpl.Context, site *content.Site) *tmpl.Context {
	for _, p := range site.Pages {
		if p.Kind == "home" {
			return lookup[p]
		}
	}
	return nil
}

// FilterMainSections returns pages whose Section is in mainSections.
func FilterMainSections(pages tmpl.PageSlice, mainSections []string) tmpl.PageSlice {
	sectionSet := make(map[string]bool, len(mainSections))
	for _, s := range mainSections {
		sectionSet[s] = true
	}
	var result tmpl.PageSlice
	for _, item := range pages {
		if c := tmpl.AsCtx(item); c != nil && sectionSet[c.Section] {
			result = append(result, c)
		}
	}
	return result
}

func pageBounds(n, pageSize, pageNum int) (int, int) {
	start := min((pageNum-1)*pageSize, n)
	return start, min(start+pageSize, n)
}

// CloneContextForPagination returns a shallow copy of homeCtx with a Paginator for pageNum.
func CloneContextForPagination(homeCtx *tmpl.Context, allItems tmpl.PageSlice, pageSize, pageNum, totalPages int) *tmpl.Context {
	start, end := pageBounds(len(allItems), pageSize, pageNum)
	ctx := *homeCtx
	pager := &tmpl.PaginatorContext{
		PageNumber: pageNum, URL: fmt.Sprintf("/page/%d/", pageNum), Pages: allItems[start:end],
		TotalPages: totalPages, PagerSize: pageSize, HasPrev: pageNum > 1, HasNext: pageNum < totalPages,
	}
	pager.Prev, pager.Next = pager, pager
	if pager.HasPrev {
		ps, pe := pageBounds(len(allItems), pageSize, pageNum-1)
		prevURL := "/"
		if pageNum-1 > 1 {
			prevURL = fmt.Sprintf("/page/%d/", pageNum-1)
		}
		pager.Prev = &tmpl.PaginatorContext{PageNumber: pageNum - 1, URL: prevURL, Pages: allItems[ps:pe], HasNext: true}
	}
	if pager.HasNext {
		ns, ne := pageBounds(len(allItems), pageSize, pageNum+1)
		pager.Next = &tmpl.PaginatorContext{PageNumber: pageNum + 1, URL: fmt.Sprintf("/page/%d/", pageNum+1), Pages: allItems[ns:ne], HasPrev: true}
	}
	tmpl.SetPaginator(&ctx, pager)
	return &ctx
}

// DetectThemeName returns the first subdirectory under sourceDir/themes, or "".
func DetectThemeName(sourceDir string) string {
	entries, err := os.ReadDir(filepath.Join(sourceDir, "themes"))
	if err != nil {
		return ""
	}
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
		case keepCJK && ((r >= 0x4E00 && r <= 0x9FFF) || (r >= 0x3040 && r <= 0x30FF) || (r >= 0x3400 && r <= 0x4DBF)):
			b.WriteRune(r)
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' || r == '/':
			b.WriteRune(r)
		default:
			b.WriteString(url.PathEscape(string(r)))
		}
	}
	return b.String()
}

// URLEscape urlizes a tag for filesystem paths (preserving CJK characters).
func URLEscape(s string) string { return urlEscape(s, true) }

// URLEscapeForURL urlizes a tag for HTML/XML URLs (percent-encoding CJK characters).
func URLEscapeForURL(s string) string { return urlEscape(s, false) }

func newestPageDate(pages tmpl.PageSlice) time.Time {
	var latest time.Time
	for _, item := range pages {
		if c := tmpl.AsCtx(item); c != nil {
			if c.Lastmod.After(latest) {
				latest = c.Lastmod
			}
			if c.Date.After(latest) {
				latest = c.Date
			}
		}
	}
	return latest
}

// BuildTaxonomyContext creates the context for /tags/ (terms listing).
func BuildTaxonomyContext(siteCtx *tmpl.SiteContext, lookup map[*content.Page]*tmpl.Context, site *content.Site, cfg *config.Config) *tmpl.Context {
	tags, ok := site.Taxonomies["tags"]
	if !ok || len(tags) == 0 {
		return nil
	}
	dataTerms := make([]tmpl.TermSummaryExternal, 0, len(tags))
	for term, pages := range tags {
		var ps tmpl.PageSlice
		for _, p := range pages {
			if c, ok := lookup[p]; ok {
				ps = append(ps, c)
			}
		}
		dataTerms = append(dataTerms, tmpl.TermSummaryExternal{Name: term, Pages: ps, Count: len(ps)})
	}
	sort.Slice(dataTerms, func(i, j int) bool {
		if dataTerms[i].Count != dataTerms[j].Count {
			return dataTerms[i].Count > dataTerms[j].Count
		}
		return dataTerms[i].Name < dataTerms[j].Name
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
	sort.SliceStable(stubs, func(i, j int) bool {
		a, b := tmpl.AsCtx(stubs[i]), tmpl.AsCtx(stubs[j])
		if a == nil || b == nil {
			return false
		}
		if !a.Date.Equal(b.Date) {
			return a.Date.After(b.Date)
		}
		return coll.CompareString(a.Title, b.Title) < 0
	})
	var taxDate time.Time
	if len(stubs) > 0 {
		if first := tmpl.AsCtx(stubs[0]); first != nil {
			taxDate = first.Date
		}
	}
	permURL := siteCtx.BaseURL + "tags/"
	return &tmpl.Context{
		Kind: "taxonomy", Title: "Tags", Section: "tags", Date: taxDate, Site: siteCtx,
		Data: &tmpl.DataAccessor{Terms: tmpl.TermsList(dataTerms), Plural: "tags"}, Scratch: tmpl.NewScratch(),
		DataTerms: dataTerms, RegularPages: stubs, Pages: stubs, RelPermalink: "/tags/", Permalink: permURL,
		OutputFormats: tmpl.DefaultPageOutputFormats(permURL, "/tags/"),
	}
}

// BuildEmptyTaxonomyContext creates a context for an empty taxonomy listing (e.g. /categories/).
func BuildEmptyTaxonomyContext(siteCtx *tmpl.SiteContext, title, plural string) *tmpl.Context {
	relURL, permURL := "/"+plural+"/", siteCtx.BaseURL+plural+"/"
	return &tmpl.Context{
		Kind: "taxonomy", Title: title, Section: plural, Site: siteCtx,
		Data: &tmpl.DataAccessor{Terms: tmpl.TermsList{}, Plural: plural}, Scratch: tmpl.NewScratch(),
		RegularPages: tmpl.PageSlice{}, Pages: tmpl.PageSlice{}, RelPermalink: relURL, Permalink: permURL,
		OutputFormats: tmpl.DefaultPageOutputFormats(permURL, relURL),
	}
}

// BuildTermContext creates the context for /tags/{tag}/ (single term page).
func BuildTermContext(siteCtx *tmpl.SiteContext, _ map[*content.Page]*tmpl.Context, site *content.Site, cfg *config.Config, term string, pages tmpl.PageSlice) *tmpl.Context {
	enc := URLEscapeForURL(term)
	relURL, permURL := "/tags/"+enc+"/", siteCtx.BaseURL+"tags/"+enc+"/"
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
	return &tmpl.Context{
		Kind: "term", Title: title, Section: "tags", Date: newestPageDate(pages), Site: siteCtx,
		Data: &tmpl.DataAccessor{Pages: listed, Plural: "tags"}, Scratch: tmpl.NewScratch(),
		RegularPages: listed, Pages: listed, RelPermalink: relURL, Permalink: permURL,
		OutputFormats: tmpl.DefaultPageOutputFormats(permURL, relURL),
	}
}

// ResolveTemplateName maps a page to its template using Hugo's lookup rules.
func ResolveTemplateName(tmpls *template.Template, p *content.Page) string {
	switch p.Kind {
	case "home":
		if tmpls.Lookup("index.html") != nil {
			return "index.html"
		}
		return "_default/list.html"
	case "section":
		return lookupScopedTemplate(tmpls, p, "list.html")
	case "page":
		return lookupScopedTemplate(tmpls, p, "single.html")
	default:
		return ""
	}
}

func lookupScopedTemplate(tmpls *template.Template, p *content.Page, file string) string {
	for _, prefix := range []string{p.Type, p.Section, "_default"} {
		if prefix != "" && tmpls.Lookup(prefix+"/"+file) != nil {
			return prefix + "/" + file
		}
	}
	return ""
}

// --- HTML summary & word count ---

// TruncateHTMLByWords truncates HTML to the first N words and closes open tags.
func TruncateHTMLByWords(htmlStr string, n int) string {
	if n <= 0 {
		return htmlStr
	}
	var buf bytes.Buffer
	var openTags []string
	count, inWord, runes := 0, false, []rune(htmlStr)
	for i := 0; i < len(runes); {
		r := runes[i]
		if r == '<' {
			if count >= n && inWord {
				return finalizeTruncated(buf.String(), openTags)
			}
			inWord = false
			end := -1
			for k := i; k < len(runes); k++ {
				if runes[k] == '>' {
					end = k
					break
				}
			}
			if end < 0 {
				buf.WriteString(string(runes[i:]))
				return finalizeTruncated(buf.String(), openTags)
			}
			tagStr := string(runes[i+1 : end])
			buf.WriteString("<" + tagStr + ">")
			if len(tagStr) > 0 && tagStr[0] == '/' {
				if len(openTags) > 0 {
					openTags = openTags[:len(openTags)-1]
				}
			} else if isOpeningNonVoidTag(tagStr) {
				if name := tagName(tagStr); name != "" {
					openTags = append(openTags, name)
				}
			}
			i = end + 1
			continue
		}
		if r >= 0x4E00 {
			if count >= n && inWord {
				return finalizeTruncated(buf.String(), openTags)
			}
			count++
			buf.WriteRune(r)
			inWord = false
			i++
			if count >= n {
				return finalizeTruncated(buf.String(), openTags)
			}
			continue
		}
		if r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '　' {
			if count >= n && inWord {
				return finalizeTruncated(buf.String(), openTags)
			}
			inWord = false
			buf.WriteRune(r)
			i++
			continue
		}
		if !inWord {
			if count >= n {
				return finalizeTruncated(buf.String(), openTags)
			}
			count++
			inWord = true
		}
		buf.WriteRune(r)
		i++
	}
	return htmlStr
}

// TruncateHTMLToBlockBoundary mirrors Hugo's ExtractSummaryFromHTML at </p> boundaries.
func TruncateHTMLToBlockBoundary(htmlStr string, n int) string {
	if n <= 0 {
		return htmlStr
	}
	count := 0
	for j := 0; j < len(htmlStr); {
		closingIndex := strings.Index(htmlStr[j:], "</p>")
		if closingIndex == -1 {
			break
		}
		segment, wi := htmlStr[j:j+closingIndex], 0
		for i, r := range segment {
			if unicode.IsSpace(r) || i+utf8.RuneLen(r) == len(segment) {
				count += hugoCountWord(segment[wi:i])
				wi = i
				if count >= n {
					break
				}
			}
		}
		if count >= n {
			return closeUnclosedTags(htmlStr[:j+closingIndex+4])
		}
		j += closingIndex + 3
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
		if strings.HasPrefix(trimmed, "/") {
			closeName := strings.ToLower(strings.TrimSpace(trimmed[1:]))
			for k := len(stack) - 1; k >= 0; k-- {
				if stack[k] == closeName {
					stack = stack[:k]
					break
				}
			}
		} else if trimmed != "" && isOpeningNonVoidTag(trimmed) {
			if name := tagName(trimmed); name != "" {
				stack = append(stack, name)
			}
		}
		i = start + gt + 1
	}
	if len(stack) == 0 {
		return truncated
	}
	return finalizeTruncated(truncated, stack)
}

var (
	hugoHTMLTagRe  = regexp.MustCompile(`^</?[A-Za-z]+>?$`)
	hugoHTMLAttrRe = regexp.MustCompile(`^[A-Za-z]+=["']`)
)

func hugoCountWord(word string) int {
	word = strings.TrimSpace(word)
	if word == "" || word == ">" || hugoHTMLTagRe.MatchString(word) || hugoHTMLAttrRe.MatchString(word) {
		return 0
	}
	stripped := StripHTMLTagsForSummary(word)
	rc := utf8.RuneCountInString(stripped)
	if len(stripped) == rc {
		return 1
	}
	return rc
}

func finalizeTruncated(s string, openTags []string) string {
	var b strings.Builder
	b.WriteString(s)
	for j := len(openTags) - 1; j >= 0; j-- {
		b.WriteString("</" + openTags[j] + ">")
	}
	return b.String()
}

func isOpeningNonVoidTag(tagStr string) bool {
	t := strings.TrimSpace(tagStr)
	return !strings.HasPrefix(t, "!") && !strings.HasPrefix(t, "?") && !strings.HasSuffix(t, "/") && !isVoidTagName(t)
}

func isVoidTagName(tagStr string) bool {
	switch tagName(tagStr) {
	case "br", "hr", "img", "input", "meta", "link", "area", "base", "col", "embed", "param", "source", "track", "wbr":
		return true
	}
	return false
}

func tagName(tagStr string) string {
	s := strings.TrimPrefix(strings.TrimSpace(tagStr), "/")
	if idx := strings.IndexAny(s, " /"); idx > 0 {
		s = s[:idx]
	}
	return strings.ToLower(s)
}

// StripHTMLTagsForSummary strips HTML tags (including trailing unclosed tag fragments).
func StripHTMLTagsForSummary(s string) string {
	var sb strings.Builder
	inTag := false
	for _, r := range s {
		switch {
		case r == '<':
			inTag = true
		case r == '>':
			inTag = false
		case !inTag:
			sb.WriteRune(r)
		}
	}
	return sb.String()
}

// CountWordsInPlain counts words using Hugo's CJK-aware algorithm.
func CountWordsInPlain(s string) int {
	count := 0
	for _, w := range strings.Fields(s) {
		if rc := utf8.RuneCountInString(w); len(w) == rc {
			count++
		} else {
			count += rc
		}
	}
	return count
}

// --- asset integrity gates ---

var assetFileExts = map[string]struct{}{
	".avif": {}, ".bmp": {}, ".css": {}, ".csv": {}, ".eot": {}, ".epub": {}, ".flac": {}, ".gif": {},
	".htm": {}, ".html": {}, ".ico": {}, ".jpeg": {}, ".jpg": {}, ".js": {}, ".json": {}, ".map": {},
	".m4a": {}, ".mjs": {}, ".mov": {}, ".mp3": {}, ".mp4": {}, ".ogg": {}, ".otf": {}, ".pdf": {},
	".png": {}, ".svg": {}, ".ttf": {}, ".txt": {}, ".wav": {}, ".wasm": {}, ".webm": {}, ".webmanifest": {},
	".webp": {}, ".woff": {}, ".woff2": {}, ".xml": {}, ".zip": {},
}

type assetRefs struct {
	mu   sync.Mutex
	seen map[string]struct{}
}

func newAssetRefs() *assetRefs { return &assetRefs{seen: map[string]struct{}{}} }

func (a *assetRefs) record(urlPath string) {
	if a == nil || !looksLikeAsset(urlPath) {
		return
	}
	a.mu.Lock()
	a.seen[urlPath] = struct{}{}
	a.mu.Unlock()
}

func (a *assetRefs) sorted() []string {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]string, 0, len(a.seen))
	for p := range a.seen {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

func looksLikeAsset(urlPath string) bool {
	if !strings.HasPrefix(urlPath, "/") || strings.HasPrefix(urlPath, "//") {
		return false
	}
	clean, _, _ := strings.Cut(urlPath, "?")
	clean, _, _ = strings.Cut(clean, "#")
	_, ok := assetFileExts[strings.ToLower(filepath.Ext(clean))]
	return ok
}

func assetCheckDisabled() bool {
	v := strings.TrimSpace(os.Getenv("HUAN_ASSET_CHECK"))
	return strings.EqualFold(v, "off") || strings.EqualFold(v, "warn") || v == "0"
}

func (p *pipeline) checkReferencedAssets() error {
	var missing []string
	for _, ref := range p.assetRefs.sorted() {
		clean, _, _ := strings.Cut(ref, "?")
		clean, _, _ = strings.Cut(clean, "#")
		if strings.Contains(clean, "%") {
			if unescaped, err := url.PathUnescape(clean); err == nil {
				clean = unescaped
			}
		}
		if !p.outputHasFile(strings.TrimPrefix(clean, "/")) {
			missing = append(missing, ref)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	p.result.MissingAssets = len(missing)
	return p.reportMissingGate(missing, "referenced assets are missing",
		"asset check failed for %s: %d referenced asset(s) are not in the output",
		"Every language output must carry the assets its own pages reference; fix the reference or copy into static/ (or static/<staticRoot>/).")
}

func (p *pipeline) checkStaticParity() error {
	expected, err := expectedStaticFiles(p.opts.SourceDir, p.opts.StaticRoot, p.opts.StaticExclude)
	if err != nil || len(expected) == 0 {
		return err
	}
	var missing []string
	for _, rel := range expected {
		if !p.outputHasFile(rel) {
			missing = append(missing, rel)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	p.result.MissingStatic = len(missing)
	return p.reportMissingGate(missing, "shared static files missing",
		"static parity check failed for %s: %d shared static file(s) are missing",
		"Every language output must contain the same shared static tree (differing only via staticRoot / staticExclude).")
}

func (p *pipeline) reportMissingGate(missing []string, warnDesc, errFmt, guidance string) error {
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
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rootPrefix != "" && strings.HasPrefix(rel, rootPrefix) {
			out = append(out, strings.TrimPrefix(rel, rootPrefix))
			return nil
		}
		for _, ex := range excludes {
			if ex != "" && strings.HasPrefix(rel, ex) {
				return nil
			}
		}
		out = append(out, rel)
		return nil
	})
	sort.Strings(out)
	return out, err
}

// --- i18n strict stale-translation checks ---

// I18nStrictOptions controls stale translation detection.
type I18nStrictOptions struct {
	Enabled     bool
	TargetLangs []string
}

// I18nStaleReport summarizes stale translation sidecars found during build.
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
	if r.Stale > 0 {
		fmt.Fprintf(&b, "  stale (source changed but sidecar not re-translated): %d\n", r.Stale)
		for _, f := range r.StaleFiles {
			b.WriteString("    - " + f + "\n")
		}
	}
	if r.Missing > 0 {
		fmt.Fprintf(&b, "  missing source_hash frontmatter: %d\n", r.Missing)
		for _, f := range r.MissingHashFiles {
			b.WriteString("    - " + f + "\n")
		}
	}
	b.WriteString("\nRe-translate or manually update the listed sidecars to match the current\nsource, then stamp the matching source_hash into their frontmatter.\n\nOr set HUAN_STRICT_I18N=false to bypass (not recommended in CI).")
	return b.String()
}

type staleTranslationSnapshot struct {
	files    map[string]staleTranslationFile
	sidecars []string
}

type staleTranslationFile struct {
	hash, sourceHash         string
	bodyEmpty, hasSourceHash bool
}

func newStaleTranslationSnapshot() *staleTranslationSnapshot {
	return &staleTranslationSnapshot{files: map[string]staleTranslationFile{}}
}

func (s *staleTranslationSnapshot) observe(path string, data []byte) {
	md := string(data)
	file := staleTranslationFile{hash: sha256HexString(data), bodyEmpty: markdownBodyIsEmpty(md)}
	if detectSidecarLang(filepath.Base(path)) != "" {
		file.sourceHash, file.hasSourceHash = extractSourceHash(md)
		s.sidecars = append(s.sidecars, path)
	}
	s.files[path] = file
}

func (s *staleTranslationSnapshot) report(contentDir string) *I18nStaleReport {
	report := &I18nStaleReport{}
	for _, path := range s.sidecars {
		lang := detectSidecarLang(filepath.Base(path))
		source, ok := s.files[stripSidecarLangSuffix(path, lang)]
		if !ok || source.bodyEmpty {
			continue
		}
		sidecar := s.files[path]
		recordStaleTranslation(report, contentDir, path, source.hash, sidecar.sourceHash, sidecar.hasSourceHash)
	}
	return report
}

func recordStaleTranslation(report *I18nStaleReport, contentDir, path, currentHash, sidecarHash string, hasHash bool) {
	rel, _ := filepath.Rel(contentDir, path)
	if !hasHash {
		report.Missing++
		report.MissingHashFiles = append(report.MissingHashFiles, rel)
		return
	}
	report.Checked++
	if currentHash != sidecarHash {
		report.Stale++
		report.StaleFiles = append(report.StaleFiles, rel)
	}
}

func checkStaleTranslations(contentDir string) (*I18nStaleReport, error) {
	report := &I18nStaleReport{}
	err := filepath.WalkDir(contentDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		lang := detectSidecarLang(d.Name())
		if lang == "" {
			return nil
		}
		srcData, err := os.ReadFile(stripSidecarLangSuffix(path, lang))
		if err != nil || markdownBodyIsEmpty(string(srcData)) {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		sidecarHash, hasHash := extractSourceHash(string(data))
		currentHash := ""
		if hasHash {
			currentHash = sha256HexString(srcData)
		}
		recordStaleTranslation(report, contentDir, path, currentHash, sidecarHash, hasHash)
		return nil
	})
	return report, err
}

func detectSidecarLang(name string) string {
	base, ok := strings.CutSuffix(name, ".md")
	if !ok {
		return ""
	}
	dot := strings.LastIndex(base, ".")
	if dot < 0 {
		return ""
	}
	suffix := base[dot+1:]
	if len(suffix) < 2 || len(suffix) > 8 {
		return ""
	}
	for _, r := range suffix {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
			return ""
		}
	}
	return suffix
}

func stripSidecarLangSuffix(path, lang string) string {
	if trimmed, ok := strings.CutSuffix(path, "."+lang+".md"); ok {
		return trimmed + ".md"
	}
	return path
}

func splitFrontmatter(markdown string) (fm, body string, ok bool) {
	trimmed := strings.TrimSpace(markdown)
	rest, ok := strings.CutPrefix(trimmed, "---\n")
	if !ok {
		return "", trimmed, false
	}
	fm, after, ok := strings.Cut(rest, "\n---")
	if !ok {
		return "", trimmed, false
	}
	_, body, _ = strings.Cut(after, "\n")
	return fm, body, true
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

func strictI18nEnabled() bool {
	v := strings.ToLower(os.Getenv("HUAN_STRICT_I18N"))
	return v == "true" || v == "1" || v == "yes"
}

func sha256HexString(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
