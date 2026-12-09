package main

import (
	"fmt"
	"strings"

	"golang.org/x/net/html"
)

// InjectOptions carries parameters for a single HTML injection.
type InjectOptions struct {
	DescriptionMaxLength int
	DefaultOGImage       string
	InjectOG             bool
	InjectTwitter        bool
	PageURL              string // absolute URL of this page
	PageKind             string // "page" | "section" | "home" | "taxonomy" | "term"
	PageTitle            string // page title (already known)
}

// setDefaults fills zero-valued length with default without overriding explicit false booleans.
func (o *InjectOptions) setDefaults() {
	if o.DescriptionMaxLength <= 0 {
		o.DescriptionMaxLength = 160
	}
}

// htmlAnalysis holds the result of a single html.Parse pass over a document:
// existing meta tag identifiers, title text, and the first body node. Body
// text is extracted only when missing descriptions actually need it. The
// analysis is local to one document; no state is retained between builds.
type htmlAnalysis struct {
	existing map[string]bool
	title    string
	body     *html.Node
}

// hasAllRequiredMeta reports whether every meta tag that opts might inject is
// already present in existing. When true, injectHTML is guaranteed to be a no-op.
func hasAllRequiredMeta(existing map[string]bool, opts *InjectOptions) bool {
	if !existing["description"] {
		return false
	}
	if opts.InjectOG {
		if !existing["og:title"] || !existing["og:description"] || !existing["og:url"] || !existing["og:type"] {
			return false
		}
		if opts.DefaultOGImage != "" && !existing["og:image"] {
			return false
		}
	}
	if opts.InjectTwitter {
		if !existing["twitter:card"] || !existing["twitter:title"] || !existing["twitter:description"] {
			return false
		}
	}
	return true
}

// headHasAllMetaZeroParse scans <meta ...> tags in head without building an HTML DOM.
// Returns true only when it can prove every required meta tag is present; any
// comment or missing tag returns false so the caller falls back to html.Parse.
func headHasAllMetaZeroParse(head string, opts *InjectOptions) bool {
	if strings.Contains(head, "<!--") {
		return false
	}
	var hasDesc, hasOGTitle, hasOGDesc, hasOGURL, hasOGType, hasOGImg, hasTWCard, hasTWTitle, hasTWDesc bool
	mark := func(val string) {
		switch val {
		case "description":
			hasDesc = true
		case "og:title":
			hasOGTitle = true
		case "og:description":
			hasOGDesc = true
		case "og:url":
			hasOGURL = true
		case "og:type":
			hasOGType = true
		case "og:image":
			hasOGImg = true
		case "twitter:card":
			hasTWCard = true
		case "twitter:title":
			hasTWTitle = true
		case "twitter:description":
			hasTWDesc = true
		}
	}
	for i := 0; i < len(head); {
		idx := strings.Index(head[i:], "<meta")
		if idx < 0 {
			break
		}
		start := i + idx + 5
		if start >= len(head) {
			break
		}
		c := head[start]
		if c != ' ' && c != '\t' && c != '\n' && c != '\r' {
			i = start
			continue
		}
		end := strings.IndexByte(head[start:], '>')
		if end < 0 {
			return false
		}
		tag := head[start : start+end]
		i = start + end + 1
		for p := 0; p < len(tag); {
			for p < len(tag) && (tag[p] == ' ' || tag[p] == '\t' || tag[p] == '\n' || tag[p] == '\r' || tag[p] == '/') {
				p++
			}
			ks := p
			for p < len(tag) && tag[p] != '=' && tag[p] != ' ' && tag[p] != '\t' && tag[p] != '\n' && tag[p] != '\r' {
				p++
			}
			key := tag[ks:p]
			for p < len(tag) && (tag[p] == ' ' || tag[p] == '\t') {
				p++
			}
			if p >= len(tag) || tag[p] != '=' {
				continue
			}
			p++
			for p < len(tag) && (tag[p] == ' ' || tag[p] == '\t') {
				p++
			}
			if p >= len(tag) {
				break
			}
			var val string
			if tag[p] == '"' || tag[p] == '\'' {
				q := tag[p]
				p++
				vs := p
				for p < len(tag) && tag[p] != q {
					p++
				}
				val = tag[vs:p]
				if p < len(tag) {
					p++
				}
			} else {
				vs := p
				for p < len(tag) && tag[p] != ' ' && tag[p] != '\t' && tag[p] != '\n' && tag[p] != '\r' {
					p++
				}
				val = tag[vs:p]
			}
			if strings.EqualFold(key, "name") || strings.EqualFold(key, "property") {
				mark(val)
			}
		}
	}
	if !hasDesc {
		return false
	}
	if opts.InjectOG {
		if !hasOGTitle || !hasOGDesc || !hasOGURL || !hasOGType {
			return false
		}
		if opts.DefaultOGImage != "" && !hasOGImg {
			return false
		}
	}
	if opts.InjectTwitter {
		if !hasTWCard || !hasTWTitle || !hasTWDesc {
			return false
		}
	}
	return true
}

