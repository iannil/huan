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

type (
	Mode   string
	Report struct {
		Mode                                         Mode
		Identical                                    int
		Differing, Whitelisted, MissingInA, ExtraInA []string
	}
	Heading struct {
		Level int
		Text  string
	}
	Link struct {
		Href     string
		Nofollow bool
	}
	SEOFields struct {
		Title, Description, Canonical, Robots string
		OG, Twitter                           map[string]string
		Headings                              []Heading
		JSONLD                                []string
		Links                                 []Link
	}
	AIFields struct {
		MainText         string
		Outline          []Heading
		JSONLD, NavLinks []string
		Semantic         map[string]bool
	}
)

const (
	ModeByte       Mode = "byte"
	ModeNormalized Mode = "normalized"
	ModeSEO        Mode = "seo"
	ModeAI         Mode = "ai"
)

func (r Report) Pass() bool {
	return r.Mode == ModeByte || (len(r.Differing) == 0 && len(r.MissingInA) == 0 && len(r.ExtraInA) == 0)
}
func (r Report) FormatSummary() string {
	return fmt.Sprintf("[%s] mode=%s identical=%d differing=%d whitelisted=%d missing=%d extra=%d",
		map[bool]string{false: "FAIL", true: "PASS"}[r.Pass()], r.Mode, r.Identical, len(r.Differing), len(r.Whitelisted), len(r.MissingInA), len(r.ExtraInA))
}
func CompareDirs(mode Mode, dirA, dirB string, allowlist map[string]bool) (r Report, err error) {
	r.Mode = mode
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
		sa, sb := string(a), string(b)
		if (mode == ModeByte && sa == sb) || (mode == ModeNormalized && NormalizeHTML(sa) == NormalizeHTML(sb)) ||
			(mode == ModeSEO && ExtractSEO(sa).Equal(ExtractSEO(sb))) || (mode == ModeAI && ExtractAI(sa).Equal(ExtractAI(sb))) {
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
	return out, filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		if rel, _ := filepath.Rel(root, p); slices.Contains([]string{".html", ".htm", ".xml"}, filepath.Ext(rel)) {
			out[filepath.ToSlash(rel)] = true
		}
		return nil
	})
}
func NormalizeHTML(in string) string {
	doc, err := html.Parse(strings.NewReader(in))
	if err != nil {
		return in
	}
	var buf bytes.Buffer
	var crawl func(*html.Node)
	kids := func(n *html.Node) {
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			crawl(c)
		}
	}
	crawl = func(n *html.Node) {
		if n.Type == html.DocumentNode {
			kids(n)
		} else if n.Type == html.TextNode {
			if folded := strings.TrimSpace(n.Data); folded != "" {
				buf.WriteString(html.EscapeString(folded))
			}
		} else if n.Type == html.ElementNode {
			if lower := strings.ToLower(n.Data); lower == "html" || lower == "head" || lower == "body" {
				kids(n)
			} else {
				buf.WriteString("<" + n.Data)
				attrs := slices.Clone(n.Attr)
				sort.Slice(attrs, func(i, j int) bool { return attrs[i].Key < attrs[j].Key })
				for _, a := range attrs {
					buf.WriteString(" " + a.Key)
					if a.Val != "" {
						buf.WriteString(`="` + html.EscapeString(a.Val) + `"`)
					}
				}
				if slices.Contains([]string{"area", "base", "br", "col", "embed", "hr", "img", "input", "link", "meta", "param", "source", "track", "wbr"}, lower) {
					buf.WriteString("/>")
				} else {
					buf.WriteByte('>')
					kids(n)
					buf.WriteString("</" + n.Data + ">")
				}
			}
		}
	}
	crawl(doc)
	return buf.String()
}
func (s SEOFields) Equal(o SEOFields) bool {
	return s.Title == o.Title && s.Description == o.Description && s.Canonical == o.Canonical && s.Robots == o.Robots &&
		maps.Equal(s.OG, o.OG) && maps.Equal(s.Twitter, o.Twitter) && slices.Equal(s.Headings, o.Headings) && slices.Equal(s.JSONLD, o.JSONLD) && slices.Equal(s.Links, o.Links)
}
func ExtractSEO(htmlSrc string) SEOFields {
	out := SEOFields{OG: map[string]string{}, Twitter: map[string]string{}}
	walkElements(htmlSrc, func(n *html.Node, tag string) {
		switch tag {
		case "title":
			out.Title = collapseWS(textOf(n))
		case "meta":
			name, prop, content := getAttr(n, "name"), getAttr(n, "property"), getAttr(n, "content")
			if name == "description" {
				out.Description = content
			} else if name == "robots" {
				out.Robots = content
			} else if strings.HasPrefix(prop, "og:") {
				out.OG[prop] = content
			} else if strings.HasPrefix(name, "twitter:") {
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
				raw := textOf(n)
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
func (a AIFields) Equal(o AIFields) bool {
	return a.MainText == o.MainText && slices.Equal(a.Outline, o.Outline) && slices.Equal(a.JSONLD, o.JSONLD) && maps.Equal(a.Semantic, o.Semantic) && slices.Equal(a.NavLinks, o.NavLinks)
}
func ExtractAI(htmlSrc string) AIFields {
	out := AIFields{Semantic: map[string]bool{}}
	var texts [3]string
	walkElements(htmlSrc, func(n *html.Node, tag string) {
		switch tag {
		case "header", "nav", "main", "article", "section", "footer", "aside":
			out.Semantic[tag] = true
		case "h1", "h2", "h3", "h4", "h5", "h6":
			out.Outline = append(out.Outline, Heading{Level: int(tag[1] - '0'), Text: textOf(n)})
		case "script":
			if getAttr(n, "type") == "application/ld+json" {
				out.JSONLD = append(out.JSONLD, textOf(n))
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
		if tag == "main" && texts[0] == "" {
			texts[0] = collapseWS(textOf(n))
		} else if tag == "article" && texts[1] == "" {
			texts[1] = collapseWS(textOf(n))
		} else if tag == "div" && texts[2] == "" && slices.Contains(strings.Fields(getAttr(n, "class")), "main") {
			texts[2] = collapseWS(textOf(n))
		}
	})
	for _, s := range texts {
		if s != "" {
			out.MainText = s
			break
		}
	}
	return out
}
func walkElements(htmlSrc string, fn func(*html.Node, string)) {
	if doc, err := html.Parse(strings.NewReader(htmlSrc)); err == nil {
		walkNodes(doc, func(n *html.Node) {
			if n.Type == html.ElementNode {
				fn(n, strings.ToLower(n.Data))
			}
		})
	}
}
func walkNodes(n *html.Node, fn func(*html.Node)) {
	if n != nil {
		fn(n)
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walkNodes(c, fn)
		}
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
