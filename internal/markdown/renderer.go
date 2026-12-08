package markdown

import (
	"bytes"
	"fmt"
	gohtml "html"
	"io"
	"regexp"
	"strings"
	"unicode"

	"github.com/alecthomas/chroma/v2"
	chromahtml "github.com/alecthomas/chroma/v2/formatters/html"
	"github.com/alecthomas/chroma/v2/lexers"
	"github.com/alecthomas/chroma/v2/styles"
	"github.com/iannil/huan/internal/config"
	cjkfriendly "github.com/tats-u/goldmark-cjk-friendly/v2"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/renderer"
	"github.com/yuin/goldmark/renderer/html"
	"github.com/yuin/goldmark/util"
)

// Renderer wraps goldmark for Markdown-to-HTML conversion.
type Renderer struct{ gm goldmark.Markdown }

// NewRenderer creates a goldmark-based Markdown renderer with Chroma highlighting.
func NewRenderer(cfg *config.MarkupConfig) *Renderer {
	exts := []goldmark.Extender{
		Math, cjkfriendly.CJKFriendlyEmphasis, extension.GFM,
		extension.Linkify, extension.TaskList, extension.Footnote,
	}
	if cfg == nil || cfg.Goldmark.Extensions.Typographer {
		exts = append(exts, extension.Typographer)
	}
	return &Renderer{gm: goldmark.New(
		goldmark.WithExtensions(exts...),
		goldmark.WithParserOptions(parser.WithAutoHeadingID()),
		goldmark.WithRendererOptions(
			html.WithUnsafe(),
			renderer.WithNodeRenderers(util.Prioritized(&chromaCodeBlockRenderer{
				style: "monokai", guessSyntax: true, wrapperClass: "highlight",
			}, 200)),
		),
	)}
}

// Render converts Markdown source to Hugo-compatible HTML.
func (r *Renderer) Render(src string) (string, error) {
	var buf bytes.Buffer
	if err := r.gm.Convert([]byte(src), &buf); err != nil {
		return "", err
	}
	return expandEmojiShortcodes(normalizeInlineCodeEntities(rewriteHeadingIDs(buf.String()))), nil
}

type chromaCodeBlockRenderer struct {
	html.Config
	style        string
	guessSyntax  bool
	wrapperClass string
}

func (r *chromaCodeBlockRenderer) RegisterFuncs(reg renderer.NodeRendererFuncRegisterer) {
	reg.Register(ast.KindFencedCodeBlock, r.renderFencedCodeBlock)
}

func (r *chromaCodeBlockRenderer) renderFencedCodeBlock(w util.BufWriter, source []byte, node ast.Node, entering bool) (ast.WalkStatus, error) {
	if !entering {
		return ast.WalkContinue, nil
	}
	n := node.(*ast.FencedCodeBlock)
	langStr := string(n.Language(source))
	var buf bytes.Buffer
	for i := 0; i < n.Lines().Len(); i++ {
		line := n.Lines().At(i)
		buf.Write(line.Value(source))
	}
	code := buf.String()

	var lexer chroma.Lexer
	if langStr != "" {
		lexer = lexers.Get(langStr)
	}
	if lexer == nil && r.guessSyntax {
		if lexer = lexers.Analyse(code); lexer == nil {
			lexer = lexers.Fallback
		}
		if langStr == "" {
			langStr = strings.ToLower(lexer.Config().Name)
		}
	}
	style := styles.Get(r.style)
	if style == nil {
		style = styles.Fallback
	}
	fallback := func() (ast.WalkStatus, error) {
		hugoWritePreStart(w, langStr, "")
		w.WriteString(gohtml.EscapeString(code))
		w.WriteString("</code></pre>")
		return ast.WalkContinue, nil
	}
	if lexer == nil {
		return fallback()
	}
	iter, err := chroma.Coalesce(lexer).Tokenise(nil, code)
	if err != nil {
		return fallback()
	}
	fmt.Fprintf(w, `<div class="%s">`, r.wrapperClass)
	formatter := chromahtml.New(chromahtml.WithClasses(true), chromahtml.WithPreWrapper(&hugoPreWrapper{langStr}))
	err = formatter.Format(w, style, iter)
	w.WriteString("</div>")
	return ast.WalkContinue, err
}

type hugoPreWrapper struct{ language string }

func (p *hugoPreWrapper) Start(_ bool, styleAttr string) string {
	var sb strings.Builder
	hugoWritePreStart(&sb, p.language, modeClassRe.ReplaceAllString(styleAttr, ` class="chroma"`))
	return sb.String()
}
func (*hugoPreWrapper) End(bool) string { return "</code></pre>" }

func hugoWritePreStart(w io.Writer, language, styleAttr string) {
	fmt.Fprintf(w, `<pre tabindex="0"%s><code`, styleAttr)
	if language != "" {
		fmt.Fprintf(w, ` class="language-%s" data-lang="%s"`, language, language)
	}
	w.Write([]byte(">"))
}

