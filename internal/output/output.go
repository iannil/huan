// Package output handles writing rendered HTML and assets to the publish directory.
package output

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tdewolff/minify/v2"
	"github.com/tdewolff/minify/v2/css"
	"github.com/tdewolff/minify/v2/html"
	"github.com/tdewolff/minify/v2/js"
	mjson "github.com/tdewolff/minify/v2/json"
	"github.com/tdewolff/minify/v2/svg"
	"github.com/tdewolff/minify/v2/xml"

	"github.com/iannil/huan/internal/config"
	"github.com/iannil/huan/internal/content"
)

var (
	canonifyBareRootRe        = regexp.MustCompile(`((?:href|src)=)/([\s>])`)
	canonifyCodeRegionPattern = regexp.MustCompile(`(?s)<(?:code|pre)(?:\s[^>]*)?>.*?</(?:code|pre)>`)
	jsonLDPattern             = regexp.MustCompile(`(?s)(<script[^>]*type=["']?application/ld\+json["']?[^>]*>)(.*?)(</script>)`)
	extMediaType              = map[string]string{
		".html": "text/html", ".htm": "text/html", ".css": "text/css",
		".js": "application/javascript", ".mjs": "application/javascript",
		".json": "application/json", ".svg": "image/svg+xml", ".xml": "application/xml",
	}
)

type (
	Writer struct {
		mu                       sync.Mutex
		pathLocks                [256]sync.Mutex
		publishDir, absPub       string
		resolvedPub              atomic.Pointer[string]
		pubOnce                  sync.Once
		ioSem                    chan struct{}
		minifier                 *Minifier
		canonOpts                *CanonifyOptions
		dirs, verifiedDirs       sync.Map
		written, failures, bytes atomic.Int64
		freshDir                 bool
		htmlTransforms           []func(relPath, html string) (string, error)
		inPlace                  *inPlaceState
	}
	recordedPayload struct {
		str   string
		bytes []byte
		isStr bool
	}
	CanonifyOptions struct {
		BaseURL   string
		IsHome    bool
		OnRewrite func(urlPath string)
	}
	Minifier struct {
		m    *minify.M
		bufs sync.Pool
	}
	WriteFileFunc func(relPath string, data []byte) error
	ContentItem   struct {
		Title       string   `json:"title"`
		URL         string   `json:"url"`
		Date        string   `json:"date"`
		Description string   `json:"description,omitempty"`
		Summary     string   `json:"summary,omitempty"`
		Plain       string   `json:"plain,omitempty"`
		Tags        []string `json:"tags,omitempty"`
	}
)

var globalIOSem = make(chan struct{}, min(max(runtime.GOMAXPROCS(0), 1), defaultWriteConcurrency))

func NewWriter(publishDir string) *Writer {
	return &Writer{publishDir: publishDir, ioSem: globalIOSem}
}
func NewWriterWithMinify(publishDir string) *Writer {
	return &Writer{publishDir: publishDir, ioSem: globalIOSem, minifier: NewMinifier()}
}
func (w *Writer) SetCanonify(opts CanonifyOptions) { w.canonOpts = &opts }
func (w *Writer) SetFreshDir(fresh bool)           { w.freshDir = fresh }
func (w *Writer) SetHTMLTransforms(fns ...func(relPath, html string) (string, error)) {
	w.htmlTransforms = fns
}
func CleanPublishDir(publishDir string) error      { return os.RemoveAll(publishDir) }
func PathToFilePath(rel, publishDir string) string {
	return filepath.Join(publishDir, strings.TrimPrefix(rel, "/"))
}
func (w *Writer) Stats() (int, int64) { return int(w.written.Load()), w.bytes.Load() }
func (w *Writer) Failures() int       { return int(w.failures.Load()) }
func mediaTypeForExt(p string) string { return extMediaType[strings.ToLower(filepath.Ext(p))] }

