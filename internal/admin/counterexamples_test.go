package admin

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iannil/huan/internal/config"
)

func newTestAdminHandlerReg(t *testing.T) (http.Handler, string) {
	t.Helper()
	root := t.TempDir()
	site := filepath.Join(root, "site")
	_ = os.MkdirAll(filepath.Join(site, "content", "posts"), 0o755)
	_ = os.MkdirAll(filepath.Join(site, "static"), 0o755)
	_ = os.WriteFile(filepath.Join(site, "huan.yaml"), []byte("title: T\n"), 0o644)
	h := NewHandler(HandlerOptions{
		Cfg:          &config.Config{Title: "T"},
		SourceDir:    site,
		RequireToken: false,
	})
	return h, root
}

// Regression for A1b: POST /admin/api/media blocks path traversal in `dir` form field.
func TestRegression_A1b_AdminMediaUploadBlocksPathTraversal(t *testing.T) {
	h, root := newTestAdminHandlerReg(t)

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("dir", "../..")
	fw, _ := mw.CreateFormFile("file", "pwned.svg")
	_, _ = fw.Write([]byte("<svg>escaped</svg>"))
	_ = mw.Close()

	req := httptest.NewRequest(http.MethodPost, "/admin/api/media", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on traversal upload, got %d body=%s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(root, "pwned.svg")); !os.IsNotExist(err) {
		t.Fatalf("traversal upload escaped staticDir!")
	}
}

// Regression for A1a: POST /admin/api/content blocks path traversal in JSON section/filename.
func TestRegression_A1a_AdminContentCreateBlocksPathTraversal(t *testing.T) {
	h, root := newTestAdminHandlerReg(t)

	payload := `{"section":"../..","filename":"escaped-note","title":"Pwned","body":"outside"}`
	req := httptest.NewRequest(http.MethodPost, "/admin/api/content", strings.NewReader(payload))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code == http.StatusCreated {
		t.Fatalf("expected traversal content create to be rejected, got 201")
	}
	if _, err := os.Stat(filepath.Join(root, "escaped-note.md")); !os.IsNotExist(err) {
		t.Fatalf("traversal content create escaped contentDir!")
	}
}

// Regression for A1c: DELETE /admin/api/media blocks sibling-prefix bypass (../static-backup/).
func TestRegression_A1c_AdminMediaDeleteBlocksSiblingPrefixBypass(t *testing.T) {
	_, root := newTestAdminHandlerReg(t)
	site := filepath.Join(root, "site")
	sibling := filepath.Join(site, "static-backup")
	_ = os.MkdirAll(sibling, 0o755)
	victim := filepath.Join(sibling, "precious.png")
	_ = os.WriteFile(victim, []byte("png"), 0o644)

	api := newAPIHandler(apiHandlerConfig{
		contentDir: filepath.Join(site, "content"),
		staticDir:  filepath.Join(site, "static"),
		sourceDir:  site,
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodDelete, "/admin/api/media/", nil)
	api.handleMediaDelete(rec, req, "../static-backup/precious.png")

	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on sibling prefix delete, got %d body=%s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(victim); err != nil {
		t.Fatalf("sibling file was deleted: %v", err)
	}
}

// Regression for A2-bind: CheckBindSafety("", "", false) MUST reject empty bind address.
func TestRegression_A2Bind_AdminEmptyBindRejected(t *testing.T) {
	if err := CheckBindSafety("", "", false); err == nil {
		t.Fatalf("expected CheckBindSafety('', '', false) to fail because '' binds all interfaces")
	}
}

// Regression for A3a: updateSettings handles empty/comment-only huan.yaml without panicking.
func TestRegression_A3a_AdminUpdateSettingsHandlesEmptyYAML(t *testing.T) {
	site := t.TempDir()
	_ = os.WriteFile(filepath.Join(site, "huan.yaml"), []byte("# comment only\n"), 0o644)
	if err := updateSettings(site, &SiteSettings{Title: "New"}); err != nil {
		t.Fatalf("updateSettings on comment-only YAML failed: %v", err)
	}
}
