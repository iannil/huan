// Package shortcode provides Hugo-compatible shortcode registration and expansion.
package shortcode

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/iannil/huan/internal/content"
)

// Context is what a shortcode handler receives.
type Context struct {
	Params map[string]string
	Inner  string
	Args   []string
	Page   *content.Page
	Site   *content.Site
}

// Handler renders a shortcode invocation.
type Handler func(ctx *Context) (string, error)

// Registry holds registered shortcode handlers.
type Registry struct{ handlers map[string]Handler }

// NewRegistry creates a Registry preloaded with built-in shortcodes.
func NewRegistry() *Registry {
	r := &Registry{handlers: map[string]Handler{"audio": AudioHandler, "img": ImgHandler}}
	return r
}

// Register adds or replaces a shortcode handler.
func (r *Registry) Register(name string, handler Handler) { r.handlers[name] = handler }

// Has reports whether a shortcode is registered.
func (r *Registry) Has(name string) bool { _, ok := r.handlers[name]; return ok }

// AudioHandler implements {{< audio src="..." title="..." >}}.
func AudioHandler(ctx *Context) (string, error) {
	src, title := ctx.Params["src"], ctx.Params["title"]
	var titleHTML string
	if title != "" {
		titleHTML = fmt.Sprintf(`<p class="audio-title">%s</p>`, title)
	}
	return fmt.Sprintf(`<div class="audio-player">%s<audio controls preload="metadata">`+
		`<source src="%s" type="audio/mpeg"><source src="%s" type="audio/ogg"><source src="%s" type="audio/wav">`+
		`您的浏览器不支持音频播放。</audio></div>`, titleHTML, src, src, src), nil
}

// ImgHandler implements {{< img src="..." title="..." >}}.
func ImgHandler(ctx *Context) (string, error) {
	src, title := ctx.Params["src"], ctx.Params["title"]
	return fmt.Sprintf(`<div class="fancybox"><a data-fancybox="gallery" href="%s" data-caption="%s"><img src="%s" /></a></div>`, src, title, src), nil
}

var shortcodeOpenRe = regexp.MustCompile(`\{\{[<%]\s*(\w+)((?:[^}%>]|%[^}]|>[^}])*?)[>%]\s*\}\}`)

// Expand processes all block and inline shortcodes in body, leaving unknown ones untouched.
func (r *Registry) Expand(body string, page *content.Page, site *content.Site) (string, error) {
	if !strings.Contains(body, "{{") {
		return body, nil
	}
	res, err := r.expandPass(body, page, site, true)
	if err != nil {
		return "", err
	}
	return r.expandPass(res, page, site, false)
}

func (r *Registry) expandPass(body string, page *content.Page, site *content.Site, block bool) (string, error) {
	for pos := 0; pos < len(body); {
		rel := shortcodeOpenRe.FindStringSubmatchIndex(body[pos:])
		if rel == nil {
			break
		}
		openStart, openEnd := pos+rel[0], pos+rel[1]
		name := body[pos+rel[2] : pos+rel[3]]
		argsStr := strings.TrimSpace(body[pos+rel[4] : pos+rel[5]])
		endIdx, inner := openEnd, ""
		if block {
			closeRe, err := regexp.Compile(fmt.Sprintf(`\{\{[<%%]\s*/%s\s*[>%%]\s*\}\}`, regexp.QuoteMeta(name)))
			if err != nil {
				return "", err
			}
			cLoc := closeRe.FindStringIndex(body[openEnd:])
			if cLoc == nil {
				pos = openEnd
				continue
			}
			inner = body[openEnd : openEnd+cLoc[0]]
			endIdx = openEnd + cLoc[1]
		} else if strings.HasPrefix(name, "/") {
			pos = openEnd
			continue
		}
		handler, ok := r.handlers[name]
		if !ok {
			pos = endIdx
			continue
		}
		out, err := handler(&Context{Params: parseParams(argsStr), Inner: inner, Page: page, Site: site})
		if err != nil {
			return "", fmt.Errorf("shortcode %s: %w", name, err)
		}
		body = body[:openStart] + out + body[endIdx:]
		pos = openStart + len(out)
	}
	return body, nil
}

func parseParams(s string) map[string]string {
	params := map[string]string{}
	if s == "" {
		return params
	}
	pos := 0
	for _, tok := range tokenizeArgs(s) {
		if k, v, ok := strings.Cut(tok, "="); ok {
			params[strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), `"'`)
		} else {
			params[fmt.Sprintf("%d", pos)] = strings.Trim(tok, `"'`)
			pos++
		}
	}
	return params
}

func tokenizeArgs(s string) []string {
	var tokens []string
	var cur strings.Builder
	inQuote := false
	for i := 0; i < len(s); i++ {
		switch c := s[i]; c {
		case '"':
			inQuote = !inQuote
			cur.WriteByte(c)
		case ' ', '\t':
			if inQuote {
				cur.WriteByte(c)
			} else if cur.Len() > 0 {
				tokens = append(tokens, cur.String())
				cur.Reset()
			}
		default:
			cur.WriteByte(c)
		}
	}
	if cur.Len() > 0 {
		tokens = append(tokens, cur.String())
	}
	return tokens
}