var (
	modeClassRe      = regexp.MustCompile(` class="chroma\s+\w+"`)
	inlineCodeOpenRe = regexp.MustCompile(`<code[^>]*>`)
	htmlEntityRe     = regexp.MustCompile(`^&(?:#[xX]?[0-9a-fA-F]+|[a-zA-Z]+);$`)
	headingPattern   = regexp.MustCompile(`(?s)<(h[1-6])\s+id="([^"]+)">(.*?)</(h[1-6])>`)
	htmlTagPattern   = regexp.MustCompile(`<[^>]+>`)
	emojiShortcodeRe = regexp.MustCompile(`:[a-z0-9_]+:`)
	hugoEmojiMap     = map[string]string{
		":white_check_mark:": "&#9989;",
		":warning:":          "&#9888;&#xfe0f;",
		":x:":                "&#x274c;",
	}
)

func normalizeInlineCodeEntities(s string) string {
	var sb strings.Builder
	sb.Grow(len(s))
	for pos := 0; pos < len(s); {
		m := inlineCodeOpenRe.FindStringIndex(s[pos:])
		if m == nil {
			sb.WriteString(s[pos:])
			break
		}
		sb.WriteString(s[pos : pos+m[1]])
		pos += m[1]
		ci := strings.Index(s[pos:], "</code>")
		if ci < 0 {
			sb.WriteString(s[pos:])
			break
		}
		sb.WriteString(rewriteCodeInterior(s[pos : pos+ci]))
		sb.WriteString("</code>")
		pos += ci + len("</code>")
	}
	return sb.String()
}

func rewriteCodeInterior(s string) string {
	t := strings.ReplaceAll(s, "&quot;", "&#34;")
	var b strings.Builder
	b.Grow(len(t))
	for i := 0; i < len(t); i++ {
		if t[i] == '\'' {
			b.WriteString("&#39;")
			continue
		}
		if t[i] == '&' {
			if end := strings.IndexByte(t[i:], ';'); end > 0 && end < 16 && htmlEntityRe.MatchString(t[i:i+end+1]) {
				b.WriteString(t[i : i+end+1])
				i += end
				continue
			}
		}
		b.WriteByte(t[i])
	}
	return b.String()
}

func rewriteHeadingIDs(html string) string {
	seen := map[string]int{}
	return headingPattern.ReplaceAllStringFunc(html, func(match string) string {
		parts := headingPattern.FindStringSubmatch(match)
		if parts == nil || parts[1] != parts[4] {
			return match
		}
		newID := hugoSlugify(strings.TrimSpace(htmlTagPattern.ReplaceAllString(parts[3], "")))
		if newID == "" {
			newID = parts[2]
		}
		seen[newID]++
		if seen[newID] > 1 {
			newID = fmt.Sprintf("%s-%d", newID, seen[newID]-1)
		}
		return "<" + parts[1] + ` id="` + newID + `">` + parts[3] + "</" + parts[1] + ">"
	})
}

func hugoSlugify(s string) string {
	s = gohtml.UnescapeString(s)
	if idx := strings.LastIndex(s, "\n"); idx >= 0 {
		if last := strings.TrimRight(s[idx+1:], " \t"); last != "" {
			s = last
		}
	}
	var sb strings.Builder
	for _, r := range s {
		switch {
		case r >= 'A' && r <= 'Z':
			sb.WriteRune(r + 32)
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_':
			sb.WriteRune(r)
		case r == ' ' || r == '\t' || r == '\n' || r == '-':
			sb.WriteByte('-')
		case (r >= 0x4E00 && r <= 0x9FFF) || (r >= 0x3040 && r <= 0x309F) || (r >= 0x30A0 && r <= 0x30FF):
			sb.WriteRune(r)
		case unicode.IsLetter(r):
			sb.WriteRune(unicode.ToLower(r))
		}
	}
	return sb.String()
}

func expandEmojiShortcodes(s string) string {
	replacements := emojiShortcodeRe.FindAllStringIndex(s, -1)
	if len(replacements) == 0 {
		return s
	}
	var protected [][2]int
	for _, tag := range []string{"pre", "code"} {
		open, closeTag := "<"+tag, "</"+tag+">"
		for pos := 0; pos < len(s); {
			idx := strings.Index(s[pos:], open)
			if idx < 0 {
				break
			}
			absOpen := pos + idx
			cIdx := strings.Index(s[absOpen:], closeTag)
			if cIdx < 0 {
				break
			}
			absClose := absOpen + cIdx + len(closeTag)
			protected = append(protected, [2]int{absOpen, absClose})
			pos = absClose
		}
	}
	var sb strings.Builder
	sb.Grow(len(s))
	lastEnd := 0
	for _, m := range replacements {
		rep, ok := hugoEmojiMap[s[m[0]:m[1]]]
		if !ok {
			continue
		}
		inProtected := false
		for _, p := range protected {
			if m[0] >= p[0] && m[1] <= p[1] {
				inProtected = true
				break
			}
		}
		if !inProtected {
			sb.WriteString(s[lastEnd:m[0]])
			sb.WriteString(rep)
			lastEnd = m[1]
		}
	}
	sb.WriteString(s[lastEnd:])
	return sb.String()
}
