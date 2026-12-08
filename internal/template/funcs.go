package template

import (
	"bytes"
	"cmp"
	"crypto/md5"
	"encoding/json"
	"fmt"
	"html/template"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/alecthomas/chroma/v2"
	chromahtml "github.com/alecthomas/chroma/v2/formatters/html"
	"github.com/alecthomas/chroma/v2/lexers"
	"github.com/alecthomas/chroma/v2/styles"
	"github.com/iannil/huan/internal/markdown"
	cjkfriendly "github.com/tats-u/goldmark-cjk-friendly/v2"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
	goldmarkhtml "github.com/yuin/goldmark/renderer/html"
	"gopkg.in/yaml.v3"
)

// I18nBundle is the minimal interface needed from an i18n bundle; TimeResult wraps parsed template times.
type (
	I18nBundle interface {
		Translate(key string, args ...interface{}) string
	}
	TimeResult struct{ value time.Time }
)

func (t *TimeResult) Format(layout string) string { return t.value.Format(layout) }
func (t *TimeResult) Unix() int64                 { return t.value.Unix() }

const hugoNewLinePlaceholder = "\x00\x1f__huan_nl__\x1f\x00"

var (
	i18nBundle           I18nBundle
	i18nBundleMu         sync.RWMutex
	xmlEscaper           = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&#34;", "'", "&#39;")
	htmlUnescaper        = strings.NewReplacer("&amp;", "&", "&lt;", "<", "&gt;", ">", "&#34;", `"`, "&#39;", "'")
	stripHTMLReplacerPre = strings.NewReplacer("\n", " ", "</p>", hugoNewLinePlaceholder, "<br>", hugoNewLinePlaceholder, "<br />", hugoNewLinePlaceholder)
	markdownifyMD        = goldmark.New(
		goldmark.WithExtensions(cjkfriendly.CJKFriendlyEmphasis, extension.Footnote, markdown.Math),
		goldmark.WithRendererOptions(goldmarkhtml.WithUnsafe()),
	)
	regexpCache      sync.Map
	regexpCacheCount atomic.Int64
	cmpOps           = map[string]func(int) bool{
		"eq": func(c int) bool { return c == 0 }, "ne": func(c int) bool { return c != 0 },
		"gt": func(c int) bool { return c > 0 }, ">": func(c int) bool { return c > 0 },
		"lt": func(c int) bool { return c < 0 }, "<": func(c int) bool { return c < 0 },
		"ge": func(c int) bool { return c >= 0 }, ">=": func(c int) bool { return c >= 0 },
		"le": func(c int) bool { return c <= 0 }, "<=": func(c int) bool { return c <= 0 },
	}
)

// SetI18nBundle installs the fallback bundle used by i18n/T template functions.
func SetI18nBundle(b I18nBundle) { i18nBundleMu.Lock(); i18nBundle = b; i18nBundleMu.Unlock() }
func currentI18nBundle() I18nBundle {
	i18nBundleMu.RLock()
	defer i18nBundleMu.RUnlock()
	return i18nBundle
}
func safeCast[T ~string](v interface{}) T { return T(toString(v)) }
func mathOp(fn func(a, b float64) float64) func(a, b interface{}) interface{} {
	return func(a, b interface{}) interface{} { af, _ := toFloat64(a); bf, _ := toFloat64(b); return fn(af, bf) }
}
func safeDiv(a, b float64) float64 {
	if b == 0 {
		return 0
	}
	return a / b
}

// FuncMap returns all custom template functions using the fallback i18n bundle.
func FuncMap(baseURL string) template.FuncMap { return FuncMapWithI18n(baseURL, nil) }

