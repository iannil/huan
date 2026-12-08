package admin

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/iannil/huan/internal/config"
	"github.com/iannil/huan/internal/plugin"
	"github.com/iannil/huan/internal/theme"
)

//go:embed dist/*
var adminDist embed.FS

// AdminTokenEnvVar is the environment variable name for the admin auth token.
const AdminTokenEnvVar = "HUAN_ADMIN_TOKEN"

// HandlerOptions configures the admin panel handler.
type HandlerOptions struct {
	Cfg                                  *config.Config
	SourceDir, ServeURL, BindAddr, Token string
	MemoryDir                            string
	Rebuild                              func()
	RequireToken                         bool
	PluginManager                        *plugin.LifecycleManager
	ThemeManager                         *theme.Manager
}

// NewHandler creates an http.Handler serving the embedded admin SPA and /admin/api/* endpoints.
func NewHandler(opts HandlerOptions) http.Handler {
	mux := http.NewServeMux()
	var api http.Handler = newAPIHandler(apiHandlerConfig{
		contentDir: filepath.Join(opts.SourceDir, "content"), staticDir: filepath.Join(opts.SourceDir, "static"),
		sourceDir: opts.SourceDir, rebuild: opts.Rebuild, siteTitle: opts.Cfg.Title,
		baseURL: opts.Cfg.BaseURL, serveURL: opts.ServeURL, audit: NewAuditLogger(opts.MemoryDir),
		pluginManager: opts.PluginManager, themeManager: opts.ThemeManager,
	})
	if opts.RequireToken {
		api = TokenMiddleware(api, opts.Token)
	}
	mux.Handle("/admin/api/", api)

	subFS, err := fs.Sub(adminDist, "dist")
	if err != nil {
		mux.HandleFunc("/admin/", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Write([]byte(`<!DOCTYPE html><html><head><meta charset="utf-8"><title>huan admin</title></head><body><h1>huan admin</h1><p>Admin UI not built.</p></body></html>`))
		})
		return mux
	}
	stripped := http.StripPrefix("/admin/", http.FileServer(http.FS(subFS)))
	mux.HandleFunc("/admin/", func(w http.ResponseWriter, r *http.Request) {
		clean := strings.TrimPrefix(r.URL.Path, "/admin/")
		if ext := path.Ext(clean); clean == "" || ext == "" || ext == "/" {
			data, err := fs.ReadFile(subFS, "index.html")
			if err != nil {
				http.Error(w, "admin UI not built (run: cd web/admin && npm run build)", http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Write(data)
			return
		}
		stripped.ServeHTTP(w, r)
	})
	return mux
}

// CheckBindSafety enforces that non-loopback binds require token auth and an explicit token.
func CheckBindSafety(bindAddr, token string, requireToken bool) error {
	if isLoopback(bindAddr) {
		return nil
	}
	if !requireToken {
		return fmt.Errorf("huan: admin auth is off (admin.requireToken: false is the default) and disabled auth is loopback-only;\na non-loopback bind (%s) requires admin.requireToken: true and a token — or bind to 127.0.0.1 / localhost", bindAddr)
	}
	if token == "" {
		return fmt.Errorf("huan: admin panel requires %s env when binding to non-loopback address (%s);\nset %s to a random string, e.g. `export %s=$(openssl rand -hex 32)`,\nor bind to 127.0.0.1 / localhost",
			AdminTokenEnvVar, bindAddr, AdminTokenEnvVar, AdminTokenEnvVar)
	}
	return nil
}

func isLoopback(bindAddr string) bool {
	trimmed := strings.TrimSpace(bindAddr)
	if trimmed == "" {
		return false
	}
	if trimmed == "localhost" {
		return true
	}
	ip := net.ParseIP(trimmed)
	return ip != nil && ip.IsLoopback()
}

// GenerateToken returns a 32-char hex token from 16 bytes of crypto/rand.
func GenerateToken() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate token: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// ResolveToken reads HUAN_ADMIN_TOKEN from the environment.
func ResolveToken() (string, bool) { env := os.Getenv(AdminTokenEnvVar); return env, env != "" }

// TokenMiddleware gates admin API requests behind constant-time token comparison.
func TokenMiddleware(next http.Handler, token string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		provided := extractToken(r)
		if provided == "" || subtle.ConstantTimeCompare([]byte(provided), []byte(token)) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="huan-admin"`)
			msg := "invalid admin token"
			if provided == "" {
				msg = "missing admin token"
			}
			writeJSON(w, http.StatusUnauthorized, APIError{Error: msg})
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

// PrintAuthDisabledNotice reports that admin token auth is disabled on loopback.
func PrintAuthDisabledNotice() {
	fmt.Fprintln(os.Stderr, "huan: admin auth disabled (admin.requireToken: false) — loopback only")
}

// MustPrintAutoGeneratedToken prints an auto-generated admin token once to stderr.
func MustPrintAutoGeneratedToken(token string, autoGenerated bool) {
	if autoGenerated {
		fmt.Fprintf(os.Stderr, "\nhuan: admin panel token (save this; will not be shown again):\n    %s\n\nTo make this deterministic across restarts, set %s env.\n\n", token, AdminTokenEnvVar)
	}
}

// AuditAction identifies an audited admin write operation.
type AuditAction string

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

// AuditRecord captures one admin write operation and before/after file hashes.
type AuditRecord struct {
	Action          AuditAction
	Path, BeforeSHA string
	AfterSHA        string
	OccurredAt      time.Time
}

// AuditLogger appends admin write-operation entries to daily markdown notes.
type AuditLogger struct {
	memoryDir string
	mu        sync.Mutex
}

// NewAuditLogger returns a logger that writes to memoryDir/{YYYY-MM-DD}.md.
func NewAuditLogger(memoryDir string) *AuditLogger { return &AuditLogger{memoryDir: memoryDir} }

// Log appends one audit record to the daily note for rec.OccurredAt.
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
	entry := fmt.Sprintf("\n### admin audit (%s)\n\n- **action**: `%s`\n- **path**: `%s`\n%s\n",
		rec.OccurredAt.Format("15:04:05"), rec.Action, rec.Path, shaLine)
	f, err := os.OpenFile(filepath.Join(a.memoryDir, rec.OccurredAt.Format("2006-01-02")+".md"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("audit: open daily note: %w", err)
	}
	defer f.Close()
	_, err = f.WriteString(entry)
	return err
}

// ComputeSHA256 reads filePath and returns its hex-encoded SHA256 digest.
func ComputeSHA256(filePath string) (string, error) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}
