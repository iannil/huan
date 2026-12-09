package admin

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/iannil/huan/internal/config"
	"github.com/iannil/huan/internal/content"
	"github.com/iannil/huan/internal/plugin"
	"github.com/iannil/huan/internal/theme"
	"github.com/iannil/huan/internal/version"
	"gopkg.in/yaml.v3"
)

//go:embed dist/*
var adminDist embed.FS

const AdminTokenEnvVar = "HUAN_ADMIN_TOKEN"

type (
	ContentItem struct {
		Title       string   `json:"title"`
		RelPath     string   `json:"relPath"`
		FilePath    string   `json:"filePath"`
		Section     string   `json:"section"`
		Kind        string   `json:"kind"`
		Draft       bool     `json:"draft"`
		Hidden      bool     `json:"hidden"`
		Date        string   `json:"date"`
		Tags        []string `json:"tags"`
		Description string   `json:"description"`
		Slug        string   `json:"slug"`
		Language    string   `json:"language"`
		URL         string   `json:"url"`
	}
	ContentDetail struct {
		ContentItem
		RawContent  string         `json:"rawContent"`
		Frontmatter map[string]any `json:"frontmatter"`
	}
	ContentListResponse struct {
		Sections map[string][]ContentItem `json:"sections"`
		Tree     []*TreeNode              `json:"tree"`
		Total    int                      `json:"total"`
	}
	StatusResponse struct {
		Title            string         `json:"title"`
		BaseURL          string         `json:"baseURL"`
		ServeURL         string         `json:"serveURL"`
		Version          string         `json:"version"`
		Total            int            `json:"total"`
		Published        int            `json:"published"`
		Drafts           int            `json:"drafts"`
		Sections         int            `json:"sections"`
		Languages        []string       `json:"languages"`
		MediaCount       int            `json:"mediaCount"`
		SectionBreakdown map[string]int `json:"sectionBreakdown"`
		RecentContent    []ContentItem  `json:"recentContent,omitempty"`
	}
	CreateContentRequest struct {
		Section  string `json:"section"`
		Filename string `json:"filename"`
		Title    string `json:"title"`
		Draft    bool   `json:"draft"`
	}
	UpdateContentRequest struct {
		Frontmatter map[string]any `json:"frontmatter"`
		RawContent  string         `json:"rawContent"`
	}
	TreeNode struct {
		Name     string      `json:"name"`
		Path     string      `json:"path"`
		Type     string      `json:"type"`
		Count    int         `json:"count"`
		Children []*TreeNode `json:"children"`
	}
	LanguageInfo struct {
		Language string `json:"language"`
		RelPath  string `json:"relPath"`
		Title    string `json:"title"`
		Draft    bool   `json:"draft"`
	}
	SiblingResponse struct {
		Current  string         `json:"current"`
		Siblings []LanguageInfo `json:"siblings"`
	}
	PluginManageRequest struct {
		Name string `json:"name"`
		Path string `json:"path"`
	}
	PluginManageResponse struct {
		Status string             `json:"status"`
		Plugin *plugin.PluginInfo `json:"plugin,omitempty"`
	}
	APIError struct {
		Error string `json:"error"`
	}
	ThemeListResponse struct {
		Themes []ThemeInfo `json:"themes"`
		Active string      `json:"active"`
	}
	ThemeInfo struct {
		Name        string `json:"name"`
		Version     string `json:"version"`
		Author      string `json:"author"`
		Description string `json:"description"`
		Active      bool   `json:"active"`
		Templates   int    `json:"templates"`
		Funcs       int    `json:"funcs"`
	}
	SiteSettings struct {
		Title       string         `json:"title" yaml:"title"`
		EnableEmoji bool           `json:"enableEmoji" yaml:"enableEmoji"`
		Minify      bool           `json:"minify" yaml:"minify"`
		Paginate    int            `json:"paginate" yaml:"paginate"`
		SummaryLen  int            `json:"summaryLength" yaml:"summaryLength"`
		Params      ParamsSettings `json:"params" yaml:"params"`
	}
	ParamsSettings struct {
		SubTitle        string `json:"subTitle" yaml:"subTitle"`
		FooterSlogan    string `json:"footerSlogan" yaml:"footerSlogan"`
		Description     string `json:"description" yaml:"description"`
		Copyrights      string `json:"copyrights" yaml:"copyrights"`
		GoogleAnalytics string `json:"googleAnalytics" yaml:"googleAnalytics"`
		CDNURL          string `json:"cdnURL" yaml:"cdnURL"`
		EnableMathJax   bool   `json:"enableMathJax" yaml:"enableMathJax"`
		EnableSummary   bool   `json:"enableSummary" yaml:"enableSummary"`
	}
	HandlerOptions struct {
		Cfg                                             *config.Config
		SourceDir, ServeURL, BindAddr, Token, MemoryDir string
		Rebuild                                         func()
		RequireToken                                    bool
		PluginManager                                   *plugin.LifecycleManager
		ThemeManager                                    *theme.Manager
	}
	AuditAction string
	AuditRecord struct {
		Action                    AuditAction
		Path, BeforeSHA, AfterSHA string
		OccurredAt                time.Time
	}
	AuditLogger struct {
		memoryDir string
		mu        sync.Mutex
	}
	apiHandlerConfig struct {
		contentDir, staticDir, sourceDir, siteTitle, baseURL, serveURL string
		rebuild                                                        func()
		audit                                                          *AuditLogger
		pluginManager                                                  *plugin.LifecycleManager
		themeManager                                                   *theme.Manager
	}
	apiHandler struct{ apiHandlerConfig }
	httpError  struct {
		status int
		msg    string
	}
	mediaItem struct {
		Name string `json:"name"`
		Path string `json:"path"`
		Size int64  `json:"size"`
		Ext  string `json:"ext"`
	}
)