// FuncMapWithI18n returns all custom template functions bound to bundle (or fallback when nil).
func FuncMapWithI18n(baseURL string, bundle I18nBundle) template.FuncMap {
	i18nFn := func(key string, args ...interface{}) string {
		if bundle != nil {
			return bundle.Translate(key, args...)
		}
		if b := currentI18nBundle(); b != nil {
			return b.Translate(key, args...)
		}
		return key
	}
	absURL := func(s string) string { return baseURL + strings.TrimPrefix(s, "/") }
	relPrefix := ""
	if u, err := url.Parse(baseURL); err == nil {
		relPrefix = strings.TrimRight(u.Path, "/")
	}
	relURL := func(s string) string { return relPrefix + "/" + strings.TrimPrefix(s, "/") }
	isKind := func(k reflect.Kind) func(interface{}) bool {
		return func(v interface{}) bool { return v != nil && reflect.ValueOf(v).Kind() == k }
	}
	notImpl := func(name string) interface{} {
		return func(args ...interface{}) interface{} {
			panic(fmt.Sprintf("huan: template function %q is not implemented; if you need it, open an issue at https://github.com/iannil/huan/issues (called with %d args)", name, len(args)))
		}
	}
	fm := template.FuncMap{
		"absURL": absURL, "absLangURL": absURL, "relURL": relURL, "relLangURL": relURL, "urlize": ToURLize,
		"safeHTML": safeCast[template.HTML], "safeJS": safeCast[template.JS], "safeURL": safeCast[template.URL], "safeCSS": safeCast[template.CSS], "safeHTMLAttr": safeCast[template.HTMLAttr],
		"parseYAML": parseYAML, "errorf": errorf, "textWidth": textWidth, "textWrap": textWrap, "textTruncate": textTruncate,
		"plainify": plainify, "searchExcerpt": searchExcerpt, "markdownify": markdownifyFunc, "rssLastBuildDate": RssLastBuildDate,
		"jsonify": func(v interface{}) (string, error) { b, err := json.Marshal(v); return string(b), err },
		"printf":  fmt.Sprintf, "print": fmt.Sprint, "println": fmt.Sprintln, "substr": substrFunc, "default": defaultFunc, "cond": condFunc,
		"strings_RuneCount": utf8.RuneCountInString, "strings_Repeat": strings.Repeat, "strings_Split": strings.Split, "split": strings.Split,
		"strings_Contains": strings.Contains, "strings_HasPrefix": strings.HasPrefix, "hasPrefix": strings.HasPrefix,
		"strings_ToUpper": strings.ToUpper, "upper": strings.ToUpper, "strings_ToLower": strings.ToLower, "lower": strings.ToLower,
		"strings_Replace": strings.ReplaceAll, "replace": strings.ReplaceAll, "strings_ReplaceRE": replaceREFunc, "replaceRE": replaceREFunc,
		"strings_TrimSpace": strings.TrimSpace, "trimSpace": strings.TrimSpace, "trim": strings.TrimSpace, "title": strings.Title,
		"findRE":     func(pattern, src string) []string { return cachedRegexp(pattern).FindAllString(src, -1) },
		"trimPrefix": func(prefix, s string) string { return strings.TrimPrefix(s, prefix) },
		"trimSuffix": func(suffix, s string) string { return strings.TrimSuffix(s, suffix) },
		"underscore": func(s string) string { return strings.ReplaceAll(s, " ", "_") },
		"crypto_MD5": func(s string) string { return fmt.Sprintf("%x", md5.Sum([]byte(s))) },
		"path_Base":  filepath.Base, "path_Dir": filepath.Dir,
		"add": mathOp(func(a, b float64) float64 { return a + b }), "sub": mathOp(func(a, b float64) float64 { return a - b }),
		"mul": mathOp(func(a, b float64) float64 { return a * b }), "div": mathOp(safeDiv), "mod": func(a, b int) int { return a % b },
		"slice": sliceFunc, "append": appendSliceFunc, "first": firstFunc, "last": lastFunc, "where": whereFunc, "sort": sortFunc,
		"index": indexFunc, "isset": issetFunc, "in": inFunc, "delimit": delimitFunc, "len": lenFunc, "reverse": reverseFunc,
		"union": unionFunc, "uniq": uniqFunc, "newScratch": NewScratch, "dateFormat": dateFormatFunc, "time": timeParseFunc,
		"now":    func() string { return time.Now().Format(time.RFC3339) },
		"string": func(v interface{}) string { return fmt.Sprintf("%v", v) }, "int": func(v interface{}) int { i, _ := toIntOK(v); return i },
		"echoParam": echoParamFunc, "truncate": truncateFunc, "dict": dictFunc, "merge": mergeFunc, "highlight": highlightFunc, "humanize": humanizeFunc,
		"htmlEscape": xmlEscaper.Replace, "htmlUnescape": htmlUnescaper.Replace, "querify": querifyFunc, "getenv": os.Getenv, "os_Getenv": os.Getenv,
		"emojify": notImpl("emojify"), "pluralize": notImpl("pluralize"), "singularize": notImpl("singularize"), "apply": notImpl("apply"),
		"reflect_IsMap": isKind(reflect.Map), "reflect_IsSlice": isKind(reflect.Slice), "lang_FormatNumberCustom": langFormatNumberCustom,
		"transform_XMLEscape": func(v interface{}) string { return xmlEscaper.Replace(toString(v)) },
		"i18n":                i18nFn, "T": i18nFn, "hreflang": hreflangFunc, "langPrefix": langPrefixFunc,
		"translationLinks": translationLinksFunc, "sectionExcluded": sectionExcludedFunc, "fileExists": fileExists, "readFile": readFile,
	}
	for _, op := range []string{"eq", "ne", "gt", "lt", "ge", "le"} {
		pred := cmpOps[op]
		fm[op] = func(a, b interface{}) bool { return pred(compare(a, b)) }
	}
	return fm
}

