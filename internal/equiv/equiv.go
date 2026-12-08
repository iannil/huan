// Package equiv provides HTML/SEO/AI field comparison utilities against Hugo.
package equiv

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"golang.org/x/net/html"
)

// Mode selects which equivalence check to run.
type Mode string

const (
	ModeByte       Mode = "byte"
	ModeNormalized Mode = "normalized"
	ModeSEO        Mode = "seo"
	ModeAI         Mode = "ai"
)

// Report is the output of a single mode comparison over two directories.
type Report struct {
	Mode                                         Mode
	Identical                                    int
	Differing, Whitelisted, MissingInA, ExtraInA []string
}

// Pass reports whether this mode's gate is satisfied.
func (r Report) Pass() bool {
	return r.Mode == ModeByte || (len(r.Differing) == 0 && len(r.MissingInA) == 0 && len(r.ExtraInA) == 0)
}

// FormatSummary returns a human-readable summary line.
func (r Report) FormatSummary() string {
	status := "PASS"
	if !r.Pass() {
		status = "FAIL"
	}
	return fmt.Sprintf("[%s] mode=%s identical=%d differing=%d whitelisted=%d missing=%d extra=%d",
		status, r.Mode, r.Identical, len(r.Differing), len(r.Whitelisted), len(r.MissingInA), len(r.ExtraInA))
}

// CompareDirs runs mode across .html/.htm/.xml files in dirA and dirB.
func CompareDirs(mode Mode, dirA, dirB string, allowlist map[string]bool) (Report, error) {
	r := Report{Mode: mode}
	setA, err := collectFiles(dirA)
	if err != nil {
		return r, err
	}
	setB, err := collectFiles(dirB)
	if err != nil {
		return r, err
	}
	for f := range setB {
		if !setA[f] {
			r.MissingInA = append(r.MissingInA, f)
		}
	}
	for f := range setA {
		if !setB[f] {
			r.ExtraInA = append(r.ExtraInA, f)
			continue
		}
		a, err := os.ReadFile(filepath.Join(dirA, f))
		if err != nil {
			return r, fmt.Errorf("read %s in dirA: %w", f, err)
		}
		b, err := os.ReadFile(filepath.Join(dirB, f))
		if err != nil {
			return r, fmt.Errorf("read %s in dirB: %w", f, err)
		}
		var eq bool
		switch mode {
		case ModeByte:
			eq = string(a) == string(b)
		case ModeNormalized:
			eq = NormalizeHTML(string(a)) == NormalizeHTML(string(b))
		case ModeSEO:
			eq = ExtractSEO(string(a)).Equal(ExtractSEO(string(b)))
		case ModeAI:
			eq = ExtractAI(string(a)).Equal(ExtractAI(string(b)))
		}
		if eq {
			r.Identical++
		} else if allowlist[f] {
			r.Whitelisted = append(r.Whitelisted, f)
		} else {
			r.Differing = append(r.Differing, f)
		}
	}
	sort.Strings(r.Differing)
	sort.Strings(r.MissingInA)
	sort.Strings(r.ExtraInA)
	return r, nil
}

func collectFiles(root string) (map[string]bool, error) {
	out := map[string]bool{}
	err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		switch filepath.Ext(rel) {
		case ".html", ".htm", ".xml":
			out[filepath.ToSlash(rel)] = true
		}
		return nil
	})
	return out, err
}

// NormalizeHTML returns a canonical form of HTML for structural comparison.
func NormalizeHTML(in string) string {
	doc, err := html.Parse(strings.NewReader(in))
	if err != nil {
		return in
	}
	var buf bytes.Buffer
	var crawl func(*html.Node)
	crawl = func(n *html.Node) {
		switch n.Type {
		case html.DocumentNode:
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				crawl(c)
			}
		case html.ElementNode:
			lower := strings.ToLower(n.Data)
			if lower == "html" || lower == "head" || lower == "body" {
				for c := n.FirstChild; c != nil; c = c.NextSibling {
					crawl(c)
				}
				return
			}
			buf.WriteString("<" + n.Data)
			attrs := slices.Clone(n.Attr)
			sort.Slice(attrs, func(i, j int) bool { return attrs[i].Key < attrs[j].Key })
			for _, a := range attrs {
				buf.WriteString(" " + a.Key)
				if a.Val != "" {
					buf.WriteString(`="` + html.EscapeString(a.Val) + `"`)
				}
			}
			switch lower {
			case "area", "base", "br", "col", "embed", "hr", "img", "input", "link", "meta", "param", "source", "track", "wbr":
				buf.WriteString("/>")
			default:
				buf.WriteByte('>')
				for c := n.FirstChild; c != nil; c = c.NextSibling {
					crawl(c)
				}
				buf.WriteString("</" + n.Data + ">")
			}
		case html.TextNode:
			if folded := strings.TrimSpace(n.Data); folded != "" {
				buf.WriteString(html.EscapeString(folded))
			}
		}
	}
	crawl(doc)
	return buf.String()
}

// Heading is a single h1-h6 entry.
type Heading struct {
	Level int
	Text  string
}

// Link captures href and nofollow status for SEO link graph comparison.
type Link struct {
	Href     string
	Nofollow bool
}

// SEOFields is the set of HTML fields that affect SEO.
type SEOFields struct {
	Title, Description, Canonical, Robots string
	OG, Twitter                           map[string]string
	Headings                              []Heading
	JSONLD                                []string
	Links                                 []Link
}