const (
	ActionContentCreate  AuditAction = "content.create"
	ActionContentUpdate  AuditAction = "content.update"
	ActionContentDelete  AuditAction = "content.delete"
	ActionSettingsUpdate AuditAction = "settings.update"
	ActionSettingsYAML   AuditAction = "settings.yaml.update"
	ActionMediaUpload    AuditAction = "media.upload"
	ActionMediaDelete    AuditAction = "media.delete"
	ActionPluginLoad     AuditAction = "plugin.load"
	ActionPluginUnload   AuditAction = "plugin.unload"
	ActionPluginReload   AuditAction = "plugin.reload"
)

var (
	pluginErrCodes = map[error]int{
		plugin.ErrPluginNameConflict: http.StatusConflict,
		plugin.ErrMissingInitSymbol:  http.StatusBadRequest,
		plugin.ErrPluginNotFound:     http.StatusNotFound,
	}
	yamlScalarTags = map[string]string{"string": "!!str", "bool": "!!bool", "int": "!!int"}
	mediaExts      = map[string]bool{
		".jpg": true, ".jpeg": true, ".png": true, ".gif": true, ".webp": true, ".avif": true,
		".svg": true, ".bmp": true, ".ico": true, ".mp4": true, ".webm": true, ".ogg": true,
		".mp3": true, ".wav": true, ".flac": true, ".pdf": true, ".zip": true, ".gz": true,
	}
)