func resolveSitePath(p string) (string, error) {
	if p == "" || filepath.IsAbs(p) || strings.HasPrefix(p, "..") || strings.Contains(p, "/../") {
		return "", fmt.Errorf("invalid site-relative path %q", p)
	}
	return filepath.Clean(p), nil
}
func fileExists(p string) bool {
	clean, err := resolveSitePath(p)
	if err == nil {
		_, err = os.Stat(clean)
	}
	return err == nil
}
func readFile(p string) (string, error) {
	clean, err := resolveSitePath(p)
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(clean)
	return string(data), err
}
func parseYAML(source string) (any, error) {
	var data any
	if err := yaml.Unmarshal([]byte(source), &data); err != nil {
		return nil, err
	}
	return data, nil
}
func errorf(format string, args ...any) (string, error) { return "", fmt.Errorf(format, args...) }

func isWideRune(r rune) bool {
	return (r >= 0x4E00 && r <= 0x9FFF) || (r >= 0x3000 && r <= 0x303F) || (r >= 0xFF00 && r <= 0xFFEF) || r == 0x2014 || r == 0x2026
}
func runeWidth(r rune, fontSize int) float64 {
	if isWideRune(r) {
		return float64(fontSize)
	}
	return float64(fontSize) * 0.55
}
func textWidth(s string, fontSize int) float64 {
	w := 0.0
	for _, r := range s {
		w += runeWidth(r, fontSize)
	}
	return w
}
func textTruncate(s string, maxWidth float64, fontSize int) string {
	if textWidth(s, fontSize) <= maxWidth {
		return s
	}
	runes, ellipsisW, acc := []rune(s), runeWidth('…', fontSize), 0.0
	for i, r := range runes {
		if rw := runeWidth(r, fontSize); acc+rw+ellipsisW > maxWidth {
			return string(runes[:i]) + "…"
		} else {
			acc += rw
		}
	}
	return s
}
func textWrap(s string, maxWidth float64, fontSize int) []string {
	var lines []string
	cur, space := "", false
	flush := func() {
		if cur != "" {
			lines, cur = append(lines, cur), ""
		}
	}
	runes := []rune(s)
	for i := 0; i < len(runes); {
		if unicode.IsSpace(runes[i]) {
			space, i = true, i+1
			continue
		}
		j := i + 1
		for !isWideRune(runes[i]) && j < len(runes) && !unicode.IsSpace(runes[j]) && !isWideRune(runes[j]) {
			j++
		}
		token, sep := string(runes[i:j]), ""
		if space && cur != "" {
			sep = " "
		}
		if cur != "" && textWidth(cur+sep+token, fontSize) <= maxWidth {
			cur += sep + token
		} else {
			flush()
			for _, r := range token {
				if cur != "" && textWidth(cur+string(r), fontSize) > maxWidth {
					flush()
				}
				cur += string(r)
			}
		}
		space, i = false, j
	}
	flush()
	return lines
}

func isASCIIRegexSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\f' || b == '\r'
}

func collapseASCIIWhitespace(s string) string {
	var buf strings.Builder
	buf.Grow(len(s))
	inSpace := false
	for i := 0; i < len(s); i++ {
		if isASCIIRegexSpace(s[i]) {
			if !inSpace {
				buf.WriteByte(' ')
				inSpace = true
			}
			continue
		}
		inSpace = false
		buf.WriteByte(s[i])
	}
	return buf.String()
}

func searchExcerpt(length int, input interface{}) string {
	if length < 0 {
		panic("truncate: negative length")
	}
	s := toString(input)
	hasMarkup := strings.ContainsAny(s, "<>")
	fallback := func() string { return truncateFunc(length, collapseASCIIWhitespace(string(plainify(s)))) }
	var out strings.Builder
	out.Grow(min(len(s), 4096))
	count, wasSpace := 0, false
	for i := 0; i < len(s); {
		start := i
		r, size := utf8.DecodeRuneInString(s[i:])
		i += size
		if hasMarkup && r == '<' {
			end := strings.IndexByte(s[start:], '>')
			if end < 0 || strings.ContainsRune(s[start+1:start+end], '<') {
				return fallback()
			}
			i = start + end + 1
			switch s[start:i] {
			case "</p>", "<br>", "<br />":
				r = '\n'
			default:
				continue
			}
		} else if hasMarkup && (r == 0 || (r == utf8.RuneError && size == 1)) {
			return fallback()
		}
		isSpace := r < utf8.RuneSelf && isASCIIRegexSpace(byte(r))
		if hasMarkup {
			isSpace = unicode.IsSpace(r)
		}
		if isSpace && wasSpace {
			continue
		}
		wasSpace = isSpace
		if count == length {
			prefix := out.String()
			if !utf8.ValidString(prefix) {
				prefix = string([]rune(prefix))
			}
			return prefix + "…"
		}
		count++
		if r < utf8.RuneSelf && isASCIIRegexSpace(byte(r)) {
			out.WriteByte(' ')
		} else {
			out.WriteString(s[start:i])
		}
	}
	return out.String()
}
func stripTags(s string) string {
	start := strings.IndexByte(s, '<')
	if start < 0 {
		return s
	}
	end := strings.IndexByte(s[start+1:], '>')
	if end < 0 {
		return s
	}
	var buf strings.Builder
	buf.Grow(len(s))
	for start >= 0 && end >= 0 {
		buf.WriteString(s[:start])
		s = s[start+end+2:]
		if start = strings.IndexByte(s, '<'); start >= 0 {
			end = strings.IndexByte(s[start+1:], '>')
		}
	}
	buf.WriteString(s)
	return buf.String()
}
func plainify(v interface{}) template.HTML {
	s := toString(v)
	if !strings.ContainsAny(s, "<>") {
		return template.HTML(s)
	}
	pre := stripHTMLReplacerPre.Replace(s)
	preReplaced := pre != s
	s = stripTags(pre)
	if preReplaced {
		s = strings.ReplaceAll(s, hugoNewLinePlaceholder, "\n")
	}
	var wasSpace bool
	var buf strings.Builder
	buf.Grow(len(s))
	for _, r := range s {
		isSpace := unicode.IsSpace(r)
		if !(isSpace && wasSpace) {
			buf.WriteRune(r)
		}
		wasSpace = isSpace
	}
	return template.HTML(strings.ReplaceAll(buf.String(), "<", "&lt;"))
}

