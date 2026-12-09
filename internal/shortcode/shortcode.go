// Package shortcode provides Hugo-compatible shortcode registration and expansion.
package shortcode

import (
	"fmt"
	"html"
	"regexp"
	"strconv"
	"strings"

	"github.com/iannil/huan/internal/content"
)

type (
	Context struct {
		Params map[string]string
		Inner  string
		Args   []string
		Page   *content.Page
		Site   *content.Site
	}
	Handler  func(ctx *Context) (string, error)
	Registry struct{ handlers map[string]Handler }
)

func NewRegistry() *Registry {
	return &Registry{handlers: map[string]Handler{"audio": AudioHandler, "img": ImgHandler}}
}
func (r *Registry) Register(name string, handler Handler) { r.handlers[name] = handler }
func (r *Registry) Has(name string) bool                  { _, ok := r.handlers[name]; return ok }

func AudioHandler(ctx *Context) (string, error) {
	src, title := html.EscapeString(ctx.Params["src"]), html.EscapeString(ctx.Params["title"])
	titleHTML := ""
	if title != "" {
		titleHTML = `<p class="audio-title">` + title + `</p>`
	}
	return fmt.Sprintf(`<div class="audio-player">%s<audio controls preload="metadata">`+
		`<source src="%s" type="audio/mpeg"><source src="%s" type="audio/ogg"><source src="%s" type="audio/wav">`+
		`您的浏览器不支持音频播放。</audio></div>`, titleHTML, src, src, src), nil
}

func ImgHandler(ctx *Context) (string, error) {
	src, title := html.EscapeString(ctx.Params["src"]), html.EscapeString(ctx.Params["title"])
	return fmt.Sprintf(`<div class="fancybox"><a data-fancybox="gallery" href="%s" data-caption="%s"><img src="%s" /></a></div>`, src, title, src), nil
}

var shortcodeOpenRe = regexp.MustCompile(`\{\{[<%]\s*([\w-]+)((?:[^}%>]|%[^}]|>[^}])*?)[>%]\s*\}\}`)

func (r *Registry) Expand(body string, page *content.Page, site *content.Site) (string, error) {
	if !strings.Contains(body, "{{") {
		return body, nil
	}
	for _, block := range []bool{true, false} {
		for pos := 0; pos < len(body); {
			rel := shortcodeOpenRe.FindStringSubmatchIndex(body[pos:])
			if rel == nil {
				break
			}
			openStart, openEnd := pos+rel[0], pos+rel[1]
			name, argsStr := body[pos+rel[2]:pos+rel[3]], strings.TrimSpace(body[pos+rel[4]:pos+rel[5]])
			endIdx, inner := openEnd, ""
			if block {
				closeRe, err := regexp.Compile(`\{\{[<%]\s*/` + regexp.QuoteMeta(name) + `\s*[>%]\s*\}\}`)
				if err != nil {
					return "", err
				}
				cLoc := closeRe.FindStringIndex(body[openEnd:])
				if cLoc == nil {
					pos = openEnd
					continue
				}
				inner, endIdx = body[openEnd:openEnd+cLoc[0]], openEnd+cLoc[1]
			} else if strings.HasPrefix(name, "/") {
				pos = openEnd
				continue
			}
			handler, ok := r.handlers[name]
			if !ok {
				pos = openEnd
				continue
			}
			out, err := handler(&Context{Params: parseParams(argsStr), Inner: inner, Page: page, Site: site})
			if err != nil {
				return "", fmt.Errorf("shortcode %s: %w", name, err)
			}
			body, pos = body[:openStart]+out+body[endIdx:], openStart+len(out)
		}
	}
	return body, nil
}

func parseParams(s string) map[string]string {
	params := map[string]string{}
	var cur strings.Builder
	var quote byte
	pos := 0
	flush := func() {
		if cur.Len() == 0 {
			return
		}
		tok := cur.String()
		cur.Reset()
		if k, v, ok := strings.Cut(tok, "="); ok {
			params[strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), `"'`)
		} else {
			params[strconv.Itoa(pos)] = strings.Trim(tok, `"'`)
			pos++
		}
	}
	for i := range len(s) {
		switch c := s[i]; c {
		case '"', '\'':
			if quote == 0 {
				quote = c
			} else if quote == c {
				quote = 0
			}
			cur.WriteByte(c)
		case ' ', '\t':
			if quote != 0 {
				cur.WriteByte(c)
			} else {
				flush()
			}
		default:
			cur.WriteByte(c)
		}
	}
	flush()
	return params
}