// analyzeHTMLFast parses only up to </head> first; if all required meta tags are
// already present in <head>, or if no description tag is missing (so body plainText
// is not needed), it avoids parsing the full HTML body.
func analyzeHTMLFast(src string, opts *InjectOptions) (*htmlAnalysis, bool) {
	headClose := strings.Index(src, "</head>")
	if headClose < 0 {
		headClose = strings.Index(src, "</HEAD>")
	}
	if headClose < 0 {
		return nil, true // injectHTML requires </head>; nothing to inject
	}
	if headHasAllMetaZeroParse(src[:headClose], opts) {
		return nil, true
	}
	headAnalysis := analyzeHTML(src[:headClose+7])
	if hasAllRequiredMeta(headAnalysis.existing, opts) {
		return headAnalysis, true
	}
	needBodyDesc := !headAnalysis.existing["description"] ||
		(opts.InjectOG && !headAnalysis.existing["og:description"]) ||
		(opts.InjectTwitter && !headAnalysis.existing["twitter:description"])
	if !needBodyDesc {
		return headAnalysis, false
	}
	return analyzeHTML(src), false
}

// analyzeHTML parses src once and collects meta tag identifiers (whole
// document), the first non-empty <title> text, and the first <body> node.
// Keeping html.Parse preserves its correction of malformed HTML and the
// existing whole-document meta-tag lookup semantics.
func analyzeHTML(src string) *htmlAnalysis {
	a := &htmlAnalysis{existing: make(map[string]bool)}
	doc, err := html.Parse(strings.NewReader(src))
	if err != nil {
		return a
	}

	// Single walk: collect meta identifiers and the title.
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n == nil {
			return
		}
		if n.Type == html.ElementNode {
			switch n.Data {
			case "meta":
				if name := getAttr(n, "name"); name != "" {
					a.existing[name] = true
				}
				if prop := getAttr(n, "property"); prop != "" {
					a.existing[prop] = true
				}
			case "title":
				if a.title == "" && n.FirstChild != nil {
					a.title = strings.TrimSpace(n.FirstChild.Data)
				}
			case "body":
				if a.body == nil {
					a.body = n
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)

	return a
}

// plainText follows the original DOM walk, including ignored subtrees and
// trimmed text-node boundaries. Callers requesting descriptions invoke it once.
func (a *htmlAnalysis) plainText() string {
	if a.body == nil {
		return ""
	}
	var buf strings.Builder
	var extract func(*html.Node)
	extract = func(n *html.Node) {
		if n == nil {
			return
		}
		if n.Type == html.ElementNode {
			switch n.Data {
			case "style", "script", "nav", "header", "footer":
				return
			}
		}
		if n.Type == html.TextNode {
			if text := strings.TrimSpace(n.Data); text != "" {
				if buf.Len() > 0 {
					buf.WriteString(" ")
				}
				buf.WriteString(text)
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			extract(c)
		}
	}
	extract(a.body)
	return strings.TrimSpace(buf.String())
}

// InjectHTML scans HTML <head>, checks existing tags, and injects missing ones.
// Returns modified HTML. If src has no <head>, returns src unchanged.
func InjectHTML(src string, opts *InjectOptions) (string, error) {
	return injectHTML(src, opts, nil)
}

// injectHTML is InjectHTML with an optional precomputed analysis (nil = parse).
func injectHTML(src string, opts *InjectOptions, a *htmlAnalysis) (string, error) {
	if opts == nil {
		return src, nil
	}
	opts.setDefaults()

	if a == nil {
		a = analyzeHTML(src)
	}
	existing := a.existing

	// Plain text of <body>, extracted at most once per document.
	descText := ""
	descDone := false
	description := func() string {
		if !descDone {
			descDone = true
			if bodyText := a.plainText(); bodyText != "" {
				descText = TruncateToWordBoundary(bodyText, opts.DescriptionMaxLength)
			}
		}
		return descText
	}

	// Build missing tags
	var tags []string

	// description
	if _, has := existing["description"]; !has {
		if desc := description(); desc != "" {
			tags = append(tags, fmt.Sprintf(`<meta name="description" content="%s">`, html.EscapeString(desc)))
		}
	}

	if opts.InjectOG {
		// og:title
		if _, has := existing["og:title"]; !has && opts.PageTitle != "" {
			tags = append(tags, fmt.Sprintf(`<meta property="og:title" content="%s">`, html.EscapeString(opts.PageTitle)))
		}

		// og:description
		if _, has := existing["og:description"]; !has {
			if desc := description(); desc != "" {
				tags = append(tags, fmt.Sprintf(`<meta property="og:description" content="%s">`, html.EscapeString(desc)))
			}
		}

		// og:url
		if _, has := existing["og:url"]; !has && opts.PageURL != "" {
			tags = append(tags, fmt.Sprintf(`<meta property="og:url" content="%s">`, html.EscapeString(opts.PageURL)))
		}

		// og:type
		if _, has := existing["og:type"]; !has {
			ogType := "website"
			if opts.PageKind == "page" {
				ogType = "article"
			}
			tags = append(tags, fmt.Sprintf(`<meta property="og:type" content="%s">`, ogType))
		}

		// og:image
		if _, has := existing["og:image"]; !has && opts.DefaultOGImage != "" {
			tags = append(tags, fmt.Sprintf(`<meta property="og:image" content="%s">`, html.EscapeString(opts.DefaultOGImage)))
		}
	}

	if opts.InjectTwitter {
		// twitter:card
		if _, has := existing["twitter:card"]; !has {
			tags = append(tags, `<meta name="twitter:card" content="summary_large_image">`)
		}

		// twitter:title
		if _, has := existing["twitter:title"]; !has && opts.PageTitle != "" {
			tags = append(tags, fmt.Sprintf(`<meta name="twitter:title" content="%s">`, html.EscapeString(opts.PageTitle)))
		}

		// twitter:description
		if _, has := existing["twitter:description"]; !has {
			if desc := description(); desc != "" {
				tags = append(tags, fmt.Sprintf(`<meta name="twitter:description" content="%s">`, html.EscapeString(desc)))
			}
		}
	}

	if len(tags) == 0 {
		return src, nil
	}

	// Inject before </head>
	headClose := strings.Index(src, "</head>")
	if headClose < 0 {
		return src, nil
	}

	comment := "\n<!-- huan seo-injector -->\n"
	injection := comment + strings.Join(tags, "\n") + "\n"
	return src[:headClose] + injection + src[headClose:], nil
}

// ExtractExistingTags returns a set of already-present meta tag identifiers.
// Key for name-based: name attribute value. Key for property-based: property attribute value.
func ExtractExistingTags(htmlSrc string) map[string]bool {
	return analyzeHTML(htmlSrc).existing
}

// ExtractPlainText extracts all text content from <body> of an HTML document.
func ExtractPlainText(htmlSrc string) string {
	return analyzeHTML(htmlSrc).plainText()
}

// TruncateToWordBoundary truncates text to at most maxLen runes (never splitting
// a multi-byte UTF-8 rune) at the last space boundary when available.
func TruncateToWordBoundary(text string, maxLen int) string {
	if maxLen <= 0 {
		return ""
	}
	runes := []rune(text)
	if len(runes) <= maxLen {
		return text
	}
	trimmed := string(runes[:maxLen])
	if idx := strings.LastIndex(trimmed, " "); idx > 0 {
		return trimmed[:idx]
	}
	return trimmed
}

func getAttr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}