func NewHandler(opts HandlerOptions) http.Handler {
	mux := http.NewServeMux()
	var api http.Handler = newAPIHandler(apiHandlerConfig{
		filepath.Join(opts.SourceDir, "content"), filepath.Join(opts.SourceDir, "static"),
		opts.SourceDir, opts.Cfg.Title, opts.Cfg.BaseURL, opts.ServeURL,
		opts.Rebuild, NewAuditLogger(opts.MemoryDir), opts.PluginManager, opts.ThemeManager,
	})
	if opts.RequireToken {
		api = TokenMiddleware(api, opts.Token)
	}
	mux.Handle("/admin/api/", api)
	subFS, _ := fs.Sub(adminDist, "dist")
	stripped := http.StripPrefix("/admin/", http.FileServer(http.FS(subFS)))
	mux.HandleFunc("/admin/", func(w http.ResponseWriter, r *http.Request) {
		if clean := strings.TrimPrefix(r.URL.Path, "/admin/"); clean != "" && path.Ext(clean) != "" && path.Ext(clean) != "/" {
			stripped.ServeHTTP(w, r)
			return
		}
		if data, err := fs.ReadFile(subFS, "index.html"); err == nil {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write(data)
		} else {
			http.Error(w, "admin UI not built (run: cd web/admin && npm run build)", http.StatusNotFound)
		}
	})
	return mux
}
func CheckBindSafety(bindAddr, token string, requireToken bool) error {
	if isLoopback(bindAddr) {
		return nil
	}
	if !requireToken {
		return fmt.Errorf("huan: admin auth is off (admin.requireToken: false is the default) and disabled auth is loopback-only;\na non-loopback bind (%s) requires admin.requireToken: true and a token — or bind to 127.0.0.1 / localhost", bindAddr)
	}
	if token == "" {
		return fmt.Errorf("huan: admin panel requires %s env when binding to non-loopback address (%s);\nset %s to a random string, e.g. `export %s=$(openssl rand -hex 32)`,\nor bind to 127.0.0.1 / localhost", AdminTokenEnvVar, bindAddr, AdminTokenEnvVar, AdminTokenEnvVar)
	}
	return nil
}
func isLoopback(bindAddr string) bool {
	s := strings.TrimSpace(bindAddr)
	ip := net.ParseIP(s)
	return s == "localhost" || (ip != nil && ip.IsLoopback())
}
func GenerateToken() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate token: %w", err)
	}
	return hex.EncodeToString(b), nil
}
func ResolveToken() (string, bool) { env := os.Getenv(AdminTokenEnvVar); return env, env != "" }
func ResolveOrGenerateToken(bind string, requireToken, printNotice bool) (string, bool, error) {
	token, fromEnv := ResolveToken()
	if err := CheckBindSafety(bind, token, requireToken); err != nil {
		return "", false, err
	}
	if !requireToken {
		if printNotice {
			PrintAuthDisabledNotice()
		}
		return token, fromEnv, nil
	}
	if !fromEnv {
		var err error
		if token, err = GenerateToken(); err != nil {
			return "", false, fmt.Errorf("generate admin token: %w", err)
		}
		if printNotice {
			MustPrintAutoGeneratedToken(token, true)
		}
	}
	return token, fromEnv, nil
}
func TokenMiddleware(next http.Handler, token string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		provided := extractToken(r)
		if provided == "" || subtle.ConstantTimeCompare([]byte(provided), []byte(token)) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="huan-admin"`)
			msg := "invalid admin token"
			if provided == "" {
				msg = "missing admin token"
			}
			writeJSON(w, http.StatusUnauthorized, APIError{msg})
			return
		}
		next.ServeHTTP(w, r)
	})
}
func extractToken(r *http.Request) string {
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); auth != "" {
		if len(auth) >= 7 && strings.EqualFold(auth[:7], "Bearer ") {
			return strings.TrimSpace(auth[7:])
		}
		return auth
	}
	return strings.TrimSpace(r.Header.Get("X-Huan-Admin-Token"))
}
func PrintAuthDisabledNotice() {
	fmt.Fprintln(os.Stderr, "huan: admin auth disabled (admin.requireToken: false) — loopback only")
}
func MustPrintAutoGeneratedToken(token string, autoGenerated bool) {
	if autoGenerated {
		fmt.Fprintf(os.Stderr, "\nhuan: admin panel token (save this; will not be shown again):\n    %s\n\nTo make this deterministic across restarts, set %s env.\n\n", token, AdminTokenEnvVar)
	}
}

func NewAuditLogger(memoryDir string) *AuditLogger { return &AuditLogger{memoryDir: memoryDir} }
func (a *AuditLogger) Log(rec AuditRecord) error {
	if a == nil || a.memoryDir == "" {
		return nil
	}
	if rec.OccurredAt.IsZero() {
		rec.OccurredAt = time.Now()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := os.MkdirAll(a.memoryDir, 0o755); err != nil {
		return fmt.Errorf("audit: create memory dir: %w", err)
	}
	shaLine := ""
	switch {
	case rec.BeforeSHA == "" && rec.AfterSHA == "":
	case rec.BeforeSHA == "":
		shaLine = fmt.Sprintf("- **sha256**: _new_ → `%s`\n", rec.AfterSHA)
	case rec.AfterSHA == "":
		shaLine = fmt.Sprintf("- **sha256**: `%s` → _deleted_\n", rec.BeforeSHA)
	case rec.BeforeSHA == rec.AfterSHA:
		shaLine = fmt.Sprintf("- **sha256**: `%s` (unchanged)\n", rec.AfterSHA)
	default:
		shaLine = fmt.Sprintf("- **sha256**: `%s` → `%s`\n", rec.BeforeSHA, rec.AfterSHA)
	}
	f, err := os.OpenFile(filepath.Join(a.memoryDir, rec.OccurredAt.Format("2006-01-02")+".md"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("audit: open daily note: %w", err)
	}
	defer f.Close()
	_, err = fmt.Fprintf(f, "\n### admin audit (%s)\n\n- **action**: `%s`\n- **path**: `%s`\n%s\n", rec.OccurredAt.Format("15:04:05"), rec.Action, rec.Path, shaLine)
	return err
}
func ComputeSHA256(filePath string) (string, error) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

func newAPIHandler(cfg apiHandlerConfig) *apiHandler { return &apiHandler{cfg} }
func safeSHA(filePath string) string                 { sha, _ := ComputeSHA256(filePath); return sha }
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
func must(err error, code int, msg string) {
	if err != nil {
		if msg == "" {
			msg = err.Error()
		}
		panic(httpError{code, msg})
	}
}
func check(ok bool, code int, msg string) {
	if !ok {
		panic(httpError{code, msg})
	}
}
func mustDecode[T any](r *http.Request) T {
	var v T
	if err := json.NewDecoder(r.Body).Decode(&v); err != nil {
		panic(httpError{http.StatusBadRequest, "invalid JSON: " + err.Error()})
	}
	return v
}
func (h *apiHandler) run(w http.ResponseWriter, fn func() (int, any)) {
	defer func() {
		if rec := recover(); rec != nil {
			if he, ok := rec.(httpError); ok {
				writeJSON(w, he.status, APIError{he.msg})
				return
			}
			panic(rec)
		}
	}()
	if status, body := fn(); status != 0 {
		writeJSON(w, status, body)
	}
}
func (h *apiHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.run(w, func() (int, any) { return h.dispatch(w, r) })
}
func (h *apiHandler) handleMediaDelete(w http.ResponseWriter, r *http.Request, relPath string) {
	h.run(w, func() (int, any) { return h.deleteMedia(relPath) })
}
func (h *apiHandler) auditLog(rec AuditRecord) {
	if h.audit != nil {
		if err := h.audit.Log(rec); err != nil {
			fmt.Fprintf(os.Stderr, "huan: admin audit log failed: %v\n", err)
		}
	}
}

func (h *apiHandler) dispatch(w http.ResponseWriter, r *http.Request) (int, any) {
	p := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/admin/api"), "/")
	switch r.Method + " " + p {
	case "GET status":
		return h.getStatus()
	case "GET content":
		sections, all, err := h.listContentFiles()
		must(err, http.StatusInternalServerError, "")
		return http.StatusOK, ContentListResponse{sections, buildTree(all), len(all)}
	case "POST content":
		req := mustDecode[CreateContentRequest](r)
		check(req.Title != "" && req.Filename != "", http.StatusBadRequest, "title and filename are required")
		rel := req.Filename
		if !strings.HasSuffix(rel, ".md") {
			rel += ".md"
		}
		if req.Section != "" && req.Section != "_root" {
			rel = filepath.Join(req.Section, rel)
		}
		full, err := confineToRoot(h.contentDir, rel, false)
		must(err, http.StatusInternalServerError, "path traversal denied")
		_, statErr := os.Stat(full)
		check(statErr != nil, http.StatusInternalServerError, "file already exists: "+full)
		must(os.MkdirAll(filepath.Dir(full), 0o755), http.StatusInternalServerError, "")
		must(writeMarkdown(full, map[string]any{"title": req.Title, "date": time.Now().Format(time.RFC3339), "draft": req.Draft}, ""), http.StatusInternalServerError, "")
		detail, err := h.readContentFile(relFromRoot(h.contentDir, full))
		must(err, http.StatusInternalServerError, "")
		h.auditLog(AuditRecord{Action: ActionContentCreate, Path: detail.RelPath, AfterSHA: safeSHA(full)})
		return http.StatusCreated, detail
	case "POST build":
		check(h.rebuild != nil, http.StatusServiceUnavailable, "rebuild not available")
		go h.rebuild()
		return http.StatusAccepted, map[string]string{"status": "rebuild triggered"}
	case "GET media":
		files, groups, err := h.listMedia()
		must(err, http.StatusInternalServerError, "")
		return http.StatusOK, map[string]any{"files": files, "groups": groups, "total": len(files)}
	case "POST media":
		return h.uploadMedia(r)
	case "GET settings":
		s, err := readSettings(h.sourceDir)
		must(err, http.StatusInternalServerError, "")
		return http.StatusOK, s
	case "PUT settings":
		s := mustDecode[SiteSettings](r)
		return h.saveSettings(ActionSettingsUpdate, http.StatusInternalServerError, func() error { return updateSettings(h.sourceDir, &s) })
	case "GET settings/yaml":
		data, err := os.ReadFile(filepath.Join(h.sourceDir, "huan.yaml"))
		must(err, http.StatusInternalServerError, "")
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write(data)
		return 0, nil
	case "PUT settings/yaml":
		body := mustDecode[struct {
			Content string `json:"content"`
		}](r)
		return h.saveSettings(ActionSettingsYAML, http.StatusBadRequest, func() error {
			var checkMap map[string]any
			if err := yaml.Unmarshal([]byte(body.Content), &checkMap); err != nil {
				return fmt.Errorf("invalid YAML: %w", err)
			}
			return writeFileAtomic(filepath.Join(h.sourceDir, "huan.yaml"), []byte(body.Content), 0o644)
		})
	case "GET plugins":
		check(h.pluginManager != nil, http.StatusServiceUnavailable, "plugin manager unavailable")
		plugins := h.pluginManager.List()
		return http.StatusOK, map[string]any{"plugins": plugins, "total": len(plugins)}
	case "POST plugins/load", "POST plugins/unload", "POST plugins/reload":
		return h.managePlugin(r, strings.TrimPrefix(p, "plugins/"))
	case "GET theme":
		if h.themeManager == nil {
			return http.StatusOK, ThemeListResponse{Themes: []ThemeInfo{}}
		}
		avail, active := h.themeManager.ListAvailable(), h.themeManager.ActiveName()
		themes := make([]ThemeInfo, 0, len(avail))
		for _, tp := range avail {
			info := theme.DecodeInfo(tp.Info())
			themes = append(themes, ThemeInfo{info.Name, info.Version, info.Author, info.Description, info.Name == active, len(tp.Templates()), len(tp.FuncMap())})
		}
		return http.StatusOK, ThemeListResponse{themes, active}
	case "POST theme/activate", "POST theme/deactivate":
		check(h.themeManager != nil, http.StatusServiceUnavailable, "theme manager unavailable")
		if p == "theme/deactivate" {
			h.themeManager.Deactivate()
			return http.StatusOK, map[string]string{"status": "ok"}
		}
		req := mustDecode[struct {
			Name string `json:"name"`
		}](r)
		must(h.themeManager.Activate(req.Name), http.StatusBadRequest, "")
		return http.StatusOK, map[string]string{"status": "ok", "theme": req.Name}
	}
	if rest, ok := strings.CutPrefix(p, "content/"); ok {
		return h.dispatchContent(r, rest)
	}
	if rest, ok := strings.CutPrefix(p, "media/"); ok && r.Method == http.MethodDelete {
		return h.deleteMedia(rest)
	}
	panic(httpError{http.StatusNotFound, "not found"})
}

func (h *apiHandler) dispatchContent(r *http.Request, rest string) (int, any) {
	if r.Method == http.MethodGet {
		if base, ok := strings.CutSuffix(rest, "/languages"); ok {
			base = strings.TrimPrefix(base, "/")
			sibs, err := h.contentSiblings(base)
			must(err, http.StatusInternalServerError, "")
			return http.StatusOK, SiblingResponse{detectLanguage(base), sibs}
		}
		detail, err := h.readContentFile(rest)
		must(err, http.StatusNotFound, "")
		return http.StatusOK, detail
	}
	check(r.Method == http.MethodPut || r.Method == http.MethodDelete, http.StatusNotFound, "not found")
	var req UpdateContentRequest
	if r.Method == http.MethodPut {
		req = mustDecode[UpdateContentRequest](r)
	}
	full, err := confineToRoot(h.contentDir, rest, false)
	must(err, http.StatusForbidden, "path traversal denied")
	before := safeSHA(full)
	if r.Method == http.MethodPut {
		_, err := os.Stat(full)
		must(err, http.StatusInternalServerError, "")
		must(writeMarkdown(full, req.Frontmatter, req.RawContent), http.StatusInternalServerError, "")
		detail, err := h.readContentFile(rest)
		must(err, http.StatusInternalServerError, "")
		h.auditLog(AuditRecord{Action: ActionContentUpdate, Path: rest, BeforeSHA: before, AfterSHA: safeSHA(full)})
		return http.StatusOK, detail
	}
	if err := os.Remove(full); err != nil {
		if os.IsNotExist(err) {
			if variants := h.matchingSiblings(rest, filepath.Ext(rest), true); len(variants) > 0 {
				panic(httpError{http.StatusInternalServerError, fmt.Sprintf("no such file: %s (language variants exist: %s) — delete via the real filename", rest, strings.Join(variants, ", "))})
			}
		}
		must(err, http.StatusInternalServerError, "")
	}
	h.auditLog(AuditRecord{Action: ActionContentDelete, Path: rest, BeforeSHA: before})
	return http.StatusOK, map[string]string{"status": "deleted"}
}

func (h *apiHandler) getStatus() (int, any) {
	sections, all, err := h.listContentFiles()
	must(err, http.StatusInternalServerError, "")
	drafts, langSet, breakdown := 0, map[string]bool{}, make(map[string]int, len(sections))
	for sec, items := range sections {
		breakdown[sec] = len(items)
		for _, item := range items {
			if item.Draft {
				drafts++
			}
			if item.Language != "" {
				langSet[item.Language] = true
			}
		}
	}
	langs := make([]string, 0, len(langSet))
	for l := range langSet {
		langs = append(langs, l)
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].Date == all[j].Date {
			return all[i].RelPath > all[j].RelPath
		}
		return all[i].Date != "" && (all[j].Date == "" || all[i].Date > all[j].Date)
	})
	mediaCount, title := 0, h.siteTitle
	if h.staticDir != "" {
		if files, _, err := h.listMedia(); err == nil {
			mediaCount = len(files)
		}
	}
	if s, err := readSettings(h.sourceDir); err == nil && s.Title != "" {
		title = s.Title
	}
	return http.StatusOK, StatusResponse{
		title, h.baseURL, h.serveURL, version.String(), len(all), len(all) - drafts, drafts,
		len(sections), langs, mediaCount, breakdown, append([]ContentItem(nil), all[:min(5, len(all))]...),
	}
}

func (h *apiHandler) saveSettings(action AuditAction, errCode int, writeFn func() error) (int, any) {
	yamlPath := filepath.Join(h.sourceDir, "huan.yaml")
	before := safeSHA(yamlPath)
	must(writeFn(), errCode, "")
	h.auditLog(AuditRecord{Action: action, Path: "huan.yaml", BeforeSHA: before, AfterSHA: safeSHA(yamlPath)})
	if h.rebuild != nil {
		go h.rebuild()
	}
	return http.StatusOK, map[string]string{"status": "saved"}
}

func (h *apiHandler) managePlugin(r *http.Request, op string) (int, any) {
	check(h.pluginManager != nil, http.StatusServiceUnavailable, "plugin manager unavailable")
	req := mustDecode[PluginManageRequest](r)
	var resp PluginManageResponse
	var err error
	switch op {
	case "load":
		check(req.Path != "", http.StatusBadRequest, "path is required")
		if p, e := h.pluginManager.Load(req.Path, nil); e != nil {
			err = e
		} else {
			h.auditLog(AuditRecord{Action: ActionPluginLoad, Path: req.Path})
			resp = PluginManageResponse{"loaded", &plugin.PluginInfo{Name: p.Name(), Source: "loaded", Status: "active"}}
		}
	case "unload":
		check(req.Name != "", http.StatusBadRequest, "name is required")
		if err = h.pluginManager.Unload(req.Name); err == nil {
			h.auditLog(AuditRecord{Action: ActionPluginUnload, Path: req.Name})
			resp.Status = "unloaded"
		}
	case "reload":
		check(req.Name != "" && req.Path != "", http.StatusBadRequest, "name and path are required")
		if err = h.pluginManager.Reload(req.Name, req.Path, nil); err == nil {
			h.auditLog(AuditRecord{Action: ActionPluginReload, Path: req.Name})
			resp.Status = "reloaded"
		}
	}
	if err != nil {
		for target, code := range pluginErrCodes {
			if errors.Is(err, target) {
				must(err, code, "")
			}
		}
		must(err, http.StatusInternalServerError, "")
	}
	return http.StatusOK, resp
}

func readSettings(sourceDir string) (*SiteSettings, error) {
	data, err := os.ReadFile(filepath.Join(sourceDir, "huan.yaml"))
	if err != nil {
		return nil, fmt.Errorf("read huan.yaml: %w", err)
	}
	var s SiteSettings
	if err := yaml.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("parse site settings: %w", err)
	}
	return &s, nil
}
func updateSettings(sourceDir string, s *SiteSettings) error {
	p := filepath.Join(sourceDir, "huan.yaml")
	data, err := os.ReadFile(p)
	if err != nil {
		return fmt.Errorf("read huan.yaml: %w", err)
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return fmt.Errorf("parse yaml node tree: %w", err)
	}
	if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		doc = yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode}}}
	}
	root := doc.Content[0]
	for k, v := range map[string]any{"title": s.Title, "enableEmoji": s.EnableEmoji, "minify": s.Minify, "paginate": s.Paginate, "summaryLength": s.SummaryLen} {
		setScalarField(root, v, k)
	}
	for k, v := range map[string]any{
		"subTitle": s.Params.SubTitle, "footerSlogan": s.Params.FooterSlogan, "description": s.Params.Description,
		"copyrights": s.Params.Copyrights, "googleAnalytics": s.Params.GoogleAnalytics, "cdnURL": s.Params.CDNURL,
		"enableMathJax": s.Params.EnableMathJax, "enableSummary": s.Params.EnableSummary,
	} {
		setScalarField(root, v, "params", k)
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return fmt.Errorf("encode yaml: %w", err)
	}
	_ = enc.Close()
	return writeFileAtomic(p, buf.Bytes(), 0o644)
}
func setScalarField(node *yaml.Node, val any, keys ...string) {
	for idx, key := range keys {
		var next *yaml.Node
		for i := 0; i < len(node.Content)-1; i += 2 {
			if node.Content[i].Value == key {
				next = node.Content[i+1]
				break
			}
		}
		if next == nil {
			next = &yaml.Node{Kind: yaml.ScalarNode}
			if idx < len(keys)-1 {
				next = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			}
			node.Content = append(node.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, next)
		} else if idx < len(keys)-1 && next.Kind != yaml.MappingNode {
			next.Kind, next.Tag, next.Value, next.Content = yaml.MappingNode, "!!map", "", nil
		}
		node = next
	}
	node.Kind, node.Tag, node.Value = yaml.ScalarNode, yamlScalarTags[fmt.Sprintf("%T", val)], fmt.Sprint(val)
}
func writeFileAtomic(p string, data []byte, perm os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(p), ".huan-admin-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err = tmp.Write(data); err == nil {
		err = tmp.Chmod(perm)
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(name, p)
	}
	if err != nil {
		_ = os.Remove(name)
	}
	return err
}

func (h *apiHandler) listMedia() ([]mediaItem, map[string][]mediaItem, error) {
	groups := make(map[string][]mediaItem)
	var all []mediaItem
	err := filepath.WalkDir(h.staticDir, func(fpath string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if ext := strings.ToLower(filepath.Ext(fpath)); mediaExts[ext] {
			if info, err := d.Info(); err == nil {
				rel, _ := filepath.Rel(h.staticDir, fpath)
				item, dir := mediaItem{d.Name(), rel, info.Size(), ext}, filepath.Dir(rel)
				if dir == "." {
					dir = "/"
				}
				groups[dir], all = append(groups[dir], item), append(all, item)
			}
		}
		return nil
	})
	return all, groups, err
}
func (h *apiHandler) uploadMedia(r *http.Request) (int, any) {
	must(r.ParseMultipartForm(50<<20), http.StatusBadRequest, "")
	file, header, err := r.FormFile("file")
	must(err, http.StatusBadRequest, "")
	defer file.Close()
	dir, ext := coalesce(r.FormValue("dir"), "."), strings.ToLower(filepath.Ext(header.Filename))
	check(mediaExts[ext], http.StatusBadRequest, "unsupported file type: "+ext)
	targetDir, err := confineToRoot(h.staticDir, dir, true)
	must(err, http.StatusForbidden, "path traversal denied")
	base := filepath.Base(header.Filename)
	check(base != "." && base != ".." && base == header.Filename && !strings.ContainsAny(base, `/\`), http.StatusForbidden, "invalid filename")
	targetPath, err := confineToRoot(h.staticDir, filepath.Join(dir, base), false)
	must(err, http.StatusForbidden, "path traversal denied")
	must(os.MkdirAll(targetDir, 0o755), http.StatusInternalServerError, "")
	dst, err := os.Create(targetPath)
	must(err, http.StatusInternalServerError, "")
	defer dst.Close()
	written, err := io.Copy(dst, file)
	if err != nil {
		_ = os.Remove(targetPath)
		must(err, http.StatusInternalServerError, "")
	}
	return http.StatusCreated, mediaItem{header.Filename, relFromRoot(h.staticDir, targetPath), written, ext}
}
func (h *apiHandler) deleteMedia(relPath string) (int, any) {
	fullPath, err := confineToRoot(h.staticDir, relPath, false)
	must(err, http.StatusForbidden, "path traversal denied")
	must(os.Remove(fullPath), http.StatusInternalServerError, "")
	return http.StatusOK, map[string]string{"status": "deleted"}
}

func escapesRoot(absRoot, target string) bool {
	r, err := filepath.Rel(absRoot, target)
	return err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator))
}
func resolvedRoot(root string) (string, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(absRoot); err == nil {
		return resolved, nil
	}
	return absRoot, nil
}
func relFromRoot(root, target string) string {
	if r, err := resolvedRoot(root); err == nil {
		if rel, err := filepath.Rel(r, target); err == nil {
			return rel
		}
	}
	rel, _ := filepath.Rel(root, target)
	return rel
}
func verifyPathChain(absRoot, cand string, depth int) error {
	if depth > 16 {
		return fmt.Errorf("symlink loop or excessive depth")
	}
	for cur := cand; ; cur = filepath.Dir(cur) {
		if resolved, rerr := filepath.EvalSymlinks(cur); rerr == nil {
			if escapesRoot(absRoot, resolved) {
				return fmt.Errorf("symlink escapes root")
			}
		} else if info, lerr := os.Lstat(cur); lerr == nil && info.Mode()&os.ModeSymlink != 0 {
			target, readErr := os.Readlink(cur)
			if readErr != nil {
				return fmt.Errorf("unreadable symlink")
			}
			if !filepath.IsAbs(target) {
				target = filepath.Join(filepath.Dir(cur), target)
			}
			cleanTarget := filepath.Clean(target)
			if escapesRoot(absRoot, cleanTarget) {
				return fmt.Errorf("dangling symlink escapes root")
			}
			if err := verifyPathChain(absRoot, cleanTarget, depth+1); err != nil {
				return err
			}
		}
		if parent := filepath.Dir(cur); cur == absRoot || parent == cur || escapesRoot(absRoot, parent) {
			break
		}
	}
	return nil
}

func confineToRoot(root, rel string, allowRoot bool) (string, error) {
	absRoot, err := resolvedRoot(root)
	if err != nil {
		return "", err
	}
	cand := filepath.Join(absRoot, filepath.Clean(rel))
	if filepath.IsAbs(rel) || escapesRoot(absRoot, cand) {
		return "", fmt.Errorf("path escapes root")
	}
	if r, _ := filepath.Rel(absRoot, cand); !allowRoot && (r == "." || r == "") {
		return "", fmt.Errorf("root path not allowed")
	}
	if err := verifyPathChain(absRoot, cand, 0); err != nil {
		return "", err
	}
	return cand, nil
}

func pageToItem(p *content.Page, relPath string) ContentItem {
	lang := coalesce(p.Language, detectLanguage(relPath))
	return ContentItem{
		p.Title, relPath, realFilePath(relPath, lang), coalesce(p.Section, detectSection(relPath)),
		coalesce(p.Kind, detectKind(relPath)), p.Draft, p.Hidden, p.Date, p.Tags, p.Description, p.Slug, lang, p.URL,
	}
}
func (h *apiHandler) listContentFiles() (map[string][]ContentItem, []ContentItem, error) {
	pages, err := content.LoadDir(h.contentDir)
	if err != nil {
		return nil, nil, fmt.Errorf("load content: %w", err)
	}
	sections, all := make(map[string][]ContentItem), make([]ContentItem, 0, len(pages))
	for _, p := range pages {
		if p.RelPath != "" {
			item := pageToItem(p, p.RelPath)
			sec := coalesce(item.Section, "_root")
			sections[sec], all = append(sections[sec], item), append(all, item)
		}
	}
	return sections, all, nil
}
func (h *apiHandler) readContentFile(relPath string) (*ContentDetail, error) {
	fullPath, err := confineToRoot(h.contentDir, relPath, false)
	if err != nil {
		return nil, fmt.Errorf("path traversal denied: %w", err)
	}
	data, err := os.ReadFile(fullPath)
	if err != nil {
		return nil, fmt.Errorf("read file: %w", err)
	}
	fm, body, err := content.ParseFrontmatter(data)
	if err != nil {
		return nil, fmt.Errorf("parse frontmatter: %w", err)
	}
	var p content.Page
	if b, err := yaml.Marshal(fm); err != nil {
		return nil, fmt.Errorf("build page: %w", err)
	} else if err := yaml.Unmarshal(b, &p); err != nil {
		return nil, fmt.Errorf("build page: %w", err)
	}
	p.Language, p.Section, p.Kind = detectLanguage(relPath), detectSection(relPath), detectKind(relPath)
	return &ContentDetail{pageToItem(&p, relPath), body, fm}, nil
}
func writeMarkdown(fullPath string, fm map[string]any, body string) error {
	fmBytes, err := yaml.Marshal(fm)
	if err != nil {
		return fmt.Errorf("marshal frontmatter: %w", err)
	}
	if body != "" && !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	return writeFileAtomic(fullPath, []byte("---\n"+string(fmBytes)+"---\n"+body), 0o644)
}
func (h *apiHandler) matchingSiblings(relPath, ext string, forBase bool) []string {
	dir, baseName := filepath.Dir(relPath), filepath.Base(relPath)
	stem := strings.TrimSuffix(baseName, ext)
	if !forBase {
		stem, _, _ = strings.Cut(stem, ".")
	}
	dirPath, err := confineToRoot(h.contentDir, dir, true)
	if err != nil {
		return nil
	}
	entries, _ := os.ReadDir(dirPath)
	var out []string
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ext) || (!forBase && name == baseName) {
			continue
		}
		n := strings.TrimSuffix(name, ext)
		if forBase {
			if i := strings.LastIndex(n, "."); i > 0 && n[:i] == stem {
				out = append(out, filepath.Join(dir, name))
			}
		} else if p, _, ok := strings.Cut(n, "."); ok && p == stem {
			out = append(out, filepath.Join(dir, name))
		}
	}
	return out
}
func (h *apiHandler) contentSiblings(relPath string) ([]LanguageInfo, error) {
	if _, err := confineToRoot(h.contentDir, relPath, false); err != nil {
		return nil, fmt.Errorf("path traversal denied: %w", err)
	}
	if !strings.Contains(strings.TrimSuffix(filepath.Base(relPath), filepath.Ext(relPath)), ".") {
		return nil, nil
	}
	if _, err := os.ReadDir(filepath.Join(h.contentDir, filepath.Dir(relPath))); err != nil {
		return nil, fmt.Errorf("read dir: %w", err)
	}
	result := []LanguageInfo{}
	for _, sibPath := range h.matchingSiblings(relPath, ".md", false) {
		if d, err := h.readContentFile(sibPath); err == nil {
			result = append(result, LanguageInfo{d.Language, sibPath, d.Title, d.Draft})
		}
	}
	return result, nil
}
func buildTree(items []ContentItem) []*TreeNode {
	nodes, topLevel := map[string]*TreeNode{}, []*TreeNode{}
	for _, item := range items {
		for dir := filepath.Dir(item.RelPath); dir != "." && dir != "/"; dir = filepath.Dir(dir) {
			if nodes[dir] == nil {
				nodes[dir] = &TreeNode{filepath.Base(dir), dir, "folder", 0, []*TreeNode{}}
			}
			nodes[dir].Count++
		}
	}
	for p, n := range nodes {
		if parent := filepath.Dir(p); parent != "." && nodes[parent] != nil {
			nodes[parent].Children = append(nodes[parent].Children, n)
		} else {
			topLevel = append(topLevel, n)
		}
	}
	var sortNodes func([]*TreeNode)
	sortNodes = func(ns []*TreeNode) {
		sort.Slice(ns, func(i, j int) bool { return ns[i].Name < ns[j].Name })
		for _, n := range ns {
			sortNodes(n.Children)
		}
	}
	sortNodes(topLevel)
	return topLevel
}
func coalesce(s ...string) string {
	for _, v := range s {
		if v != "" {
			return v
		}
	}
	return ""
}
func detectSection(relPath string) string {
	if s, _, ok := strings.Cut(relPath, string(filepath.Separator)); ok {
		return s
	}
	return "_root"
}
func detectKind(relPath string) string {
	if filepath.Base(relPath) == "_index.md" {
		return "section"
	}
	return "page"
}
func detectLanguage(relPath string) string {
	name := strings.TrimSuffix(filepath.Base(relPath), filepath.Ext(relPath))
	if i := strings.LastIndex(name, "."); i >= 0 {
		return name[i+1:]
	}
	return ""
}
func realFilePath(relPath, lang string) string {
	if lang == "" {
		return relPath
	}
	ext := filepath.Ext(relPath)
	trimmed := relPath[:len(relPath)-len(ext)]
	if strings.HasSuffix(trimmed, "."+lang) {
		return relPath
	}
	return trimmed + "." + lang + ext
}
