package output

import (
	"encoding/json"
	"regexp"
	"strings"
)

// CanonifyOptions controls how canonifyURLs rewrites paths.
type CanonifyOptions struct {
	BaseURL   string
	IsHome    bool
	OnRewrite func(urlPath string)
}

var (
	canonifyBareRootPattern   = regexp.MustCompile(`((?:href|src)=)/([\s>])`)
	canonifyCodeRegionPattern = regexp.MustCompile(`(?s)<(?:code|pre)(?:\s[^>]*)?>.*?</(?:code|pre)>`)
	jsonLDPattern             = regexp.MustCompile(`(?s)(<script[^>]*type=["']?application/ld\+json["']?[^>]*>)(.*?)(</script>)`)
)

// Canonify rewrites root-relative URLs in href/src attributes to absolute URLs.
func Canonify(html string, opts CanonifyOptions) string {
	if opts.BaseURL == "" {
		return html
	}
	html = applyCanonifyOutsideCode(html, strings.TrimRight(opts.BaseURL, "/"), opts.OnRewrite)
	if opts.IsHome {
		if i := strings.Index(html, "<head>"); i >= 0 {
			i += len("<head>")
			html = html[:i] + `<meta name=generator content="Hugo 0.160.1">` + html[i:]
		}
	}
	return minifyJSONLD(html)
}

func applyCanonifyOutsideCode(html, base string, obs func(string)) string {
	if !strings.Contains(html, "href") && !strings.Contains(html, "src") {
		return html
	}
	var regions [][]int
	if strings.Contains(html, "<code") || strings.Contains(html, "<pre") {
		regions = canonifyCodeRegionPattern.FindAllStringIndex(html, -1)
	}
	if len(regions) == 0 {
		return canonifySegment(html, base, obs)
	}
	var sb strings.Builder
	lastEnd, copied, changed := 0, 0, false
	rewrite := func(start, end int) {
		if out := canonifySegment(html[start:end], base, obs); out != html[start:end] {
			if !changed {
				sb.Grow(len(html))
				changed = true
			}
			sb.WriteString(html[copied:start])
			sb.WriteString(out)
			copied = end
		}
	}
	for _, r := range regions {
		rewrite(lastEnd, r[0])
		lastEnd = r[1]
	}
	rewrite(lastEnd, len(html))
	if !changed {
		return html
	}
	sb.WriteString(html[copied:])
	return sb.String()
}

func canonifySegment(html, base string, obs func(string)) string {
	html = rewriteCanonifyAttributes(html, base, 0, obs)
	html = rewriteCanonifyAttributes(html, base, 1, obs)
	if strings.Contains(base, "$") {
		return canonifyBareRootPattern.ReplaceAllString(html, "${1}"+base+"/${2}")
	}
	return rewriteCanonifyAttributes(html, base, 2, obs)
}

func skipCanonifySpace(s string, i int) int {
	for i < len(s) && canonifySpace(s[i]) {
		i++
	}
	return i
}

func rewriteCanonifyAttributes(html, base string, mode uint8, obs func(string)) string {
	var sb strings.Builder
	copied, changed := 0, false
	for pos := 0; pos < len(html); {
		off := strings.IndexAny(html[pos:], "hs")
		if off < 0 {
			break
		}
		start := pos + off
		pos = start + 1
		cur := start
		switch {
		case strings.HasPrefix(html[start:], "href"):
			cur += 4
		case strings.HasPrefix(html[start:], "src"):
			cur += 3
		default:
			continue
		}
		if mode == 0 {
			cur = skipCanonifySpace(html, cur)
		}
		if cur >= len(html) || html[cur] != '=' {
			continue
		}
		cur++
		if mode == 0 {
			if cur = skipCanonifySpace(html, cur); cur >= len(html) || html[cur] != '"' {
				continue
			}
			cur++
		}
		if cur >= len(html) || html[cur] != '/' {
			continue
		}
		pathStart, valueEnd := cur, cur+1
		cur++
		switch mode {
		case 0:
			end := strings.IndexByte(html[cur:], '"')
			if end < 0 {
				pos = len(html)
				continue
			}
			cur += end + 1
			pos = cur
			if html[pathStart+1] == '/' {
				continue
			}
			valueEnd = cur - 1
		case 1:
			for cur < len(html) && !canonifySpace(html[cur]) && html[cur] != '"' && html[cur] != '/' && html[cur] != '>' {
				cur++
			}
			if cur == pathStart+1 {
				continue
			}
			pos, valueEnd = cur, cur
			for valueEnd < len(html) && !canonifySpace(html[valueEnd]) && html[valueEnd] != '"' && html[valueEnd] != '>' {
				valueEnd++
			}
		case 2:
			if cur >= len(html) || (!canonifySpace(html[cur]) && html[cur] != '>') {
				continue
			}
			cur++
			pos, valueEnd = cur, cur-1
		}
		if obs != nil {
			obs(html[pathStart:valueEnd])
		}
		if !changed {
			sb.Grow(len(html) + len(base))
			changed = true
		}
		sb.WriteString(html[copied:pathStart])
		sb.WriteString(base)
		sb.WriteString(html[pathStart:cur])
		copied = cur
	}
	if !changed {
		return html
	}
	sb.WriteString(html[copied:])
	return sb.String()
}

func canonifySpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f'
}

func minifyJSONLD(html string) string {
	if !strings.Contains(html, "application/ld+json") {
		return html
	}
	var sb strings.Builder
	copied, changed := 0, false
	for _, m := range jsonLDPattern.FindAllStringSubmatchIndex(html, -1) {
		orig := html[m[4]:m[5]]
		body := strings.TrimSpace(orig)
		if body == "" {
			continue
		}
		compact := compactJSONPreservingOrder(body)
		var v any
		if compact == orig || json.Unmarshal([]byte(body), &v) != nil {
			continue
		}
		if !changed {
			sb.Grow(len(html))
			changed = true
		}
		sb.WriteString(html[copied:m[4]])
		sb.WriteString(compact)
		copied = m[5]
	}
	if !changed {
		return html
	}
	sb.WriteString(html[copied:])
	return sb.String()
}

func compactJSONPreservingOrder(s string) string {
	var out strings.Builder
	changed, inStr := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inStr {
			if c == '\\' && i+1 < len(s) {
				if changed {
					out.WriteString(s[i : i+2])
				}
				i++
				continue
			}
			inStr = c != '"'
		} else if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			if !changed {
				out.Grow(len(s))
				out.WriteString(s[:i])
				changed = true
			}
			continue
		} else if c == '"' {
			inStr = true
		}
		if changed {
			out.WriteByte(c)
		}
	}
	if !changed {
		return s
	}
	return out.String()
}