// RssLastBuildDate returns the RSS-formatted latest Lastmod across ctx.RegularPages.
func RssLastBuildDate(ctx interface{}) string {
	if c := asCtx(ctx); c != nil {
		if latest := c.RegularPages.latest(); latest != nil && !latest.Lastmod.IsZero() {
			return latest.Lastmod.Format("Mon, 02 Jan 2006 15:04:05 -0700")
		}
	}
	return ""
}

func uniqFunc(slice interface{}) []interface{} {
	seen, result := map[string]bool{}, []interface{}{}
	for _, item := range toSlice(slice) {
		if key := fmt.Sprintf("%v", item); !seen[key] {
			seen[key] = true
			result = append(result, item)
		}
	}
	return result
}
func querifyFunc(args ...interface{}) (string, error) {
	if len(args)%2 != 0 {
		return "", fmt.Errorf("querify requires even number of arguments")
	}
	parts := make([]string, 0, len(args)/2)
	for i := 0; i < len(args); i += 2 {
		parts = append(parts, fmt.Sprintf("%v=%v", args[i], args[i+1]))
	}
	return strings.Join(parts, "&"), nil
}
func langFormatNumberCustom(decimals int, num interface{}) string {
	if f, ok := toFloat64(num); ok {
		return fmt.Sprintf("%.*f", decimals, f)
	}
	return ""
}

