package desktop

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/egoist/mygo"
	"github.com/iannil/huan/internal/build"
	"github.com/iannil/huan/internal/config"
	"github.com/iannil/huan/internal/image"
	"github.com/iannil/huan/internal/plugin"
	"github.com/iannil/huan/internal/theme"
	"github.com/iannil/huan/internal/version"
)

//go:embed assets/tray.png
var trayPNG []byte

//go:embed assets/icon.png
var iconPNG []byte

const (
	appName          = "huan-desktop"
	maxRecentSites   = 10
	notifStartupDiag = "startup-diag"
)

// DesktopBindings is the typed IPC surface exposed to the admin SPA.
type DesktopBindings struct{ app *App }

// AppVersion returns the huan version string.
func (b DesktopBindings) AppVersion() string { return version.String() }

// RevealSiteFolder reveals the current site root in Finder.
func (b DesktopBindings) RevealSiteFolder() error {
	dir := b.app.currentSourceDir()
	if dir == "" {
		return fmt.Errorf("no site selected")
	}
	mygo.Shell.ShowItemInFolder(dir)
	return nil
}

// DesktopConfig is the persisted desktop app configuration.
type DesktopConfig struct {
	RecentSites []string `json:"recentSites"`
}

// DefaultConfigDir returns the per-user config directory for the desktop app.
func DefaultConfigDir() (string, error) {
	base, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("user config dir: %w", err)
	}
	return filepath.Join(base, appName), nil
}

// ConfigPath returns the config file path.
func ConfigPath() (string, error) {
	dir, err := DefaultConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "config.json"), nil
}

// Load reads the config file; a missing file yields the default config.
func Load(path string) (*DesktopConfig, error) {
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return &DesktopConfig{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	var cfg DesktopConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	return &cfg, nil
}

// LoadOrDefault reads the config, backing up corrupt files and returning defaults.
func LoadOrDefault(path string) (*DesktopConfig, error) {
	if cfg, err := Load(path); err == nil {
		return cfg, nil
	}
	_ = os.Rename(path, path+".bak")
	return &DesktopConfig{}, nil
}

// Save atomically writes the config, creating parent directories.
func Save(path string, cfg *DesktopConfig) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("mkdir config dir: %w", err)
	}
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(raw, '\n'), 0o644); err != nil {
		return fmt.Errorf("write config: %w", err)
	}
	return os.Rename(tmp, path)
}

// AddRecentSite records a site directory as most-recent, deduplicated and capped.
func (c *DesktopConfig) AddRecentSite(dir string) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		abs = filepath.Clean(dir)
	}
	out := append(make([]string, 0, maxRecentSites), abs)
	for _, s := range c.RecentSites {
		if s != abs && len(out) < maxRecentSites {
			out = append(out, s)
		}
	}
	c.RecentSites = out
}

// State enumerates the desktop site runtime states.
type State int32

const (
	StateIdle State = iota
	StateServing
	StateBuilding
	StateError
)

var stateNames = [...]string{"idle", "serving", "building", "error"}

func (s State) String() string {
	if s >= 0 && int(s) < len(stateNames) {
		return stateNames[s]
	}
	return "unknown"
}

// Machine is a CAS-based state machine for desktop runtime transitions.
type Machine struct{ cur atomic.Int32 }

// NewMachine returns a machine in StateIdle.
func NewMachine() *Machine { return &Machine{} }

// Current reports the current state.
func (m *Machine) Current() State { return State(m.cur.Load()) }

// Transition moves from -> to atomically and reports whether it won.
func (m *Machine) Transition(from, to State) bool {
	return m.cur.CompareAndSwap(int32(from), int32(to))
}

// ValidateSite checks that sourceDir has a valid huan.yaml configuration.
func ValidateSite(sourceDir string) error {
	if _, err := os.Stat(filepath.Join(sourceDir, "huan.yaml")); err != nil {
		return fmt.Errorf("%s is not a huan site: huan.yaml not found", sourceDir)
	}
	if _, err := config.Load(sourceDir); err != nil {
		return fmt.Errorf("load site config: %w", err)
	}
	return nil
}

// DiagLevel classifies a startup diagnostic item.
type DiagLevel string

const (
	LevelWarn  DiagLevel = "warn"
	LevelError DiagLevel = "error"
)

