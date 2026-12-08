package admin

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/iannil/huan/internal/plugin"
	"github.com/iannil/huan/internal/theme"
	"github.com/iannil/huan/internal/version"
	"gopkg.in/yaml.v3"
)

type apiHandlerConfig struct {
	contentDir, staticDir, sourceDir string
	siteTitle, baseURL, serveURL     string
	rebuild                          func()
	audit                            *AuditLogger
	pluginManager                    *plugin.LifecycleManager
	themeManager                     *theme.Manager
}

type apiHandler struct{ apiHandlerConfig }

type httpError struct {
	status int
	msg    string
}

func (e httpError) Error() string                    { return e.msg }
func errStatus(code int, msg string) error           { return httpError{code, msg} }
func newAPIHandler(cfg apiHandlerConfig) *apiHandler { return &apiHandler{cfg} }

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func decodeJSON(r *http.Request, dst any) error {
	if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
		return errStatus(http.StatusBadRequest, "invalid JSON: "+err.Error())
	}
	return nil
}

func (h *apiHandler) writeOutcome(w http.ResponseWriter, status int, body any, err error) {
	if err != nil {
		var he httpError
		if errors.As(err, &he) {
			writeJSON(w, he.status, APIError{Error: he.msg})
			return
		}
		writeJSON(w, http.StatusInternalServerError, APIError{Error: err.Error()})
		return
	}
	if status != 0 {
		writeJSON(w, status, body)
	}
}

func (h *apiHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	status, body, err := h.dispatch(w, r)
	h.writeOutcome(w, status, body, err)
}