func parseTimeString(s string) (time.Time, bool) {
	for _, f := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05Z07:00", "2006-01-02T15:04:05Z", "2006-01-02 15:04:05", "2006-01-02"} {
		if t, err := time.Parse(f, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}
func timeParseFunc(args ...interface{}) (*TimeResult, error) {
	if len(args) == 0 {
		return &TimeResult{value: time.Now()}, nil
	}
	s, ok := args[0].(string)
	if !ok {
		return nil, fmt.Errorf("time expects string, got %T", args[0])
	}
	if t, ok := parseTimeString(s); ok {
		return &TimeResult{value: t}, nil
	}
	return nil, fmt.Errorf("cannot parse time: %s", s)
}
func dateFormatFunc(layout string, input interface{}) (string, error) {
	switch x := input.(type) {
	case time.Time:
		return x.Format(layout), nil
	case *time.Time:
		if x != nil {
			return x.Format(layout), nil
		}
	case string:
		if t, ok := parseTimeString(x); ok {
			return t.Format(layout), nil
		}
	case int:
		return time.Unix(int64(x), 0).Format(layout), nil
	case int64:
		return time.Unix(x, 0).Format(layout), nil
	}
	return "", fmt.Errorf("dateFormat: cannot parse %v as time", input)
}

func hreflangFunc(ctx interface{}) template.HTML {
	c := asCtx(ctx)
	if c == nil || len(c.TranslationLinks) == 0 {
		return ""
	}
	defaultLang, defaultURL := "", ""
	if c.Site != nil && c.Site.Config != nil {
		defaultLang = c.Site.Config.DefaultLanguageCode()
	}
	var b strings.Builder
	for _, link := range c.TranslationLinks {
		fmt.Fprintf(&b, `<link rel="alternate" hreflang="%s" href="%s">`, link.Lang, link.URL)
		if link.Lang == defaultLang {
			defaultURL = link.URL
		}
	}
	if defaultURL != "" {
		fmt.Fprintf(&b, `<link rel="alternate" hreflang="x-default" href="%s">`, defaultURL)
	}
	return template.HTML(b.String())
}
func langPrefixFunc(ctx interface{}) string {
	if c := asCtx(ctx); c != nil {
		return c.LanguagePrefix
	}
	return ""
}
func translationLinksFunc(ctx interface{}) []TranslationLink {
	if c := asCtx(ctx); c != nil {
		return c.TranslationLinks
	}
	return nil
}
func sectionExcludedFunc(ctx interface{}, rawURL string) bool {
	c := asCtx(ctx)
	return c != nil && c.Site != nil && c.Site.Config != nil && rawURL != "" && c.Site.Config.IsSectionExcludedForLang(c.Site.LanguageCode, rawURL)
}

func substrFunc(s string, start, end int) string {
	runes := []rune(s)
	if start, end = max(start, 0), min(end, len(runes)); start >= end {
		return ""
	}
	return string(runes[start:end])
}
func defaultFunc(def, val interface{}) interface{} {
	if val == nil || val == "" || val == false {
		return def
	}
	return val
}
func condFunc(cond bool, a, b interface{}) interface{} {
	if cond {
		return a
	}
	return b
}
func sliceFunc(args ...interface{}) PageSlice { return PageSlice(args) }
func appendSliceFunc(args ...interface{}) (interface{}, error) {
	if len(args) < 2 {
		return nil, fmt.Errorf("append requires at least 2 arguments")
	}
	for i, a := range args {
		if sl, ok := asAnySlice(a); ok {
			res := append(append(append([]interface{}{}, sl...), args[:i]...), args[i+1:]...)
			if _, isPS := a.(PageSlice); isPS {
				return PageSlice(res), nil
			}
			return res, nil
		}
	}
	return nil, fmt.Errorf("no slice argument found")
}
func firstFunc(n int, s interface{}) (interface{}, error) {
	sl := toSlice(s)
	n = min(n, len(sl))
	if _, ok := s.(PageSlice); ok {
		return PageSlice(sl[:n]), nil
	}
	return sl[:n], nil
}
func lastFunc(n int, s interface{}) ([]interface{}, error) {
	sl := toSlice(s)
	return sl[len(sl)-min(n, len(sl)):], nil
}

func whereFunc(args ...interface{}) (interface{}, error) {
	if len(args) < 3 {
		return nil, fmt.Errorf("where needs at least 3 args")
	}
	orig, key, op, val, hasOp := args[0], fmt.Sprintf("%v", args[1]), "eq", args[2], len(args) == 4
	if hasOp {
		op, val = fmt.Sprintf("%v", args[2]), args[3]
	}
	matched := []interface{}{}
	for _, item := range toSlice(orig) {
		if v := extractField(item, key); v != nil && ((!hasOp && val == nil) || matchOperator(v, op, val)) {
			matched = append(matched, item)
		}
	}
	if _, isPS := orig.(PageSlice); isPS {
		return toPageSlice(matched), nil
	}
	return matched, nil
}
func matchOperator(v interface{}, op string, target interface{}) bool {
	switch op {
	case "eq", "=":
		return fmt.Sprintf("%v", v) == fmt.Sprintf("%v", target)
	case "ne", "!=":
		return fmt.Sprintf("%v", v) != fmt.Sprintf("%v", target)
	case "in":
		return inFunc(target, v)
	}
	fn := cmpOps[op]
	return fn != nil && fn(compare(v, target))
}

func mapLookup(m, key interface{}) (interface{}, bool) {
	switch v := m.(type) {
	case map[string]interface{}:
		val, ok := v[fmt.Sprintf("%v", key)]
		return val, ok
	case map[interface{}]interface{}:
		if val, ok := v[key]; ok {
			return val, true
		}
		val, ok := v[fmt.Sprintf("%v", key)]
		return val, ok
	}
	return nil, false
}
func extractField(item interface{}, key string) interface{} {
	cur := item
	for _, p := range strings.Split(key, ".") {
		if cur == nil {
			return nil
		}
		if val, ok := mapLookup(cur, p); ok {
			cur = val
			continue
		}
		rv := reflect.ValueOf(cur)
		for rv.Kind() == reflect.Ptr {
			rv = rv.Elem()
		}
		if rv.Kind() != reflect.Struct {
			return nil
		}
		if f := rv.FieldByName(p); f.IsValid() {
			cur = f.Interface()
		} else {
			return nil
		}
	}
	return cur
}
func sortFunc(slice interface{}, args ...string) ([]interface{}, error) {
	items := toSlice(slice)
	if len(items) <= 1 {
		return items, nil
	}
	keyOf := func(v interface{}) interface{} { return v }
	if len(args) > 0 && args[0] != "" {
		field := args[0]
		keyOf = func(v interface{}) interface{} { return extractField(v, field) }
	}
	return cloneSort(items, func(a, b interface{}) bool { return compare(keyOf(a), keyOf(b)) < 0 }), nil
}
func indexFunc(m interface{}, keys ...interface{}) (interface{}, error) {
	cur := m
	for _, key := range keys {
		if val, ok := mapLookup(cur, key); ok {
			cur = val
			continue
		}
		switch cur.(type) {
		case []interface{}, []string, PageSlice:
			sl := toSlice(cur)
			if idx, ok := toIntOK(key); ok && idx >= 0 && idx < len(sl) {
				cur = sl[idx]
				continue
			}
		}
		return nil, nil
	}
	return cur, nil
}

func issetFunc(m interface{}, key string) bool {
	v, ok := m.(map[string]interface{})
	_, ex := v[key]
	return ok && ex
}
func echoParamFunc(m interface{}, key string) interface{} {
	if v, ok := m.(map[string]interface{}); ok {
		if val, ex := v[key]; ex {
			return val
		}
	}
	return ""
}
func inFunc(slice, val interface{}) bool {
	target := fmt.Sprintf("%v", val)
	for _, item := range toSlice(slice) {
		if fmt.Sprintf("%v", item) == target {
			return true
		}
	}
	return false
}
func delimitFunc(slice, sep interface{}, last ...interface{}) string {
	items := toSlice(slice)
	strs := make([]string, len(items))
	for i, item := range items {
		strs[i] = fmt.Sprintf("%v", item)
	}
	if len(last) > 0 && len(strs) > 1 {
		return strings.Join(strs[:len(strs)-1], fmt.Sprintf("%v", sep)) + fmt.Sprintf("%v", last[0]) + strs[len(strs)-1]
	}
	return strings.Join(strs, fmt.Sprintf("%v", sep))
}
func lenFunc(v interface{}) int {
	if i, ok := v.(int); ok {
		return i
	}
	if v != nil {
		switch rv := reflect.ValueOf(v); rv.Kind() {
		case reflect.Slice, reflect.Array, reflect.Map, reflect.String:
			return rv.Len()
		}
	}
	return 0
}
func reverseFunc(slice interface{}) []interface{} {
	out := slices.Clone(toSlice(slice))
	slices.Reverse(out)
	return out
}
func unionFunc(slicesArg ...interface{}) []interface{} {
	var result []interface{}
	for _, s := range slicesArg {
		result = append(result, toSlice(s)...)
	}
	return result
}

func cachedRegexp(pattern string) *regexp.Regexp {
	if v, ok := regexpCache.Load(pattern); ok {
		return v.(*regexp.Regexp)
	}
	re := regexp.MustCompile(pattern)
	if regexpCacheCount.Load() < 512 {
		if _, loaded := regexpCache.LoadOrStore(pattern, re); !loaded {
			regexpCacheCount.Add(1)
		}
	}
	return re
}
func replaceREFunc(pattern, repl, src interface{}) string {
	return cachedRegexp(toString(pattern)).ReplaceAllString(toString(src), toString(repl))
}
func truncateFunc(length int, v interface{}) string {
	if length < 0 {
		panic("truncate: negative length")
	}
	s := toString(v)
	if runes := []rune(s); len(runes) > length {
		return string(runes[:length]) + "…"
	}
	return s
}
func dictFunc(args ...interface{}) (map[string]interface{}, error) {
	if len(args)%2 != 0 {
		return nil, fmt.Errorf("dict requires even number of arguments")
	}
	m := make(map[string]interface{}, len(args)/2)
	for i := 0; i < len(args); i += 2 {
		key, ok := args[i].(string)
		if !ok {
			return nil, fmt.Errorf("dict keys must be strings")
		}
		m[key] = args[i+1]
	}
	return m, nil
}
func mergeFunc(args ...interface{}) (map[string]interface{}, error) {
	result := map[string]interface{}{}
	for _, arg := range args {
		if arg == nil || reflect.ValueOf(arg).Kind() != reflect.Map {
			return nil, fmt.Errorf("merge expects maps, got %T", arg)
		}
		for it := reflect.ValueOf(arg).MapRange(); it.Next(); {
			result[fmt.Sprintf("%v", it.Key().Interface())] = it.Value().Interface()
		}
	}
	return result, nil
}
func humanizeFunc(s string) string {
	if r, sz := utf8.DecodeRuneInString(s); r >= 'a' && r <= 'z' {
		return string(r-32) + s[sz:]
	}
	return s
}

func toString(v interface{}) string {
	switch val := v.(type) {
	case nil:
		return ""
	case string:
		return val
	case []byte:
		return string(val)
	}
	if rv := reflect.ValueOf(v); rv.Kind() == reflect.String {
		return rv.String()
	}
	return fmt.Sprintf("%v", v)
}
func toSlice(v interface{}) []interface{} {
	if s, ok := asAnySlice(v); ok {
		return s
	}
	if _, ok := v.([]*interface{}); ok || v == nil {
		return nil
	}
	if rv := reflect.ValueOf(v); rv.Kind() == reflect.Slice || rv.Kind() == reflect.Array {
		out := make([]interface{}, rv.Len())
		for i := range out {
			out[i] = rv.Index(i).Interface()
		}
		return out
	}
	return nil
}
func toFloat64(v interface{}) (float64, bool) {
	switch n := v.(type) {
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case float32:
		return float64(n), true
	case float64:
		return n, true
	}
	return 0, false
}
func toIntOK(v interface{}) (int, bool) {
	if f, ok := toFloat64(v); ok {
		return int(f), true
	}
	s, _ := v.(string)
	var i int
	n, err := fmt.Sscanf(s, "%d", &i)
	return i, n == 1 && err == nil
}
func isNilValue(v interface{}) bool {
	if v == nil {
		return true
	}
	switch rv := reflect.ValueOf(v); rv.Kind() {
	case reflect.Ptr, reflect.Interface, reflect.Slice, reflect.Map, reflect.Func, reflect.Chan:
		return rv.IsNil()
	}
	return false
}
func compare(a, b interface{}) int {
	aNil, bNil := isNilValue(a), isNilValue(b)
	if aNil && bNil {
		return 0
	}
	if aNil {
		return -1
	}
	if bNil {
		return 1
	}
	if af, aok := toFloat64(a); aok {
		if bf, bok := toFloat64(b); bok {
			return cmp.Compare(af, bf)
		}
	}
	return strings.Compare(comparisonText(a), comparisonText(b))
}
func comparisonText(v interface{}) string {
	switch text := v.(type) {
	case string:
		return text
	case template.HTML:
		return string(text)
	default:
		return fmt.Sprintf("%v", v)
	}
}

func markdownifyFunc(s string) (string, error) {
	var buf bytes.Buffer
	if err := markdownifyMD.Convert([]byte(s), &buf); err != nil {
		return "", fmt.Errorf("markdownify: %w", err)
	}
	return buf.String(), nil
}
func highlightFunc(s, lang string) string {
	lexer := lexers.Get(lang)
	if lexer == nil {
		lexer = lexers.Fallback
	}
	if tokens, err := chroma.Tokenise(lexer, nil, s); err == nil {
		var buf bytes.Buffer
		if chromahtml.New(chromahtml.WithClasses(true)).Format(&buf, styles.Fallback, chroma.Literator(tokens...)) == nil {
			return buf.String()
		}
	}
	return "<pre><code>" + s + "</code></pre>"
}