func URLToFilePath(url, publishDir string) string {
	if clean := strings.Trim(url, "/"); clean != "" {
		return filepath.Join(publishDir, clean, "index.html")
	}
	return filepath.Join(publishDir, "index.html")
}

func (w *Writer) resolvePubDir() string {
	if p := w.resolvedPub.Load(); p != nil {
		return *p
	}
	if r, err := filepath.EvalSymlinks(w.absPub); err == nil {
		w.resolvedPub.Store(&r)
		return r
	}
	// Resolve deepest existing ancestor so confinement holds even before publishDir is created.
	cur := w.absPub
	var tail []string
	for {
		if r, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				r = filepath.Join(r, tail[i])
			}
			return r
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return w.absPub
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

func (w *Writer) confinedPath(relPath string) (string, error) {
	w.pubOnce.Do(func() {
		if abs, err := filepath.Abs(w.publishDir); err == nil {
			w.absPub = abs
		} else {
			w.absPub = filepath.Clean(w.publishDir)
		}
		if r, err := filepath.EvalSymlinks(w.absPub); err == nil {
			w.resolvedPub.Store(&r)
		}
	})
	fullPath := PathToFilePath(relPath, w.publishDir)
	absFull := fullPath
	if !filepath.IsAbs(absFull) {
		absFull = filepath.Join(w.absPub, strings.TrimPrefix(relPath, "/"))
	}
	absFull, sep := filepath.Clean(absFull), string(filepath.Separator)
	if rel, err := filepath.Rel(w.absPub, absFull); err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+sep) {
		return "", fmt.Errorf("output path %q escapes publish directory", relPath)
	}
	if w.freshDir {
		return fullPath, nil
	}
	resolvedPub := w.resolvePubDir()
	absDir := filepath.Dir(absFull)
	if openNoFollowFlag == 0 {
		if info, err := os.Lstat(absFull); err == nil && info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("output path %q targets a symlink", relPath)
		}
	}
	if _, verified := w.verifiedDirs.Load(absDir); !verified {
		for check := absDir; check != w.absPub && strings.HasPrefix(check, w.absPub+sep); check = filepath.Dir(check) {
			if _, ok := w.verifiedDirs.Load(check); ok {
				break
			}
			info, lerr := os.Lstat(check)
			if lerr != nil {
				continue
			}
			rc, err := filepath.EvalSymlinks(check)
			if err != nil {
				if info.Mode()&os.ModeSymlink != 0 {
					return "", fmt.Errorf("output path %q escapes publish directory via symlink", relPath)
				}
				continue
			}
			if r2, rerr := filepath.Rel(resolvedPub, rc); rerr != nil || r2 == ".." || strings.HasPrefix(r2, ".."+sep) {
				return "", fmt.Errorf("output path %q escapes publish directory via symlink", relPath)
			}
			w.verifiedDirs.Store(check, struct{}{})
			break
		}
	}
	return fullPath, nil
}

func (w *Writer) Write(relPath, content string) error {
	if w.minifier != nil {
		content = w.minifier.Minify(relPath, content)
	}
	if mediaTypeForExt(relPath) == "text/html" {
		if w.canonOpts != nil {
			opts := *w.canonOpts
			opts.IsHome = relPath == "index.html" || (strings.HasPrefix(relPath, "page/") && strings.HasSuffix(relPath, "/index.html"))
			content = Canonify(content, opts)
		}
		for _, fn := range w.htmlTransforms {
			if out, err := fn(relPath, content); err == nil {
				content = out
			}
		}
	}
	return w.writePayload(relPath, recordedPayload{str: content, isStr: true})
}

func (w *Writer) WriteBytesPath(relPath string, data []byte) error {
	return w.writePayload(relPath, recordedPayload{bytes: data})
}

func (w *Writer) WriteBytes(relPath string, data []byte) error {
	if w.minifier != nil {
		data = w.minifier.MinifyBytes(relPath, data)
	}
	return w.writePayload(relPath, recordedPayload{bytes: data})
}