// Equal reports whether two SEOFields are field-by-field equivalent.
func (s SEOFields) Equal(o SEOFields) bool {
	return s.Title == o.Title && s.Description == o.Description && s.Canonical == o.Canonical && s.Robots == o.Robots &&
		maps.Equal(s.OG, o.OG) && maps.Equal(s.Twitter, o.Twitter) &&
		slices.Equal(s.Headings, o.Headings) && slices.Equal(s.JSONLD, o.JSONLD) && slices.Equal(s.Links, o.Links)
}

// ExtractSEO parses HTML and returns normalized SEO fields.
func ExtractSEO(htmlSrc string) SEOFields {
	out := SEOFields{OG: map[string]string{}, Twitter: map[string]string{}}
	doc, err := html.Parse(strings.NewReader(htmlSrc))
	if err != nil {
		return out
	}
	walkNodes(doc, func(n *html.Node) {
		if n.Type != html.ElementNode {
			return
		}
		switch tag := strings.ToLower(n.Data); tag {
		case "title":
			out.Title = collapseWS(textOf(n))
		case "meta":
			name, prop, content := getAttr(n, "name"), getAttr(n, "property"), getAttr(n, "content")
			switch {
			case name == "description":
				out.Description = content
			case name == "robots":
				out.Robots = content
			case strings.HasPrefix(prop, "og:"):
				out.OG[prop] = content
			case strings.HasPrefix(name, "twitter:"):
				out.Twitter[name] = content
			}
		case "link":
			if getAttr(n, "rel") == "canonical" {
				out.Canonical = getAttr(n, "href")
			}
		case "h1", "h2", "h3", "h4", "h5", "h6":
			out.Headings = append(out.Headings, Heading{Level: int(tag[1] - '0'), Text: collapseWS(textOf(n))})
		case "script":
			if getAttr(n, "type") == "application/ld+json" {
				raw := strings.TrimSpace(textOf(n))
				var v any
				if json.Unmarshal([]byte(raw), &v) == nil {
					if b, err := json.Marshal(v); err == nil {
						raw = string(b)
					}
				}
				out.JSONLD = append(out.JSONLD, raw)
			}
		case "a":
			if href := getAttr(n, "href"); href != "" {
				out.Links = append(out.Links, Link{Href: href, Nofollow: getAttr(n, "rel") == "nofollow"})
			}
		}
	})
	return out
}

// AIFields is the set of HTML fields that affect LLM crawler friendliness.
type AIFields struct {
	MainText         string
	Outline          []Heading
	JSONLD, NavLinks []string
	Semantic         map[string]bool
}

// Equal reports whether two AIFields are field-by-field equivalent.
func (a AIFields) Equal(o AIFields) bool {
	return a.MainText == o.MainText && slices.Equal(a.Outline, o.Outline) &&
		slices.Equal(a.JSONLD, o.JSONLD) && maps.Equal(a.Semantic, o.Semantic) && slices.Equal(a.NavLinks, o.NavLinks)
}

// ExtractAI parses HTML and returns AI-friendliness fields.
func ExtractAI(htmlSrc string) AIFields {
	out := AIFields{Semantic: map[string]bool{}}
	doc, err := html.Parse(strings.NewReader(htmlSrc))
	if err != nil {
		return out
	}
	var mainText, articleText, divMainText string
	walkNodes(doc, func(n *html.Node) {
		if n.Type != html.ElementNode {
			return
		}
		tag := strings.ToLower(n.Data)
		switch tag {
		case "header", "nav", "main", "article", "section", "footer", "aside":
			out.Semantic[tag] = true
		case "h1", "h2", "h3", "h4", "h5", "h6":
			out.Outline = append(out.Outline, Heading{Level: int(tag[1] - '0'), Text: textOf(n)})
		case "script":
			if getAttr(n, "type") == "application/ld+json" {
				out.JSONLD = append(out.JSONLD, strings.TrimSpace(textOf(n)))
			}
		}
		if tag == "nav" {
			walkNodes(n, func(c *html.Node) {
				if c != n && c.Type == html.ElementNode && strings.ToLower(c.Data) == "a" {
					if href := getAttr(c, "href"); href != "" {
						out.NavLinks = append(out.NavLinks, href)
					}
				}
			})
		}
		if tag == "main" && mainText == "" {
			mainText = collapseWS(textOf(n))
		} else if tag == "article" && articleText == "" {
			articleText = collapseWS(textOf(n))
		} else if tag == "div" && slices.Contains(strings.Fields(getAttr(n, "class")), "main") && divMainText == "" {
			divMainText = collapseWS(textOf(n))
		}
	})
	if mainText != "" {
		out.MainText = mainText
	} else if articleText != "" {
		out.MainText = articleText
	} else {
		out.MainText = divMainText
	}
	return out
}

func walkNodes(n *html.Node, fn func(*html.Node)) {
	if n == nil {
		return
	}
	fn(n)
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		walkNodes(c, fn)
	}
}

func getAttr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

func textOf(n *html.Node) string {
	var buf strings.Builder
	walkNodes(n, func(node *html.Node) {
		if node.Type == html.TextNode {
			buf.WriteString(node.Data)
		}
	})
	return strings.TrimSpace(buf.String())
}

func collapseWS(s string) string { return strings.Join(strings.Fields(s), " ") }