func (h *apiHandler) dispatch(w http.ResponseWriter, r *http.Request) (int, any, error) {
	p := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/admin/api"), "/")
	switch r.Method + " " + p {
	case "GET status":
		return h.getStatus()
	case "GET content":
		sections, all, err := h.listContentFiles()
		return http.StatusOK, ContentListResponse{Sections: sections, Tree: buildTree(all), Total: len(all)}, err
	case "POST content":
		return h.handleCreateContent(r)
	case "POST build":
		if h.rebuild == nil {
			return 0, nil, errStatus(http.StatusServiceUnavailable, "rebuild not available")
		}
		go h.rebuild()
		return http.StatusAccepted, map[string]string{"status": "rebuild triggered"}, nil
	case "GET media":
		resp, err := h.listMedia()
		return http.StatusOK, resp, err
	case "POST media":
		return h.uploadMedia(r)
	case "GET settings":
		s, err := readSettings(h.sourceDir)
		return http.StatusOK, s, err
	case "PUT settings":
		var s SiteSettings
		if err := decodeJSON(r, &s); err != nil {
			return 0, nil, err
		}
		return h.saveSettings(ActionSettingsUpdate, http.StatusInternalServerError, func() error { return updateSettings(h.sourceDir, &s) })
	case "GET settings/yaml":
		data, err := os.ReadFile(filepath.Join(h.sourceDir, "huan.yaml"))
		if err != nil {
			return 0, nil, fmt.Errorf("read huan.yaml: %w", err)
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Write(data)
		return 0, nil, nil
	case "PUT settings/yaml":
		var body struct {
			Content string `json:"content"`
		}
		if err := decodeJSON(r, &body); err != nil {
			return 0, nil, err
		}
		return h.saveSettings(ActionSettingsYAML, http.StatusBadRequest, func() error {
			var check map[string]any
			if err := yaml.Unmarshal([]byte(body.Content), &check); err != nil {
				return fmt.Errorf("invalid YAML: %w", err)
			}
			return os.WriteFile(filepath.Join(h.sourceDir, "huan.yaml"), []byte(body.Content), 0o644)
		})
	case "GET plugins":
		if h.pluginManager == nil {
			return 0, nil, errStatus(http.StatusServiceUnavailable, "plugin manager unavailable")
		}
		plugins := h.pluginManager.List()
		return http.StatusOK, map[string]any{"plugins": plugins, "total": len(plugins)}, nil
	case "POST plugins/load", "POST plugins/unload", "POST plugins/reload":
		return h.managePlugin(r, strings.TrimPrefix(p, "plugins/"))
	case "GET theme":
		return h.listThemes()
	case "POST theme/activate":
		if h.themeManager == nil {
			return 0, nil, errStatus(http.StatusServiceUnavailable, "theme manager unavailable")
		}
		var req struct {
			Name string `json:"name"`
		}
		if err := decodeJSON(r, &req); err != nil {
			return 0, nil, err
		}
		if err := h.themeManager.Activate(req.Name); err != nil {
			return 0, nil, errStatus(http.StatusBadRequest, err.Error())
		}
		return http.StatusOK, map[string]string{"status": "ok", "theme": req.Name}, nil
	case "POST theme/deactivate":
		if h.themeManager == nil {
			return 0, nil, errStatus(http.StatusServiceUnavailable, "theme manager unavailable")
		}
		h.themeManager.Deactivate()
		return http.StatusOK, map[string]string{"status": "ok"}, nil
	}
	if rest, ok := strings.CutPrefix(p, "content/"); ok {
		return h.dispatchContent(r, rest)
	}
	if rest, ok := strings.CutPrefix(p, "media/"); ok && r.Method == http.MethodDelete {
		return h.deleteMedia(rest)
	}
	return 0, nil, errStatus(http.StatusNotFound, "not found")
}

func (h *apiHandler) handleCreateContent(r *http.Request) (int, any, error) {
	var req CreateContentRequest
	if err := decodeJSON(r, &req); err != nil {
		return 0, nil, err
	}
	if req.Title == "" || req.Filename == "" {
		return 0, nil, errStatus(http.StatusBadRequest, "title and filename are required")
	}
	detail, err := h.createContentFile(req)
	if err != nil {
		return 0, nil, err
	}
	h.auditLog(AuditRecord{Action: ActionContentCreate, Path: detail.RelPath, AfterSHA: safeSHA(filepath.Join(h.contentDir, detail.RelPath))})
	return http.StatusCreated, detail, nil
}

func (h *apiHandler) dispatchContent(r *http.Request, rest string) (int, any, error) {
	switch r.Method {
	case http.MethodGet:
		if base, isLang := strings.CutSuffix(rest, "/languages"); isLang {
			base = strings.TrimPrefix(base, "/")
			sibs, err := h.contentSiblings(base)
			return http.StatusOK, SiblingResponse{Current: detectLanguage(base), Siblings: sibs}, err
		}
		detail, err := h.readContentFile(rest)
		if err != nil {
			return 0, nil, errStatus(http.StatusNotFound, err.Error())
		}
		return http.StatusOK, detail, nil
	case http.MethodPut:
		var req UpdateContentRequest
		if err := decodeJSON(r, &req); err != nil {
			return 0, nil, err
		}
		full := filepath.Join(h.contentDir, rest)
		before := safeSHA(full)
		detail, err := h.updateContentFile(rest, req)
		if err != nil {
			return 0, nil, err
		}
		h.auditLog(AuditRecord{Action: ActionContentUpdate, Path: rest, BeforeSHA: before, AfterSHA: safeSHA(full)})
		return http.StatusOK, detail, nil
	case http.MethodDelete:
		before := safeSHA(filepath.Join(h.contentDir, rest))
		if err := h.removeContentFile(rest); err != nil {
			return 0, nil, err
		}
		h.auditLog(AuditRecord{Action: ActionContentDelete, Path: rest, BeforeSHA: before})
		return http.StatusOK, map[string]string{"status": "deleted"}, nil
	}
	return 0, nil, errStatus(http.StatusNotFound, "not found")
}

func (h *apiHandler) getStatus() (int, any, error) {
	sections, all, err := h.listContentFiles()
	if err != nil {
		return 0, nil, err
	}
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
		if all[i].Date == "" || all[j].Date == "" {
			return all[i].Date != ""
		}
		return all[i].Date > all[j].Date
	})
	mediaCount, title := 0, h.siteTitle
	if h.staticDir != "" {
		if m, err := h.listMedia(); err == nil {
			mediaCount = m.Total
		}
	}
	if s, err := readSettings(h.sourceDir); err == nil && s.Title != "" {
		title = s.Title
	}
	return http.StatusOK, StatusResponse{
		Title: title, BaseURL: h.baseURL, ServeURL: h.serveURL, Version: version.String(),
		Total: len(all), Published: len(all) - drafts, Drafts: drafts,
		Sections: len(sections), Languages: langs, MediaCount: mediaCount,
		SectionBreakdown: breakdown, RecentContent: append([]ContentItem(nil), all[:min(5, len(all))]...),
	}, nil
}

func (h *apiHandler) saveSettings(action AuditAction, errCode int, writeFn func() error) (int, any, error) {
	yamlPath := filepath.Join(h.sourceDir, "huan.yaml")
	before := safeSHA(yamlPath)
	if err := writeFn(); err != nil {
		return 0, nil, errStatus(errCode, err.Error())
	}
	h.auditLog(AuditRecord{Action: action, Path: "huan.yaml", BeforeSHA: before, AfterSHA: safeSHA(yamlPath)})
	if h.rebuild != nil {
		go h.rebuild()
	}
	return http.StatusOK, map[string]string{"status": "saved"}, nil
}

var pluginErrCodes = map[error]int{
	plugin.ErrPluginNameConflict: http.StatusConflict,
	plugin.ErrMissingInitSymbol:  http.StatusBadRequest,
	plugin.ErrPluginNotFound:     http.StatusNotFound,
}