func (w *Writer) writePayload(relPath string, p recordedPayload) error {
	var hash [16]byte
	if w.inPlace != nil {
		if p.isStr {
			hash = hash128String(p.str)
		} else {
			hash = hash128Bytes(p.bytes)
		}
	}
	return w.withPathLock(relPath, func(fullPath string) error {
		if w.trySkipInPlace(relPath, fullPath, p.size(), hash) {
			return nil
		}
		if err := w.emitFile(fullPath, p.size(), func(dst string) error {
			return retryPermission(dst, func() error {
				return p.writeFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|openNoFollowFlag, 0644)
			})
		}); err != nil {
			return err
		}
		w.recordInPlaceWritten(relPath, fullPath, p.size(), hash)
		return nil
	})
}

func (w *Writer) withPathLock(relPath string, fn func(string) error) error {
	p := strings.ToLower(filepath.Clean(PathToFilePath(relPath, w.publishDir)))
	var h uint32 = 2166136261
	for i := range len(p) {
		h = (h ^ uint32(p[i])) * 16777619
	}
	lock := &w.pathLocks[h%uint32(len(w.pathLocks))]
	lock.Lock()
	defer lock.Unlock()
	fullPath, err := w.confinedPath(relPath)
	if err != nil {
		return w.recordFail(err)
	}
	return fn(fullPath)
}

func (w *Writer) emitFile(fullPath string, size int64, emit func(string) error) error {
	if w.ioSem != nil {
		w.ioSem <- struct{}{}
		defer func() { <-w.ioSem }()
	}
	if dir := filepath.Dir(fullPath); dir != "" {
		if err := w.ensureDir(dir); err != nil {
			return w.recordFail(fmt.Errorf("mkdir %s: %w", dir, err))
		}
	}
	if err := emit(fullPath); err != nil {
		return w.recordFail(fmt.Errorf("write %s: %w", fullPath, err))
	}
	w.written.Add(1)
	w.bytes.Add(size)
	return nil
}

func (w *Writer) CopyStatic(srcDir string, excludes []string) error {
	if info, err := os.Stat(srcDir); os.IsNotExist(err) || (err == nil && !info.IsDir()) {
		return nil
	} else if err != nil {
		return w.recordFail(err)
	}
	sem := make(chan struct{}, max(runtime.GOMAXPROCS(0), 1))
	var wg sync.WaitGroup
	var mu sync.Mutex
	var firstErr error
	var failed atomic.Bool
	walkErr := filepath.WalkDir(srcDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p == srcDir {
				return nil
			}
			rel, rerr := filepath.Rel(srcDir, p)
			if rerr != nil {
				return rerr
			}
			relSlash := filepath.ToSlash(rel)
			relDir := relSlash + "/"
			for _, ex := range excludes {
				if ex != "" && strings.HasPrefix(relDir, ex) {
					return filepath.SkipDir
				}
			}
			hasNestedExclude := slices.ContainsFunc(excludes, func(ex string) bool {
				return ex != "" && strings.HasPrefix(ex, relDir)
			})
			if !hasNestedExclude && w.tryCloneDir(p, relSlash) {
				return filepath.SkipDir
			}
			return nil
		}
		var knownSize int64 = -1
		if d.Type()&os.ModeSymlink != 0 {
			if ti, serr := os.Stat(p); serr != nil || ti.IsDir() {
				return nil
			} else {
				knownSize = ti.Size()
			}
		} else if info, ierr := d.Info(); ierr == nil {
			knownSize = info.Size()
		}
		rel, err := filepath.Rel(srcDir, p)
		if err != nil {
			return err
		}
		if rel = filepath.ToSlash(rel); slices.ContainsFunc(excludes, func(ex string) bool { return ex != "" && strings.HasPrefix(rel, ex) }) {
			return nil
		}
		if failed.Load() {
			return filepath.SkipAll
		}
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			if cerr := w.copyFileSized(p, rel, knownSize); cerr != nil {
				mu.Lock()
				firstErr = cmp.Or(firstErr, cerr)
				mu.Unlock()
				failed.Store(true)
			}
		})
		return nil
	})
	wg.Wait()
	return cmp.Or(w.recordFail(walkErr), firstErr)
}

