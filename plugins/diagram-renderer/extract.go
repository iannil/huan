package main

import (
	"html"
	"regexp"
	"strings"
)

// diagramBlock is one chroma-highlighted fenced code block whose language is in
// the configured allowlist. Full is the entire "<div class=\"highlight\">…</div>"
// span (the replacement target); Source is the losslessly recovered raw source.
type diagramBlock struct {
	Full   string
	Lang   string
	Source string
}

// highlightDivRe matches a single chroma highlight wrapper without ever
// crossing a closing </div> boundary (preventing prose deletion between blocks).
var highlightDivRe = regexp.MustCompile(`(?s)<div class="?highlight"?>.*?</div>`)
var diagramCodeRe = regexp.MustCompile(`(?s)<code[^>]*\sdata-lang="?([^"\s>]+)"?[^>]*>(.*?)</code>`)

// spanTagRe matches any opening or closing <span> tag chroma inserts.
var spanTagRe = regexp.MustCompile(`</?span[^>]*>`)

// findDiagramBlocks returns every highlight block whose data-lang is in languages.
func findDiagramBlocks(htmlSrc string, languages []string) []diagramBlock {
	allow := make(map[string]bool, len(languages))
	for _, l := range languages {
		allow[strings.ToLower(l)] = true
	}
	var out []diagramBlock
	for _, divMatch := range highlightDivRe.FindAllString(htmlSrc, -1) {
		m := diagramCodeRe.FindStringSubmatch(divMatch)
		if m == nil {
			continue
		}
		lang := strings.ToLower(m[1])
		if !allow[lang] {
			continue
		}
		out = append(out, diagramBlock{
			Full:   divMatch,
			Lang:   lang,
			Source: extractSource(m[2]),
		})
	}
	return out
}

// extractSource recovers raw diagram source from a chroma <code> body by
// removing the <span> wrappers and unescaping HTML entities. Chroma tokenizes
// without adding or removing characters, so this round-trips losslessly.
func extractSource(codeInner string) string {
	s := spanTagRe.ReplaceAllString(codeInner, "")
	return html.UnescapeString(s)
}
