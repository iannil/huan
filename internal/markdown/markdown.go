package markdown

import (
	"bytes"
	"fmt"
	gohtml "html"
	"regexp"
	"strings"
	"sync"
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
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

type Renderer struct{ gm goldmark.Markdown }

func NewRenderer(cfg *config.MarkupConfig) *Renderer {
	exts := []goldmark.Extender{Math, cjkfriendly.CJKFriendlyEmphasis, extension.GFM, extension.Linkify, extension.TaskList, extension.Footnote}
	if cfg == nil || cfg.Goldmark.Extensions.Typographer {
		exts = append(exts, extension.Typographer)
	}
	return &Renderer{gm: goldmark.New(
		goldmark.WithExtensions(exts...),
		goldmark.WithParserOptions(parser.WithAutoHeadingID()),
		goldmark.WithRendererOptions(html.WithUnsafe(), renderer.WithNodeRenderers(util.Prioritized(chromaCodeBlockRenderer{}, 200))),
	)}
}

func (r *Renderer) Render(src string) (string, error) {
	var buf bytes.Buffer
	if err := r.gm.Convert([]byte(src), &buf); err != nil {
		return "", err
	}
	s := buf.String()
	if strings.Contains(s, "<h") {
		s = rewriteHeadingIDs(s)
	}
	if strings.Contains(s, "<code") {
		s = inlineCodeRe.ReplaceAllStringFunc(s, func(m string) string {
			i := strings.IndexByte(m, '>') + 1
			return m[:i] + codeEntityReplacer.Replace(m[i:len(m)-7]) + "</code>"
		})
	}
	if strings.Contains(s, ":white_check_mark:") || strings.Contains(s, ":warning:") || strings.Contains(s, ":x:") {
		s = emojiOrCodeRe.ReplaceAllStringFunc(s, func(m string) string {
			if rep, ok := hugoEmojiMap[m]; ok {
				return rep
			}
			return m
		})
	}
	return s, nil
}

type chromaCodeBlockRenderer struct{}

func (chromaCodeBlockRenderer) RegisterFuncs(reg renderer.NodeRendererFuncRegisterer) {
	reg.Register(ast.KindFencedCodeBlock, renderFencedCodeBlock)
}

var (
	monokaiStyle = func() *chroma.Style {
		if s := styles.Get("monokai"); s != nil {
			return s
		}
		return styles.Fallback
	}()
	sharedChromaFormatter = chromahtml.New(chromahtml.WithClasses(true), chromahtml.WithPreWrapper(noopPreWrapper{}))
	coalescedLexers       sync.Map
)

type noopPreWrapper struct{}

func (noopPreWrapper) Start(bool, string) string { return "" }
func (noopPreWrapper) End(bool) string           { return "" }

func coalescedLexer(lang, code string) (chroma.Lexer, string) {
	if lang != "" {
		if v, ok := coalescedLexers.Load(lang); ok {
			if l, _ := v.(chroma.Lexer); l != nil {
				return l, lang
			}
		} else if l := lexers.Get(lang); l != nil {
			cl := chroma.Coalesce(l)
			coalescedLexers.Store(lang, cl)
			return cl, lang
		} else {
			coalescedLexers.Store(lang, nil)
		}
	}
	l := lexers.Analyse(code)
	if l == nil {
		l = lexers.Fallback
	}
	if lang == "" {
		lang = strings.ToLower(l.Config().Name)
	}
	return chroma.Coalesce(l), lang
}

func renderFencedCodeBlock(w util.BufWriter, source []byte, node ast.Node, entering bool) (ast.WalkStatus, error) {
	if !entering {
		return ast.WalkContinue, nil
	}
	n := node.(*ast.FencedCodeBlock)
	lang := string(n.Language(source))
	var buf bytes.Buffer
	for i := range n.Lines().Len() {
		seg := n.Lines().At(i)
		buf.Write(seg.Value(source))
	}
	code := buf.String()
	lexer, lang := coalescedLexer(lang, code)
	iter, err := lexer.Tokenise(nil, code)
	if err != nil {
		w.WriteString(preStart(lang, "") + gohtml.EscapeString(code) + "</code></pre>")
		return ast.WalkContinue, nil
	}
	w.WriteString(`<div class="highlight">` + preStart(lang, ` class="chroma"`))
	err = sharedChromaFormatter.Format(w, monokaiStyle, iter)
	w.WriteString("</code></pre></div>")
	return ast.WalkContinue, err
}

func preStart(lang, styleAttr string) string {
	if lang == "" {
		return `<pre tabindex="0"` + styleAttr + `><code>`
	}
	esc := gohtml.EscapeString(lang)
	return `<pre tabindex="0"` + styleAttr + `><code class="language-` + esc + `" data-lang="` + esc + `">`
}

var (
	inlineCodeRe       = regexp.MustCompile(`(?s)<code[^>]*>.*?</code>`)
	headingPattern     = regexp.MustCompile(`(?s)<(h[1-6])\s+id="([^"]+)">(.*?)</(h[1-6])>`)
	htmlTagPattern     = regexp.MustCompile(`<[^>]+>`)
	emojiOrCodeRe      = regexp.MustCompile(`(?s)<pre.*?</pre>|<code.*?</code>|:[a-z0-9_]+:`)
	codeEntityReplacer = strings.NewReplacer("&quot;", "&#34;", "'", "&#39;")
	hugoEmojiMap       = map[string]string{":white_check_mark:": "&#9989;", ":warning:": "&#9888;&#xfe0f;", ":x:": "&#x274c;"}
	Math               = goldmark.Extender(mathExtension{})
	kindMathInline     = ast.NewNodeKind("MathInline")
	kindMathBlock      = ast.NewNodeKind("MathBlock")
)

func rewriteHeadingIDs(html string) string {
	used, counts := map[string]bool{}, map[string]int{}
	return headingPattern.ReplaceAllStringFunc(html, func(match string) string {
		p := headingPattern.FindStringSubmatch(match)
		if p == nil || p[1] != p[4] {
			return match
		}
		base := hugoSlugify(strings.TrimSpace(htmlTagPattern.ReplaceAllString(p[3], "")))
		if base == "" {
			base = p[2]
		}
		id := base
		if used[id] {
			for n := max(counts[base], 1); ; n++ {
				if cand := fmt.Sprintf("%s-%d", base, n); !used[cand] {
					id, counts[base] = cand, n+1
					break
				}
			}
		}
		used[id] = true
		return "<" + p[1] + ` id="` + id + `">` + p[3] + "</" + p[1] + ">"
	})
}

func hugoSlugify(s string) string {
	s = gohtml.UnescapeString(s)
	if idx := strings.LastIndexByte(s, '\n'); idx >= 0 {
		if last := strings.TrimRight(s[idx+1:], " \t"); last != "" {
			s = last
		}
	}
	var sb strings.Builder
	for _, r := range s {
		switch {
		case r >= 'A' && r <= 'Z':
			sb.WriteRune(r + 32)
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' ||
			(r >= 0x4E00 && r <= 0x9FFF) || (r >= 0x3040 && r <= 0x309F) || (r >= 0x30A0 && r <= 0x30FF):
			sb.WriteRune(r)
		case r == ' ' || r == '\t' || r == '\n' || r == '-':
			sb.WriteByte('-')
		case unicode.IsLetter(r):
			sb.WriteRune(unicode.ToLower(r))
		}
	}
	return sb.String()
}

type mathExtension struct{}

func (mathExtension) Extend(m goldmark.Markdown) {
	m.Parser().AddOptions(
		parser.WithInlineParsers(util.Prioritized(mathInlineParser{}, 150)),
		parser.WithBlockParsers(util.Prioritized(mathBlockParser{}, 750)),
	)
	m.Renderer().AddOptions(renderer.WithNodeRenderers(util.Prioritized(mathExtension{}, 100)))
}
func (mathExtension) RegisterFuncs(reg renderer.NodeRendererFuncRegisterer) {
	reg.Register(kindMathInline, renderMath)
	reg.Register(kindMathBlock, renderMath)
}

type mathInline struct {
	ast.BaseInline
	value []byte
}
type mathBlock struct {
	ast.BaseBlock
	close []byte
}

func (*mathInline) Kind() ast.NodeKind              { return kindMathInline }
func (n *mathInline) Dump(source []byte, level int) { ast.DumpHelper(n, source, level, nil, nil) }
func (*mathBlock) Kind() ast.NodeKind               { return kindMathBlock }
func (*mathBlock) IsRaw() bool                      { return true }
func (n *mathBlock) Dump(source []byte, level int)  { ast.DumpHelper(n, source, level, nil, nil) }
func mathSpace(b byte) bool                         { return b == ' ' || b == '\t' || b == '\r' || b == '\n' }

func mathDelimiters(line []byte) (open, close []byte) {
	for _, p := range [][2]string{{`\(`, `\)`}, {`\[`, `\]`}, {`$$`, `$$`}, {`$`, `$`}} {
		if bytes.HasPrefix(line, []byte(p[0])) {
			return []byte(p[0]), []byte(p[1])
		}
	}
	return nil, nil
}

func mathEscaped(s []byte, pos int) bool {
	n := 0
	for ; pos > 0 && s[pos-1] == '\\'; pos-- {
		n++
	}
	return n%2 != 0
}

type mathInlineParser struct{}

func (mathInlineParser) Trigger() []byte { return []byte{'\\', '$'} }
func (mathInlineParser) Parse(_ ast.Node, r text.Reader, _ parser.Context) ast.Node {
	line, _ := r.PeekLine()
	open, close := mathDelimiters(line)
	if open == nil {
		return nil
	}
	single := len(open) == 1
	if single && (len(line) <= 1 || mathSpace(line[1])) {
		return nil
	}
	startLine, startPos := r.Position()
	value := append([]byte(nil), open...)
	r.Advance(len(open))
	for {
		if line, _ = r.PeekLine(); len(line) == 0 {
			break
		}
		for i := 0; i+len(close) <= len(line); i++ {
			if !bytes.HasPrefix(line[i:], close) || mathEscaped(line, i) {
				continue
			}
			if single && ((i == 0 && len(value) == 1) || (i > 0 && mathSpace(line[i-1])) || (i+1 < len(line) && line[i+1] >= '0' && line[i+1] <= '9')) {
				continue
			}
			r.Advance(i + len(close))
			return &mathInline{value: append(value, line[:i+len(close)]...)}
		}
		if single {
			break
		}
		value = append(value, line...)
		r.AdvanceLine()
	}
	r.SetPosition(startLine, startPos)
	return nil
}

type mathBlockParser struct{}

func (mathBlockParser) Trigger() []byte                             { return []byte{'\\', '$'} }
func (mathBlockParser) Close(ast.Node, text.Reader, parser.Context) {}
func (mathBlockParser) CanInterruptParagraph() bool                 { return true }
func (mathBlockParser) CanAcceptIndentedLine() bool                 { return false }
func (mathBlockParser) Open(parent ast.Node, r text.Reader, pc parser.Context) (ast.Node, parser.State) {
	line, segment := r.PeekLine()
	pos := pc.BlockIndent()
	if pos < 0 || pos >= len(line) {
		return nil, parser.NoChildren
	}
	open, close := mathDelimiters(line[pos:])
	if !(bytes.Equal(open, []byte(`\[`)) || bytes.Equal(open, []byte(`$$`))) || !util.IsBlank(line[pos+len(open):]) {
		return nil, parser.NoChildren
	}
	trimSet := " \t"
	for cur := parent; cur != nil; cur = cur.Parent() {
		if cur.Kind() == ast.KindBlockquote {
			trimSet = " \t>"
			break
		}
	}
	for cand := range bytes.SplitSeq(r.Source()[segment.Stop:], []byte{'\n'}) {
		if bytes.Equal(bytes.TrimSpace(bytes.TrimLeft(cand, trimSet)), close) {
			n := &mathBlock{close: close}
			n.Lines().Append(segment.WithStart(segment.Start + pos))
			r.AdvanceToEOL()
			return n, parser.NoChildren
		}
	}
	return nil, parser.NoChildren
}
func (mathBlockParser) Continue(node ast.Node, r text.Reader, _ parser.Context) parser.State {
	n := node.(*mathBlock)
	line, segment := r.PeekLine()
	n.Lines().Append(segment)
	r.AdvanceToEOL()
	if bytes.Equal(bytes.TrimSpace(line), n.close) {
		return parser.Close
	}
	return parser.Continue | parser.NoChildren
}

func renderMath(w util.BufWriter, source []byte, node ast.Node, entering bool) (ast.WalkStatus, error) {
	if !entering {
		return ast.WalkContinue, nil
	}
	if n, ok := node.(*mathInline); ok {
		_, err := w.WriteString(gohtml.EscapeString(string(n.value)))
		return ast.WalkSkipChildren, err
	}
	if _, err := w.WriteString("<div class=\"math\">\n"); err != nil {
		return ast.WalkStop, err
	}
	for i := range node.Lines().Len() {
		seg := node.Lines().At(i)
		if _, err := w.WriteString(gohtml.EscapeString(string(seg.Value(source)))); err != nil {
			return ast.WalkStop, err
		}
	}
	_, err := w.WriteString("</div>\n")
	return ast.WalkSkipChildren, err
}