func scanCloneableDir(src string) (files, totalBytes int64, ok bool) {
	ok = true
	err := filepath.WalkDir(src, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			ok = false
			return filepath.SkipAll
		}
		if d.Type()&os.ModeSymlink != 0 {
			ok = false
			return filepath.SkipAll
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			ok = false
			return filepath.SkipAll
		}
		info, ierr := d.Info()
		if ierr != nil {
			ok = false
			return filepath.SkipAll
		}
		files++
		totalBytes += info.Size()
		return nil
	})
	return files, totalBytes, ok && err == nil
}

func (w *Writer) tryCloneDir(src, relPath string) bool {
	if openNoFollowFlag == 0 || w.inPlace != nil {
		return false
	}
	files, totalBytes, ok := scanCloneableDir(src)
	if !ok {
		return false
	}
	var cloned bool
	_ = w.withPathLock(relPath, func(dst string) error {
		if w.ioSem != nil {
			w.ioSem <- struct{}{}
			defer func() { <-w.ioSem }()
		}
		if err := w.ensureDir(filepath.Dir(dst)); err != nil {
			return err
		}
		if err := cloneFile(src, dst); err == nil {
			w.dirs.Store(dst, struct{}{})
			w.written.Add(files)
			w.bytes.Add(totalBytes)
			cloned = true
		}
		return nil
	})
	return cloned
}

func (w *Writer) copyFile(src, relPath string) error {
	return w.copyFileSized(src, relPath, -1)
}

func (w *Writer) copyFileSized(src, relPath string, size int64) error {
	return w.withPathLock(relPath, func(dst string) error {
		if w.inPlace != nil {
			data, err := os.ReadFile(src)
			if err != nil {
				return w.recordFail(fmt.Errorf("read %s: %w", src, err))
			}
			sz, h := int64(len(data)), hash128Bytes(data)
			if w.trySkipInPlace(relPath, dst, sz, h) {
				return nil
			}
			if err := w.emitFile(dst, sz, func(t string) error {
				return retryPermission(t, func() error {
					return recordedPayload{bytes: data}.writeFile(t, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|openNoFollowFlag, 0644)
				})
			}); err != nil {
				return err
			}
			w.recordInPlaceWritten(relPath, dst, sz, h)
			return nil
		}
		if size < 0 {
			info, err := os.Stat(src)
			if err != nil {
				return w.recordFail(fmt.Errorf("stat %s: %w", src, err))
			}
			size = info.Size()
		}
		return w.emitFile(dst, size, func(t string) error {
			return retryPermission(t, func() error { return copyTo(src, t, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|openNoFollowFlag) })
		})
	})
}

func (w *Writer) ensureDir(dir string) error {
	if _, ok := w.dirs.Load(dir); ok {
		return nil
	}
	if os.Mkdir(dir, 0755) != nil {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return err
		}
	}
	w.dirs.Store(dir, struct{}{})
	if !w.freshDir {
		if absDir := dir; filepath.IsAbs(absDir) {
			w.verifiedDirs.Store(absDir, struct{}{})
		} else if w.absPub != "" {
			if a, err := filepath.Abs(dir); err == nil {
				w.verifiedDirs.Store(a, struct{}{})
			}
		}
	}
	return nil
}

func (w *Writer) recordFail(err error) error {
	if err != nil {
		w.failures.Add(1)
	}
	return err
}

func (p recordedPayload) size() int64 {
	if p.isStr {
		return int64(len(p.str))
	}
	return int64(len(p.bytes))
}

func (p recordedPayload) writeFile(dst string, flags int, perm fs.FileMode) error {
	f, err := os.OpenFile(dst, flags, perm)
	if err != nil {
		return err
	}
	if p.isStr {
		_, err = f.WriteString(p.str)
	} else {
		_, err = f.Write(p.bytes)
	}
	return cmp.Or(err, f.Close())
}