// DiagItem is one startup-time problem surfaced in the desktop UI.
type DiagItem struct {
	Level     DiagLevel
	Component string
	Message   string
}

// Diagnostics collects startup-time problems safely across goroutines.
type Diagnostics struct {
	mu    sync.Mutex
	items []DiagItem
}

// NewDiagnostics returns an empty collector.
func NewDiagnostics() *Diagnostics { return &Diagnostics{} }

// Add records one diagnostic item, deduplicating identical entries.
func (d *Diagnostics) Add(level DiagLevel, component, msg string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	item := DiagItem{level, component, msg}
	for _, it := range d.items {
		if it == item {
			return
		}
	}
	d.items = append(d.items, item)
}

// Snapshot returns a copy of the collected items.
func (d *Diagnostics) Snapshot() []DiagItem {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]DiagItem(nil), d.items...)
}

// HasErrors reports whether any error-level item is present.
func (d *Diagnostics) HasErrors() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, it := range d.items {
		if it.Level == LevelError {
			return true
		}
	}
	return false
}

// Reset clears all items.
func (d *Diagnostics) Reset() { d.mu.Lock(); d.items = nil; d.mu.Unlock() }

func diagSummary(items []DiagItem) (string, string) {
	if len(items) == 0 {
		return "本次启动未发现问题", ""
	}
	var b strings.Builder
	for _, it := range items {
		level := "警告"
		if it.Level == LevelError {
			level = "错误"
		}
		fmt.Fprintf(&b, "[%s] %s: %s\n", level, it.Component, it.Message)
	}
	return fmt.Sprintf("本次启动发现 %d 个问题", len(items)), strings.TrimRight(b.String(), "\n")
}

func notifyTitle(errs, warns int) string {
	if errs > 0 {
		return fmt.Sprintf("huan 启动存在问题（%d 个错误，%d 个警告）", errs, warns)
	}
	return fmt.Sprintf("huan 已启动，有 %d 个警告", warns)
}

func truncMsg(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

func initRegistryAndTheme(cfg *config.Config, sourceDir string, logf func(string, ...any), onPluginWarnings func([]plugin.LoadWarning), onConfigWarnings func([]string)) (*plugin.Registry, *theme.Manager, error) {
	reg, err := plugin.NewRegistryFromConfig(cfg, sourceDir, "")
	if err != nil {
		return nil, nil, fmt.Errorf("plugin registry: %w", err)
	}
	if len(reg.Warnings) > 0 && onPluginWarnings != nil {
		onPluginWarnings(reg.Warnings)
	}
	if len(reg.ConfigWarnings) > 0 && onConfigWarnings != nil {
		onConfigWarnings(reg.ConfigWarnings)
	}
	themeMgr := theme.NewManager(reg)
	if cfg.Theme != "" {
		if err := themeMgr.Activate(cfg.Theme); err != nil {
			logf("huan: theme activate %q: %v", cfg.Theme, err)
		}
	}
	return reg, themeMgr, nil
}

func runSiteBuild(cfg *config.Config, opts build.Options, reg *plugin.Registry) error {
	var err error
	if cfg.IsMultiLanguage() {
		_, err = build.BuildMultiSite(opts)
	} else {
		_, err = build.BuildSite(opts)
	}
	if err != nil {
		return err
	}
	return image.RunProcessors(opts.OutputDir, opts.SourceDir, reg)
}

// BuildSiteTo runs the production build for sourceDir into outputDir.
func BuildSiteTo(sourceDir, outputDir string, logf func(format string, a ...any), onPluginWarnings func([]plugin.LoadWarning), onConfigWarnings func([]string)) error {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	cfg, err := config.Load(sourceDir)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	reg, themeMgr, err := initRegistryAndTheme(cfg, sourceDir, logf, onPluginWarnings, onConfigWarnings)
	if err != nil {
		return err
	}
	opts := build.Options{
		Timings: build.NewTimings(), SourceDir: sourceDir, OutputDir: outputDir,
		Logf: logf, PluginRegistry: reg, ThemeManager: themeMgr,
	}
	if err := runSiteBuild(cfg, opts, reg); err != nil {
		return fmt.Errorf("build: %w", err)
	}
	return nil
}