func (h *apiHandler) managePlugin(r *http.Request, op string) (int, any, error) {
	if h.pluginManager == nil {
		return 0, nil, errStatus(http.StatusServiceUnavailable, "plugin manager unavailable")
	}
	var req PluginManageRequest
	if err := decodeJSON(r, &req); err != nil {
		return 0, nil, err
	}
	var resp PluginManageResponse
	var err error
	switch op {
	case "load":
		if req.Path == "" {
			return 0, nil, errStatus(http.StatusBadRequest, "path is required")
		}
		var p plugin.Plugin
		if p, err = h.pluginManager.Load(req.Path, nil); err == nil {
			h.auditLog(AuditRecord{Action: ActionPluginLoad, Path: req.Path})
			resp = PluginManageResponse{Status: "loaded", Plugin: &plugin.PluginInfo{Name: p.Name(), Source: "loaded", Status: "active"}}
		}
	case "unload":
		if req.Name == "" {
			return 0, nil, errStatus(http.StatusBadRequest, "name is required")
		}
		if err = h.pluginManager.Unload(req.Name); err == nil {
			h.auditLog(AuditRecord{Action: ActionPluginUnload, Path: req.Name})
			resp = PluginManageResponse{Status: "unloaded"}
		}
	case "reload":
		if req.Name == "" || req.Path == "" {
			return 0, nil, errStatus(http.StatusBadRequest, "name and path are required")
		}
		if err = h.pluginManager.Reload(req.Name, req.Path, nil); err == nil {
			h.auditLog(AuditRecord{Action: ActionPluginReload, Path: req.Name})
			resp = PluginManageResponse{Status: "reloaded"}
		}
	}
	if err != nil {
		if code, ok := pluginErrCodes[err]; ok {
			return 0, nil, errStatus(code, err.Error())
		}
		return 0, nil, err
	}
	return http.StatusOK, resp, nil
}

func (h *apiHandler) listThemes() (int, any, error) {
	if h.themeManager == nil {
		return http.StatusOK, ThemeListResponse{Themes: []ThemeInfo{}}, nil
	}
	available, active := h.themeManager.ListAvailable(), h.themeManager.ActiveName()
	themes := make([]ThemeInfo, 0, len(available))
	for _, tp := range available {
		info := theme.DecodeInfo(tp.Info())
		themes = append(themes, ThemeInfo{
			Name: info.Name, Version: info.Version, Author: info.Author, Description: info.Description,
			Active: info.Name == active, Templates: len(tp.Templates()), Funcs: len(tp.FuncMap()),
		})
	}
	return http.StatusOK, ThemeListResponse{Themes: themes, Active: active}, nil
}

func (h *apiHandler) auditLog(rec AuditRecord) {
	if h.audit != nil {
		if err := h.audit.Log(rec); err != nil {
			fmt.Fprintf(os.Stderr, "huan: admin audit log failed: %v\n", err)
		}
	}
}

func safeSHA(filePath string) string { sha, _ := ComputeSHA256(filePath); return sha }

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
	path := filepath.Join(sourceDir, "huan.yaml")
	data, err := os.ReadFile(path)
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
	for k, v := range map[string]any{
		"title": s.Title, "enableEmoji": s.EnableEmoji, "minify": s.Minify,
		"paginate": s.Paginate, "summaryLength": s.SummaryLen,
	} {
		setScalarField(root, v, k)
	}
	for k, v := range map[string]any{
		"subTitle": s.Params.SubTitle, "footerSlogan": s.Params.FooterSlogan,
		"description": s.Params.Description, "copyrights": s.Params.Copyrights,
		"googleAnalytics": s.Params.GoogleAnalytics, "cdnURL": s.Params.CDNURL,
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
	enc.Close()
	return os.WriteFile(path, buf.Bytes(), 0o644)
}

func setScalarField(node *yaml.Node, val any, path ...string) {
	for _, key := range path {
		var next *yaml.Node
		for i := 0; i < len(node.Content)-1; i += 2 {
			if node.Content[i].Value == key {
				next = node.Content[i+1]
				break
			}
		}
		if next == nil {
			return
		}
		node = next
	}
	node.Kind = yaml.ScalarNode
	switch v := val.(type) {
	case string:
		node.Tag, node.Value = "!!str", v
	case bool:
		node.Tag, node.Value = "!!bool", strconv.FormatBool(v)
	case int:
		node.Tag, node.Value = "!!int", strconv.Itoa(v)
	}
}

type mediaItem struct {
	Name string `json:"name"`
	Path string `json:"path"`
	Size int64  `json:"size"`
	Ext  string `json:"ext"`
}

type mediaListResponse struct {
	Files  []mediaItem            `json:"files"`
	Groups map[string][]mediaItem `json:"groups"`
	Total  int                    `json:"total"`
}