func writeStringFile(dst, content string, perm fs.FileMode) error {
	return recordedPayload{str: content, isStr: true}.writeFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
}

func retryPermission(dst string, fn func() error) error {
	err := fn()
	if err != nil && errors.Is(err, fs.ErrPermission) {
		if info, lerr := os.Lstat(dst); lerr == nil && info.Mode().IsRegular() && os.Remove(dst) == nil {
			return fn()
		}
	}
	return err
}

func copyTo(src, dst string, flags int) error {
	if cloneFile(src, dst) == nil {
		return nil
	}
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open %s: %w", src, err)
	}
	defer in.Close()
	out, err := os.OpenFile(dst, flags, 0666)
	if err != nil {
		return fmt.Errorf("create %s: %w", dst, err)
	}
	_, err = io.Copy(out, in)
	if err = cmp.Or(err, out.Close()); err != nil {
		return fmt.Errorf("copy to %s: %w", dst, err)
	}
	return nil
}

func Canonify(html string, opts CanonifyOptions) string {
	if opts.BaseURL == "" {
		return html
	}
	html = applyCanonifyOutsideCode(html, strings.TrimRight(opts.BaseURL, "/"), opts.OnRewrite)
	if opts.IsHome {
		if i := strings.Index(html, "<head>"); i >= 0 {
			html = html[:i+6] + `<meta name=generator content="Hugo 0.160.1">` + html[i+6:]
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
	if strings.Contains(base, "$") || strings.Contains(base, "href") || strings.Contains(base, "src") {
		html = rewriteCanonifyAttributesSinglePass(html, base, 0, obs)
		html = rewriteCanonifyAttributesSinglePass(html, base, 1, obs)
		if strings.Contains(base, "$") {
			return canonifyBareRootRe.ReplaceAllString(html, "${1}"+base+"/${2}")
		}
		return rewriteCanonifyAttributesSinglePass(html, base, 2, obs)
	}
	return rewriteCanonifyAttributesSinglePass(html, base, 3, obs)
}

func canonifySpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f'
}

// mode: 0=quoted only, 1=unquoted path, 2=bare root, 3=fused single pass.
func rewriteCanonifyAttributesSinglePass(html, base string, mode uint8, obs func(string)) string {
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
		if strings.HasPrefix(html[start:], "href") {
			cur += 4
		} else if strings.HasPrefix(html[start:], "src") {
			cur += 3
		} else {
			continue
		}
		hadSpace := false
		if mode == 0 || mode == 3 {
			for cur < len(html) && canonifySpace(html[cur]) {
				hadSpace = true
				cur++
			}
		}
		if cur >= len(html) || html[cur] != '=' {
			continue
		}
		cur++
		if mode == 0 || mode == 3 {
			for cur < len(html) && canonifySpace(html[cur]) {
				hadSpace = true
				cur++
			}
		}
		if cur >= len(html) {
			continue
		}
		var pathStart, valueEnd int
		var nested string
		if (mode == 0 || mode == 3) && html[cur] == '"' {
			cur++
			if cur >= len(html) || html[cur] != '/' {
				continue
			}
			pathStart = cur
			cur++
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
			if mode == 3 {
				sub := html[pathStart:cur]
				if strings.Contains(sub, "href=") || strings.Contains(sub, "src=") {
					nested = rewriteCanonifyAttributesSinglePass(rewriteCanonifyAttributesSinglePass(sub, base, 1, obs), base, 2, obs)
				}
			}
		} else if mode != 0 && !hadSpace && html[cur] == '/' {
			pathStart = cur
			cur++
			if cur < len(html) && (canonifySpace(html[cur]) || html[cur] == '>') {
				if mode == 1 {
					continue
				}
				cur++
				pos, valueEnd = cur, cur-1
			} else {
				if mode == 2 {
					continue
				}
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
			}
		} else {
			continue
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
		if nested != "" {
			sb.WriteString(nested)
		} else {
			sb.WriteString(html[pathStart:cur])
		}
		copied = cur
	}
	if !changed {
		return html
	}
	sb.WriteString(html[copied:])
	return sb.String()
}

func minifyJSONLD(html string) string {
	if !strings.Contains(html, "application/ld+json") {
		return html
	}
	var sb strings.Builder
	copied, changed := 0, false
	for _, m := range jsonLDPattern.FindAllStringSubmatchIndex(html, -1) {
		orig, body := html[m[4]:m[5]], strings.TrimSpace(html[m[4]:m[5]])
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

type cachedSubMinifier struct {
	inner minify.Minifier
	cache sync.Map
}

func (c *cachedSubMinifier) Minify(m *minify.M, w io.Writer, r io.Reader, params map[string]string) error {
	raw, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	if len(params) == 0 && len(raw) <= 8192 {
		key := string(raw)
		if v, ok := c.cache.Load(key); ok {
			_, err = w.Write(v.([]byte))
			return err
		}
		var out bytes.Buffer
		if err := c.inner.Minify(m, &out, bytes.NewReader(raw), params); err != nil {
			return err
		}
		res := out.Bytes()
		c.cache.Store(key, res)
		_, err = w.Write(res)
		return err
	}
	return c.inner.Minify(m, w, bytes.NewReader(raw), params)
}

func NewMinifier() *Minifier {
	m := minify.New()
	m.Add("text/html", &html.Minifier{KeepDocumentTags: true, KeepEndTags: true, KeepSpecialComments: true, KeepDefaultAttrVals: true})
	cssMin := &cachedSubMinifier{inner: &css.Minifier{}}
	jsMin := &cachedSubMinifier{inner: &js.Minifier{}}
	svgMin := &cachedSubMinifier{inner: &svg.Minifier{}}
	m.Add("text/css", cssMin)
	m.Add("application/javascript", jsMin)
	m.Add("text/javascript", jsMin)
	m.Add("application/json", &mjson.Minifier{})
	m.Add("image/svg+xml", svgMin)
	m.Add("application/xml", &xml.Minifier{})
	m.Add("text/xml", &xml.Minifier{})
	return &Minifier{m: m}
}

func (mi *Minifier) Minify(relPath, content string) string {
	if mi != nil {
		if mt := mediaTypeForExt(relPath); mt != "" {
			if mt == "text/html" {
				return mi.minifyHTMLFast(content)
			}
			buf, _ := mi.bufs.Get().(*bytes.Buffer)
			if buf == nil {
				buf = bytes.NewBuffer(make([]byte, 0, len(content)))
			} else {
				buf.Reset()
			}
			err := mi.m.Minify(mt, buf, strings.NewReader(content))
			if err == nil {
				out := buf.String()
				if buf.Cap() <= 256<<10 {
					mi.bufs.Put(buf)
				}
				return out
			}
			if buf.Cap() <= 256<<10 {
				mi.bufs.Put(buf)
			}
		}
	}
	return content
}

func (mi *Minifier) MinifyBytes(relPath string, data []byte) []byte {
	if mi != nil {
		if mt := mediaTypeForExt(relPath); mt != "" {
			if mt == "text/html" {
				return []byte(mi.minifyHTMLFast(string(data)))
			}
			var buf bytes.Buffer
			if mi.m.Minify(mt, &buf, bytes.NewReader(data)) == nil {
				return buf.Bytes()
			}
		}
	}
	return data
}

func isRawHTMLTag(name string) bool {
	return strings.EqualFold(name, "pre") || strings.EqualFold(name, "code") ||
		strings.EqualFold(name, "textarea") || strings.EqualFold(name, "script") ||
		strings.EqualFold(name, "style")
}

func findRawCloseTag(s string, start int, tagName string) int {
	n := len(tagName)
	for i := start; i < len(s); {
		off := strings.Index(s[i:], "</")
		if off < 0 {
			return -1
		}
		p := i + off + 2
		if p+n < len(s) && strings.EqualFold(s[p:p+n], tagName) {
			j := p + n
			for j < len(s) && canonifySpace(s[j]) {
				j++
			}
			if j < len(s) && s[j] == '>' {
				return j + 1
			}
		}
		i = p
	}
	return -1
}

// minifyHTMLFast performs single-pass HTML whitespace and comment minification
// while preserving <pre>, <code>, and <textarea> verbatim and reusing cached
// CSS/JS sub-minifiers for <style> and <script> blocks.
func (mi *Minifier) minifyHTMLFast(s string) string {
	var sb strings.Builder
	sb.Grow(len(s))
	n := len(s)
	lastWasTagEnd := true
	for i := 0; i < n; {
		c := s[i]
		if c == '<' {
			// Comment: <!-- ... -->
			if i+4 <= n && s[i:i+4] == "<!--" {
				end := strings.Index(s[i+4:], "-->")
				if end < 0 {
					sb.WriteString(s[i:])
					break
				}
				// Preserve conditional/special comments (<!--[if, <!--!, <!--#).
				if i+4 < n && (s[i+4] == '[' || s[i+4] == '!' || s[i+4] == '#') {
					sb.WriteString(s[i : i+4+end+3])
				}
				i += 4 + end + 3
				continue
			}
			// Find tag end respecting quoted attributes.
			j := i + 1
			for j < n {
				ch := s[j]
				if ch == '"' || ch == '\'' {
					j++
					for j < n && s[j] != ch {
						j++
					}
					if j < n {
						j++
					}
					continue
				}
				if ch == '>' {
					j++
					break
				}
				j++
			}
			tag := s[i:j]
			// Check for raw-text opening tag (<pre, <code, <textarea, <script, <style).
			if len(tag) >= 4 && tag[1] != '/' && tag[1] != '!' && tag[1] != '?' {
				ns := 1
				ne := ns
				for ne < len(tag)-1 && !canonifySpace(tag[ne]) && tag[ne] != '/' && tag[ne] != '>' {
					ne++
				}
				tagName := tag[ns:ne]
				if isRawHTMLTag(tagName) {
					closeEnd := findRawCloseTag(s, j, tagName)
					if closeEnd > 0 {
						if strings.EqualFold(tagName, "style") {
							closeStart := strings.LastIndex(s[j:closeEnd], "</") + j
							sb.WriteString(tag)
							if out, err := mi.m.String("text/css", s[j:closeStart]); err == nil {
								sb.WriteString(out)
							} else {
								sb.WriteString(s[j:closeStart])
							}
							sb.WriteString(s[closeStart:closeEnd])
						} else if strings.EqualFold(tagName, "script") && !strings.Contains(strings.ToLower(tag), "application/ld+json") {
							closeStart := strings.LastIndex(s[j:closeEnd], "</") + j
							sb.WriteString(tag)
							if out, err := mi.m.String("application/javascript", s[j:closeStart]); err == nil {
								sb.WriteString(out)
							} else {
								sb.WriteString(s[j:closeStart])
							}
							sb.WriteString(s[closeStart:closeEnd])
						} else {
							sb.WriteString(s[i:closeEnd])
						}
						i = closeEnd
						lastWasTagEnd = true
						continue
					}
				}
			}
			sb.WriteString(tag)
			i = j
			lastWasTagEnd = true
			continue
		}
		if canonifySpace(c) {
			j := i + 1
			for j < n && canonifySpace(s[j]) {
				j++
			}
			// Drop inter-tag whitespace (between '>' and '<'), collapse text whitespace to a single space.
			if !(lastWasTagEnd && (j >= n || s[j] == '<')) {
				sb.WriteByte(' ')
			}
			i = j
			continue
		}
		// Copy contiguous non-space, non-'<' text run in one slice write.
		j := i + 1
		for j < n && s[j] != '<' && !canonifySpace(s[j]) {
			j++
		}
		sb.WriteString(s[i:j])
		i = j
		lastWasTagEnd = false
	}
	return sb.String()
}

func dirWriteFunc(outputDir string) WriteFileFunc {
	return func(relPath string, data []byte) error {
		return os.WriteFile(filepath.Join(outputDir, filepath.FromSlash(relPath)), data, 0o644)
	}
}

func GenerateContentAPI(outputDir string, site *content.Site, cfg *config.Config, includeDrafts, includeFuture, includeExpired bool, now time.Time) error {
	if err := os.MkdirAll(filepath.Join(outputDir, "api"), 0o755); err != nil {
		return fmt.Errorf("mkdir api: %w", err)
	}
	return GenerateContentAPIWith(dirWriteFunc(outputDir), site, cfg, includeDrafts, includeFuture, includeExpired, now)
}

func GenerateContentAPIWith(write WriteFileFunc, site *content.Site, cfg *config.Config, includeDrafts, includeFuture, includeExpired bool, now time.Time) error {
	sections := map[string][]ContentItem{}
	for _, p := range site.Pages {
		if p.Kind != "page" || p.Section == "" || (p.Draft && !includeDrafts) ||
			p.Build.List == "never" || p.Build.Render == "never" ||
			(!includeFuture && !p.PublishDateParsed.IsZero() && p.PublishDateParsed.After(now)) ||
			(!includeExpired && !p.ExpiryDateParsed.IsZero() && p.ExpiryDateParsed.Before(now)) {
			continue
		}
		sections[p.Section] = append(sections[p.Section], ContentItem{
			Title: p.Title, URL: cfg.BaseURL + strings.TrimPrefix(p.URL, "/"), Date: p.Date,
			Description: p.Description, Summary: string(p.Summary), Plain: p.Plain, Tags: p.Tags,
		})
	}
	for section, items := range sections {
		slices.SortStableFunc(items, func(a, b ContentItem) int { return cmp.Or(cmp.Compare(b.Date, a.Date), cmp.Compare(a.URL, b.URL)) })
		data, err := json.MarshalIndent(items, "", "  ")
		if err != nil {
			return fmt.Errorf("marshal %s: %w", section, err)
		}
		if err := write("api/"+section+".json", data); err != nil {
			return fmt.Errorf("write api/%s.json: %w", section, err)
		}
	}
	return nil
}

func GenerateLlmsTxt(outputDir, sourceDir string, cfg *config.Config) error {
	return GenerateLlmsTxtWith(dirWriteFunc(outputDir), sourceDir, cfg)
}

func GenerateLlmsTxtWith(write WriteFileFunc, sourceDir string, cfg *config.Config) error {
	if data, err := os.ReadFile(filepath.Join(sourceDir, "layouts", "llms.txt")); err == nil {
		return write("llms.txt", data)
	}
	var buf strings.Builder
	fmt.Fprintf(&buf, "# %s\n\n", cfg.Title)
	if cfg.Params.Description != "" {
		fmt.Fprintf(&buf, "> %s\n\n", cfg.Params.Description)
	}
	if cfg.Params.SubTitle != "" {
		fmt.Fprintf(&buf, "%s\n\n", cfg.Params.SubTitle)
	}
	if len(cfg.Params.MainSections) > 0 {
		buf.WriteString("## Content\n\n")
		for _, s := range cfg.Params.MainSections {
			fmt.Fprintf(&buf, "- [%s](%s%s/)\n", s, cfg.BaseURL, s)
		}
		buf.WriteString("\n")
	}
	fmt.Fprintf(&buf, "## Links\n\n- [Home](%s)\n", cfg.BaseURL)
	if cfg.Sitemap.Filename != "" {
		fmt.Fprintf(&buf, "- [Sitemap](%s%s)\n", cfg.BaseURL, cfg.Sitemap.Filename)
	}
	return write("llms.txt", []byte(buf.String()))
}