var mediaExts = map[string]bool{
	".jpg": true, ".jpeg": true, ".png": true, ".gif": true, ".webp": true, ".avif": true,
	".svg": true, ".bmp": true, ".ico": true, ".mp4": true, ".webm": true, ".ogg": true,
	".mp3": true, ".wav": true, ".flac": true, ".pdf": true, ".zip": true, ".gz": true,
}

func (h *apiHandler) listMedia() (*mediaListResponse, error) {
	groups := make(map[string][]mediaItem)
	var all []mediaItem
	err := filepath.WalkDir(h.staticDir, func(fpath string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		ext := strings.ToLower(filepath.Ext(fpath))
		if !mediaExts[ext] {
			return nil
		}
		if info, err := d.Info(); err == nil {
			rel, _ := filepath.Rel(h.staticDir, fpath)
			item := mediaItem{Name: d.Name(), Path: rel, Size: info.Size(), Ext: ext}
			dir := filepath.Dir(rel)
			if dir == "." {
				dir = "/"
			}
			groups[dir] = append(groups[dir], item)
			all = append(all, item)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walk static dir: %w", err)
	}
	return &mediaListResponse{Files: all, Groups: groups, Total: len(all)}, nil
}

func (h *apiHandler) uploadMedia(r *http.Request) (int, any, error) {
	if err := r.ParseMultipartForm(50 << 20); err != nil {
		return 0, nil, errStatus(http.StatusBadRequest, "invalid form: "+err.Error())
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		return 0, nil, errStatus(http.StatusBadRequest, "missing file: "+err.Error())
	}
	defer file.Close()

	dir, ext := coalesce(r.FormValue("dir"), "."), strings.ToLower(filepath.Ext(header.Filename))
	if !mediaExts[ext] {
		return 0, nil, errStatus(http.StatusBadRequest, "unsupported file type: "+ext)
	}
	targetDir, err := confineToRoot(h.staticDir, dir, true)
	if err != nil {
		return 0, nil, errStatus(http.StatusForbidden, "path traversal denied")
	}
	base := filepath.Base(header.Filename)
	if base == "." || base == ".." || base != header.Filename || strings.ContainsAny(base, `/\`) {
		return 0, nil, errStatus(http.StatusForbidden, "invalid filename")
	}
	targetPath, err := confineToRoot(h.staticDir, filepath.Join(dir, base), false)
	if err != nil {
		return 0, nil, errStatus(http.StatusForbidden, "path traversal denied")
	}
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return 0, nil, fmt.Errorf("create dir: %w", err)
	}
	dst, err := os.Create(targetPath)
	if err != nil {
		return 0, nil, fmt.Errorf("create file: %w", err)
	}
	defer dst.Close()
	written, err := io.Copy(dst, file)
	if err != nil {
		os.Remove(targetPath)
		return 0, nil, fmt.Errorf("write file: %w", err)
	}
	rel, _ := filepath.Rel(h.staticDir, targetPath)
	return http.StatusCreated, mediaItem{Name: header.Filename, Path: rel, Size: written, Ext: ext}, nil
}

func (h *apiHandler) deleteMedia(relPath string) (int, any, error) {
	fullPath, err := confineToRoot(h.staticDir, relPath, false)
	if err != nil {
		return 0, nil, errStatus(http.StatusForbidden, "path traversal denied")
	}
	if err := os.Remove(fullPath); err != nil {
		return 0, nil, err
	}
	return http.StatusOK, map[string]string{"status": "deleted"}, nil
}

func (h *apiHandler) handleMediaDelete(w http.ResponseWriter, r *http.Request, relPath string) {
	status, body, err := h.deleteMedia(relPath)
	h.writeOutcome(w, status, body, err)
}

func escapesRoot(absRoot, target string) bool {
	r, err := filepath.Rel(absRoot, target)
	return err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator))
}

func confineToRoot(root, rel string, allowRoot bool) (string, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(absRoot); err == nil {
		absRoot = resolved
	}
	if filepath.IsAbs(rel) {
		return "", fmt.Errorf("absolute path not allowed")
	}
	candidate := filepath.Join(absRoot, filepath.Clean(rel))
	if escapesRoot(absRoot, candidate) {
		return "", fmt.Errorf("path escapes root")
	}
	if r, _ := filepath.Rel(absRoot, candidate); !allowRoot && (r == "." || r == "") {
		return "", fmt.Errorf("root path not allowed")
	}
	for check := candidate; ; {
		if resolved, err := filepath.EvalSymlinks(check); err == nil {
			if escapesRoot(absRoot, resolved) {
				return "", fmt.Errorf("symlink escapes root")
			}
			break
		}
		parent := filepath.Dir(check)
		if parent == check {
			break
		}
		check = parent
	}
	return candidate, nil
}
