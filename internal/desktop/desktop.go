package desktop

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo"
	"github.com/iannil/huan/internal/admin"
	"github.com/iannil/huan/internal/build"
	"github.com/iannil/huan/internal/config"
	"github.com/iannil/huan/internal/content"
	"github.com/iannil/huan/internal/daemon/eventbus"
	"github.com/iannil/huan/internal/dev"
	"github.com/iannil/huan/internal/image"
	"github.com/iannil/huan/internal/observability"
	"github.com/iannil/huan/internal/plugin"
	"github.com/iannil/huan/internal/theme"
	"github.com/iannil/huan/internal/version"
)

//go:embed assets/tray.png
var trayPNG []byte

//go:embed assets/icon.png
var iconPNG []byte

const (
	StateIdle State = iota
	StateServing
	StateBuilding
	StateError
	appName               = "huan-desktop"
	maxRecentSites        = 10
	notifStartupDiag      = "startup-diag"
	itemToggleServe       = "toggle-serve"
	itemRebuild           = "rebuild"
	itemCopyToken         = "copy-token"
	itemDiag              = "startup-diag"
	devMarkdownCacheBytes = 128 << 20
	LevelWarn             = DiagLevel("warn")
	LevelError            = DiagLevel("error")
)

type (
	DesktopBindings struct{ app *App }
	DesktopConfig   struct {
		RecentSites []string `json:"recentSites"`
	}
	State     int32
	Machine   struct{ cur atomic.Int32 }
	DiagLevel string
	DiagItem  struct {
		Level              DiagLevel
		Component, Message string
	}
	Diagnostics struct {
		mu    sync.Mutex
		items []DiagItem
	}
	Controller interface {
		ToggleServe()
		Rebuild()
		CopyAdminToken()
		OpenSiteFolder()
		OpenSiteInBrowser()
		SwitchSite(path string)
		ChooseSite()
		OpenLogs()
		ShowWindow()
		Quit()
		ShowDiagnostics()
	}
	MenuSet struct {
		mu                sync.Mutex
		Tray              *mygo.Tray
		AppMenu, TrayMenu *mygo.Menu
		serving, building bool
		diagCount         int
	}
	App struct {
		mu, startMu       sync.Mutex
		cfg               *DesktopConfig
		cfgDir, logDir    string
		rt                *ServeRuntime
		sm                *Machine
		win               *mygo.Window
		menus             *MenuSet
		adminAuthRequired bool
		diag              *Diagnostics
		log               *observability.Logger
	}
	ServeOptions struct {
		SourceDir        string
		Logf             func(format string, a ...any)
		Logger           *observability.Logger
		OnPluginWarnings func([]plugin.LoadWarning)
		OnConfigWarnings func([]string)
	}
	ServeRuntime struct {
		opts                                 ServeOptions
		log                                  *observability.Logger
		logf                                 func(format string, a ...any)
		mu                                   sync.Mutex
		starting, running, adminAuthRequired bool
		cancel                               context.CancelFunc
		done                                 chan struct{}
		cfg                                  *config.Config
		adminURL, siteURL, token             string
		OnServeExited, OnRebuildFailed       func(err error)
	}
)

var (
	stateNames            = [...]string{"idle", "serving", "building", "error"}
	_          Controller = (*App)(nil)
)

func loadLocked[T any](mu *sync.Mutex, p *T) T     { mu.Lock(); defer mu.Unlock(); return *p }
func storeLocked[T any](mu *sync.Mutex, p *T, v T) { mu.Lock(); *p = v; mu.Unlock() }
func withLock(mu *sync.Mutex, fn func())           { mu.Lock(); defer mu.Unlock(); fn() }
func goDo(fn func())                               { go fn() }

func (b DesktopBindings) AppVersion() string { return version.String() }
func (b DesktopBindings) RevealSiteFolder() error {
	if dir := b.app.currentSourceDir(); dir != "" {
		mygo.Shell.ShowItemInFolder(dir)
		return nil
	}
	return fmt.Errorf("no site selected")
}
func DefaultConfigDir() (string, error) {
	base, err := os.UserConfigDir()
	return filepath.Join(base, appName), err
}
func ConfigPath() (string, error) {
	dir, err := DefaultConfigDir()
	return filepath.Join(dir, "config.json"), err
}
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
func LoadOrDefault(path string) (*DesktopConfig, error) {
	if cfg, err := Load(path); err == nil {
		return cfg, nil
	}
	_ = os.Rename(path, path+".bak")
	return &DesktopConfig{}, nil
}
func Save(path string, cfg *DesktopConfig) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(raw, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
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

func (s State) String() string {
	if s >= 0 && int(s) < len(stateNames) {
		return stateNames[s]
	}
	return "unknown"
}
func NewMachine() *Machine        { return &Machine{} }
func (m *Machine) Current() State { return State(m.cur.Load()) }
func (m *Machine) Transition(from, to State) bool {
	return m.cur.CompareAndSwap(int32(from), int32(to))
}
func ValidateSite(sourceDir string) error {
	if _, err := os.Stat(filepath.Join(sourceDir, "huan.yaml")); err != nil {
		return fmt.Errorf("%s is not a huan site: huan.yaml not found", sourceDir)
	}
	_, err := config.Load(sourceDir)
	return err
}

func NewDiagnostics() *Diagnostics { return &Diagnostics{} }
func (d *Diagnostics) Reset()      { withLock(&d.mu, func() { d.items = nil }) }
func (d *Diagnostics) Add(level DiagLevel, component, msg string) {
	withLock(&d.mu, func() {
		if item := (DiagItem{level, component, msg}); !slices.Contains(d.items, item) {
			d.items = append(d.items, item)
		}
	})
}
func (d *Diagnostics) Snapshot() []DiagItem {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.items)
}
func (d *Diagnostics) HasErrors() bool {
	return slices.ContainsFunc(d.Snapshot(), func(it DiagItem) bool { return it.Level == LevelError })
}
func diagSummary(items []DiagItem) (string, string) {
	if len(items) == 0 {
		return "本次启动未发现问题", ""
	}
	var b strings.Builder
	for _, it := range items {
		lvl := map[bool]string{false: "警告", true: "错误"}[it.Level == LevelError]
		fmt.Fprintf(&b, "[%s] %s: %s\n", lvl, it.Component, it.Message)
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

func initRegistryAndTheme(cfg *config.Config, sourceDir string, logf func(string, ...any), onPluginWarn func([]plugin.LoadWarning), onConfigWarn func([]string)) (*plugin.Registry, *theme.Manager, error) {
	reg, err := plugin.NewRegistryFromConfig(cfg, sourceDir, "")
	if err != nil {
		return nil, nil, fmt.Errorf("plugin registry: %w", err)
	}
	if len(reg.Warnings) > 0 && onPluginWarn != nil {
		onPluginWarn(reg.Warnings)
	}
	if len(reg.ConfigWarnings) > 0 && onConfigWarn != nil {
		onConfigWarn(reg.ConfigWarnings)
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
func BuildSiteTo(sourceDir, outputDir string, logf func(format string, a ...any), onPluginWarn func([]plugin.LoadWarning), onConfigWarn func([]string)) error {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	cfg, err := config.Load(sourceDir)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	reg, themeMgr, err := initRegistryAndTheme(cfg, sourceDir, logf, onPluginWarn, onConfigWarn)
	if err != nil {
		return err
	}
	return runSiteBuild(cfg, build.Options{Timings: build.NewTimings(), SourceDir: sourceDir, OutputDir: outputDir, Logf: logf, PluginRegistry: reg, ThemeManager: themeMgr}, reg)
}

func menuBtn(label, id string, fn func()) *mygo.MenuItem {
	return &mygo.MenuItem{Label: label, ID: id, Click: func(*mygo.MenuItem, *mygo.Window) { fn() }}
}
func diagMenuLabel(n int) string {
	if n <= 0 {
		return "启动诊断…"
	}
	return fmt.Sprintf("启动诊断（%d 个问题）…", n)
}
func commonSiteItems(c Controller, authReq bool) []*mygo.MenuItem {
	items := []*mygo.MenuItem{
		menuBtn("打开预览窗口", "show-window", c.ShowWindow),
		menuBtn("启动/停止预览服务", itemToggleServe, c.ToggleServe),
		menuBtn("一键构建站点", itemRebuild, c.Rebuild),
	}
	if authReq {
		items = append(items, menuBtn("复制管理 Token", itemCopyToken, c.CopyAdminToken))
	}
	return append(items, menuBtn(diagMenuLabel(0), itemDiag, c.ShowDiagnostics), mygo.Separator(),
		menuBtn("打开站点目录", "open-folder", c.OpenSiteFolder), menuBtn("在浏览器打开站点", "open-browser", c.OpenSiteInBrowser))
}
func BuildTrayMenu(c Controller, recents []string, authReq bool) *mygo.Menu {
	items := append(commonSiteItems(c, authReq), menuBtn("打开日志目录", "open-logs", c.OpenLogs), mygo.Separator())
	if len(recents) > 0 {
		subs := make([]*mygo.MenuItem, 0, len(recents)+1)
		for _, p := range recents {
			subs = append(subs, menuBtn(p, "", func() { c.SwitchSite(p) }))
		}
		items = append(items, &mygo.MenuItem{Label: "切换站点", Type: mygo.MenuItemSubmenu, Submenu: append(subs, menuBtn("选择其他目录…", "choose-site", c.ChooseSite))})
	} else {
		items = append(items, menuBtn("选择站点目录…", "choose-site", c.ChooseSite))
	}
	return mygo.NewMenu(append(items, mygo.Separator(), menuBtn("退出 huan", "quit", c.Quit)))
}
func BuildAppMenu(c Controller, authReq bool) *mygo.Menu {
	return mygo.NewMenu([]*mygo.MenuItem{{Role: mygo.RoleAppMenu}, {Label: "站点", Submenu: commonSiteItems(c, authReq)}, {Role: mygo.RoleClose}, {Role: mygo.RoleQuit}})
}
func BuildTray(c Controller, recents []string, authReq bool) (*MenuSet, error) {
	trayMenu, appMenu := BuildTrayMenu(c, recents, authReq), BuildAppMenu(c, authReq)
	tray, err := mygo.NewTray(mygo.TrayOptions{Icon: trayPNG, IconIsTemplate: true, ToolTip: "huan", Menu: trayMenu})
	if err != nil {
		return nil, err
	}
	mygo.App.SetMenu(appMenu)
	tray.OnClick(c.ShowWindow)
	return &MenuSet{Tray: tray, AppMenu: appMenu, TrayMenu: trayMenu}, nil
}
func (m *MenuSet) eachItem(id string, fn func(*mygo.MenuItem)) {
	for _, menu := range []*mygo.Menu{m.TrayMenu, m.AppMenu} {
		if menu != nil {
			if item := menu.ItemByID(id); item != nil {
				fn(item)
			}
		}
	}
}
func (m *MenuSet) applyStateLocked() {
	label := map[bool]string{false: "启动预览服务", true: "停止预览服务"}[m.serving]
	m.eachItem(itemToggleServe, func(i *mygo.MenuItem) { i.SetLabel(label) })
	m.eachItem(itemRebuild, func(i *mygo.MenuItem) { i.SetEnabled(!m.building) })
	m.eachItem(itemDiag, func(i *mygo.MenuItem) { i.SetLabel(diagMenuLabel(m.diagCount)) })
}
func (m *MenuSet) SetServing(v bool) { withLock(&m.mu, func() { m.serving = v; m.applyStateLocked() }) }
func (m *MenuSet) SetBuilding(v bool) {
	withLock(&m.mu, func() { m.building = v; m.applyStateLocked() })
}
func (m *MenuSet) SetDiagCount(n int) {
	withLock(&m.mu, func() { m.diagCount = n; m.applyStateLocked() })
}
func (m *MenuSet) RefreshRecents(c Controller, recents []string, authReq bool) error {
	withLock(&m.mu, func() {
		m.TrayMenu, m.AppMenu = BuildTrayMenu(c, recents, authReq), BuildAppMenu(c, authReq)
		m.applyStateLocked()
		if m.Tray != nil {
			m.Tray.SetMenu(m.TrayMenu)
		}
		mygo.App.SetMenu(m.AppMenu)
	})
	return nil
}

func Run() error {
	app := &App{adminAuthRequired: true, sm: NewMachine(), diag: NewDiagnostics(), log: observability.NewLogger("")}
	if dir, err := DefaultConfigDir(); err == nil {
		app.logDir = filepath.Join(dir, "logs")
		_ = os.MkdirAll(app.logDir, 0o755)
		if f, err := os.OpenFile(filepath.Join(app.logDir, "desktop.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
			app.log = observability.NewLoggerWithWriter("", io.MultiWriter(f, os.Stderr))
		}
	}
	cfgPath, err := ConfigPath()
	if err != nil {
		return err
	}
	app.cfgDir = filepath.Dir(cfgPath)
	if app.cfg, err = LoadOrDefault(cfgPath); err != nil {
		return err
	}
	mygo.Bind(DesktopBindings{app})
	mygo.App.OnWindowAllClosed(func() {})
	mygo.App.WhenReady(app.onReady)
	return mygo.App.Run()
}
func (a *App) runtime() *ServeRuntime { return loadLocked(&a.mu, &a.rt) }
func (a *App) window() *mygo.Window   { return loadLocked(&a.mu, &a.win) }
func (a *App) menusDo(fn func(*MenuSet)) {
	if m := loadLocked(&a.mu, &a.menus); m != nil {
		fn(m)
	}
}
func (a *App) logErr(span string, err error) {
	if err != nil {
		a.log.LogError(span, err, nil)
	}
}
func (a *App) logPoint(span string) func(string, ...any) {
	return func(f string, args ...any) {
		a.log.Log(span, observability.EventPoint, map[string]any{"msg": fmt.Sprintf(f, args...)})
	}
}
func (a *App) currentSourceDir() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.rt != nil && a.rt.Running() {
		return a.rt.SourceDir()
	}
	if len(a.cfg.RecentSites) > 0 {
		return a.cfg.RecentSites[0]
	}
	return ""
}
func (a *App) notify(id, title, body string) {
	if mygo.NotificationsSupported() {
		if err := mygo.NewNotification(mygo.NotificationOptions{ID: id, Title: title, Body: body}).Show(); err != nil && !errors.Is(err, mygo.ErrNotificationsDenied) {
			a.log.LogError("notify", err, nil)
		}
	}
}
func (a *App) addDiag(level DiagLevel, comp, msg string) {
	a.diag.Add(level, comp, msg)
	a.menusDo(func(m *MenuSet) { m.SetDiagCount(len(a.diag.Snapshot())) })
}
func (a *App) pluginWarnHandlers(comp string) (func([]plugin.LoadWarning), func([]string)) {
	return func(ws []plugin.LoadWarning) {
			for _, w := range ws {
				a.addDiag(LevelWarn, comp, fmt.Sprintf("%s: %v", w.Name, w.Err))
			}
		}, func(ws []string) {
			for _, w := range ws {
				a.addDiag(LevelWarn, comp, w)
			}
		}
}
func (a *App) setServingUI(serving bool) {
	a.menusDo(func(m *MenuSet) { m.SetServing(serving) })
	if !serving {
		if win := a.window(); win != nil {
			win.Page().LoadHTML(`<!DOCTYPE html><html lang="zh"><head><meta charset="utf-8"><title>huan</title></head><body style="font-family:-apple-system,sans-serif;display:grid;place-items:center;height:100vh;margin:0"><div style="text-align:center"><h1>预览服务已停止</h1><p>通过菜单栏托盘图标可重新启动预览服务。</p></div></body></html>`, "")
		}
	}
}
func (a *App) onReady() {
	a.logErr("dock-icon", mygo.App.Dock.SetIcon(iconPNG))
	mygo.App.OnNotificationClick(func(id string) {
		if id == notifStartupDiag {
			a.ShowDiagnostics()
		}
	})
	menus, err := BuildTray(a, a.cfg.RecentSites, a.adminAuthRequired)
	a.logErr("tray", err)
	storeLocked(&a.mu, &a.menus, menus)
	site := ""
	if len(a.cfg.RecentSites) > 0 {
		if err := ValidateSite(a.cfg.RecentSites[0]); err == nil {
			site = a.cfg.RecentSites[0]
		} else {
			a.addDiag(LevelError, "site", err.Error())
			mygo.Dialog.Error("站点不可用", err.Error())
		}
	}
	if site == "" {
		s, ok := a.pickSiteDialog()
		if !ok {
			a.reportStartupDiag()
			return
		}
		site = s
	}
	a.startAndServe(site)
	a.reportStartupDiag()
	a.openWindow(false)
}
func (a *App) pickSiteDialog() (string, bool) {
	for {
		paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{Title: "选择 huan 站点目录", Directory: true})
		if err != nil || len(paths) == 0 || paths[0] == "" {
			a.logErr("pick-site", err)
			return "", false
		}
		if err := ValidateSite(paths[0]); err != nil {
			mygo.Dialog.Error("不是有效的 huan 站点", err.Error())
			continue
		}
		return paths[0], true
	}
}
func (a *App) startAndServe(site string) {
	a.startMu.Lock()
	defer a.startMu.Unlock()
	a.diag.Reset()
	if cur := a.sm.Current(); cur == StateError {
		a.sm.Transition(StateError, StateIdle)
	}
	if cur := a.sm.Current(); !((cur == StateIdle && a.sm.Transition(StateIdle, StateServing)) ||
		((cur == StateServing || cur == StateBuilding) && a.sm.Transition(cur, StateIdle) && a.sm.Transition(StateIdle, StateServing))) {
		return
	}
	var old *ServeRuntime
	withLock(&a.mu, func() { old, a.rt = a.rt, nil })
	if old != nil {
		_ = old.Stop(5 * time.Second)
	}
	onPW, onCW := a.pluginWarnHandlers("plugin")
	rt := NewServeRuntime(ServeOptions{site, a.logPoint("serve"), a.log, onPW, onCW})
	rt.OnServeExited = func(err error) {
		if a.runtime() != rt || (!a.sm.Transition(StateServing, StateIdle) && !a.sm.Transition(StateBuilding, StateIdle)) {
			return
		}
		if err != nil && !errors.Is(err, context.Canceled) {
			a.log.LogError("serve-exited", err, nil)
			a.addDiag(LevelError, "serve", err.Error())
			a.notify("", "huan 预览服务已停止", "可通过托盘菜单重新启动")
		}
		a.setServingUI(false)
	}
	rt.OnRebuildFailed = func(err error) {
		a.addDiag(LevelError, "build", err.Error())
		a.notify("", "重建失败", err.Error())
	}
	if _, err := rt.Start(); err != nil {
		a.log.LogError("start-serve", err, nil)
		a.addDiag(LevelError, "serve", err.Error())
		mygo.Dialog.Error("预览服务启动失败", err.Error())
		a.menusDo(func(m *MenuSet) { m.SetServing(false) })
		a.sm.Transition(StateServing, StateIdle)
		return
	}
	withLock(&a.mu, func() { a.rt, a.adminAuthRequired = rt, rt.AdminAuthRequired(); a.cfg.AddRecentSite(site) })
	a.logErr("save-config", Save(filepath.Join(a.cfgDir, "config.json"), a.cfg))
	a.menusDo(func(m *MenuSet) {
		m.SetServing(true)
		_ = m.RefreshRecents(a, a.cfg.RecentSites, a.adminAuthRequired)
		m.SetDiagCount(len(a.diag.Snapshot()))
	})
	a.openWindow(true)
}
func adminOrigin(adminURL string) []string {
	if u, err := url.Parse(adminURL); err == nil && u.Host != "" {
		return []string{u.Scheme + "://" + u.Host}
	}
	return nil
}
func (a *App) openWindow(recreate bool) {
	if old := a.window(); old != nil {
		if !recreate {
			return
		}
		old.Close()
	}
	var origins []string
	adminURL := ""
	if rt := a.runtime(); rt != nil {
		adminURL, origins = rt.AdminURL(), adminOrigin(rt.AdminURL())
	}
	newWin := mygo.NewWindow(mygo.WindowOptions{Title: "huan", Width: 1280, Height: 800, Page: mygo.PageOptions{TrustedOrigins: origins}})
	storeLocked(&a.mu, &a.win, newWin)
	newWin.OnClosed(func() {
		withLock(&a.mu, func() {
			if a.win == newWin {
				a.win = nil
			}
		})
	})
	if adminURL != "" {
		a.logErr("load-admin", newWin.Page().LoadURL(adminURL))
	}
}
func (a *App) ShowWindow() { a.openWindow(false) }
func (a *App) ToggleServe() {
	goDo(func() {
		if rt := a.runtime(); rt != nil && rt.Running() {
			if a.sm.Transition(StateServing, StateIdle) {
				if err := rt.Stop(5 * time.Second); err != nil {
					mygo.Dialog.Error("停止失败", err.Error())
				}
				a.setServingUI(false)
			}
		} else if site := a.currentSourceDir(); site != "" {
			a.startAndServe(site)
		} else {
			a.ChooseSite()
		}
	})
}
func (a *App) Rebuild() {
	goDo(func() {
		rt := a.runtime()
		if rt == nil || !rt.Running() || !a.sm.Transition(StateServing, StateBuilding) {
			mygo.Dialog.Error("无法构建", "预览服务未运行，请先选择站点")
			return
		}
		a.menusDo(func(m *MenuSet) { m.SetBuilding(true) })
		outDir := filepath.Join(rt.SourceDir(), rt.Config().PublishDir)
		onPW, onCW := a.pluginWarnHandlers("build")
		err := BuildSiteTo(rt.SourceDir(), outDir, a.logPoint("build"), onPW, onCW)
		a.sm.Transition(StateBuilding, StateServing)
		a.menusDo(func(m *MenuSet) { m.SetBuilding(false) })
		if err != nil {
			a.log.LogError("build", err, map[string]any{"out": outDir})
			a.notify("", "构建失败", err.Error())
		} else {
			a.notify("", "构建完成", "输出目录："+outDir)
		}
	})
}
func (a *App) CopyAdminToken() {
	goDo(func() {
		if rt := a.runtime(); rt != nil && rt.Token() != "" {
			mygo.Clipboard.WriteText(rt.Token())
			a.notify("", "已复制管理 Token", "请粘贴到管理界面的认证提示中")
		} else {
			mygo.Dialog.Error("预览服务未运行", "启动预览服务后再复制管理 Token")
		}
	})
}
func (a *App) OpenSiteFolder() {
	if dir := a.currentSourceDir(); dir != "" {
		mygo.Shell.ShowItemInFolder(dir)
	}
}
func (a *App) OpenSiteInBrowser() {
	if rt := a.runtime(); rt != nil && rt.SiteURL() != "" {
		mygo.Shell.OpenExternal(rt.SiteURL())
	}
}
func (a *App) OpenLogs() {
	if a.logDir != "" {
		mygo.Shell.ShowItemInFolder(a.logDir)
	}
}
func (a *App) SwitchSite(path string) {
	goDo(func() {
		if err := ValidateSite(path); err != nil {
			mygo.Dialog.Error("站点不可用", err.Error())
		} else {
			a.startAndServe(path)
		}
	})
}
func (a *App) ChooseSite() {
	goDo(func() {
		if site, ok := a.pickSiteDialog(); ok {
			a.startAndServe(site)
		}
	})
}
func (a *App) Quit() {
	goDo(func() {
		if rt := a.runtime(); rt != nil {
			_ = rt.Stop(5 * time.Second)
		}
		mygo.App.Quit()
	})
}
func (a *App) ShowDiagnostics() {
	title, detail := diagSummary(a.diag.Snapshot())
	dt := map[bool]mygo.MessageType{false: mygo.MessageNone, true: mygo.MessageError}[a.diag.HasErrors()]
	_, err := mygo.Dialog.Message(mygo.MessageOptions{Type: dt, Title: "启动诊断", Message: title, Detail: detail})
	a.logErr("show-diagnostics", err)
}
func (a *App) reportStartupDiag() {
	items := a.diag.Snapshot()
	a.menusDo(func(m *MenuSet) { m.SetDiagCount(len(items)) })
	if len(items) == 0 {
		return
	}
	errs, warns := 0, 0
	for _, it := range items {
		if it.Level == LevelError {
			errs++
		} else {
			warns++
		}
	}
	a.notify(notifStartupDiag, notifyTitle(errs, warns), truncMsg(fmt.Sprintf("%s: %s", items[0].Component, items[0].Message), 100)+"（点击通知查看详情）")
}

func NewServeRuntime(opts ServeOptions) *ServeRuntime {
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	if opts.Logger == nil {
		opts.Logger = observability.NewLogger("")
	}
	return &ServeRuntime{opts: opts, logf: opts.Logf, log: opts.Logger, adminAuthRequired: true}
}
func (r *ServeRuntime) Config() *config.Config  { return loadLocked(&r.mu, &r.cfg) }
func (r *ServeRuntime) AdminURL() string        { return loadLocked(&r.mu, &r.adminURL) }
func (r *ServeRuntime) SiteURL() string         { return loadLocked(&r.mu, &r.siteURL) }
func (r *ServeRuntime) SourceDir() string       { return r.opts.SourceDir }
func (r *ServeRuntime) Running() bool           { return loadLocked(&r.mu, &r.running) }
func (r *ServeRuntime) Token() string           { return loadLocked(&r.mu, &r.token) }
func (r *ServeRuntime) AdminAuthRequired() bool { return loadLocked(&r.mu, &r.adminAuthRequired) }

func pickFreePort() (string, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", fmt.Errorf("pick free port: %w", err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	return fmt.Sprintf("%d", port), nil
}
func (r *ServeRuntime) Start() (string, error) {
	r.mu.Lock()
	if r.running {
		u := r.adminURL
		r.mu.Unlock()
		return u, nil
	}
	if r.starting {
		r.mu.Unlock()
		return "", fmt.Errorf("start already in progress")
	}
	r.starting = true
	r.mu.Unlock()
	defer storeLocked(&r.mu, &r.starting, false)

	cfg, err := config.Load(r.opts.SourceDir)
	if err != nil {
		return "", fmt.Errorf("load config: %w", err)
	}
	requireToken := cfg.Admin.RequireTokenEnabled()
	storeLocked(&r.mu, &r.adminAuthRequired, requireToken)
	token, _, err := admin.ResolveOrGenerateToken("127.0.0.1", requireToken, false)
	if err != nil {
		return "", err
	}
	port, err := pickFreePort()
	if err != nil {
		return "", err
	}
	devBaseURL := "http://127.0.0.1:" + port + "/"
	tmpDir, err := os.MkdirTemp("", "huan-desktop-*")
	if err != nil {
		return "", fmt.Errorf("mkdtemp: %w", err)
	}
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.RemoveAll(tmpDir)
		}
	}()
	reg, themeMgr, err := initRegistryAndTheme(cfg, r.opts.SourceDir, r.logf, r.opts.OnPluginWarnings, r.opts.OnConfigWarnings)
	if err != nil {
		return "", err
	}
	buildOpts := build.Options{
		Timings: build.NewTimings(), MarkdownCache: build.NewMarkdownCache(devMarkdownCacheBytes),
		ParseCache: content.NewParseCache(devMarkdownCacheBytes), SourceDir: r.opts.SourceDir, OutputDir: tmpDir,
		InjectLiveReload: true, LiveReloadURL: "ws://127.0.0.1:" + port + "/livereload", BaseURLOverride: devBaseURL,
		Logf: r.logf, PluginRegistry: reg, ThemeManager: themeMgr,
	}
	if err := runSiteBuild(cfg, buildOpts, reg); err != nil {
		return "", fmt.Errorf("initial build: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	var swapper build.BuildDirSwapper
	nextDir, hub := tmpDir+".next", dev.NewHub()
	queue := dev.NewRebuildQueue(func(paths []string) {
		if !dev.MarkdownOnlyChanges(r.opts.SourceDir, paths) {
			buildOpts.MarkdownCache.Clear()
		}
		_ = os.RemoveAll(nextDir)
		opts := buildOpts
		opts.OutputDir, opts.Timings = nextDir, build.NewTimings()
		if rebuildErr := runSiteBuild(cfg, opts, reg); rebuildErr == nil && swapper.Swap(tmpDir, nextDir) == nil {
			hub.BroadcastReload()
		} else {
			if rebuildErr == nil {
				rebuildErr = fmt.Errorf("directory swap failed")
			}
			_ = os.RemoveAll(nextDir)
			hub.BroadcastAlert(fmt.Sprintf("huan rebuild error: %v", rebuildErr))
			if r.OnRebuildFailed != nil {
				r.OnRebuildFailed(rebuildErr)
			}
		}
	})
	wOpts := dev.WatcherOptions{SourceDir: r.opts.SourceDir, Debounce: 400 * time.Millisecond, OnChanges: queue.Submit, Logf: r.logf}
	if dir := filepath.Clean(cfg.PublishDir); dir != "" && dir != "." && !filepath.IsAbs(dir) {
		wOpts.IgnoreDirs = append(wOpts.IgnoreDirs, dir)
	}
	watcher, err := dev.NewWatcher(wOpts)
	if err != nil {
		cancel()
		queue.Close()
		return "", fmt.Errorf("watcher: %w", err)
	}
	cleanupTmp = false
	wg.Go(func() { _ = watcher.Run(ctx) })
	adminPluginMgr := plugin.NewLifecycleManager(reg, plugin.NewLoader(plugin.DirFromSource(r.opts.SourceDir)), eventbus.NewChannelBus())
	adminPluginMgr.OnWarnings = r.opts.OnPluginWarnings
	adminHandler := admin.NewHandler(admin.HandlerOptions{
		Cfg: cfg, SourceDir: r.opts.SourceDir, Rebuild: func() { queue.Submit(nil) }, ServeURL: devBaseURL, BindAddr: "127.0.0.1",
		Token: token, RequireToken: requireToken, MemoryDir: filepath.Join(r.opts.SourceDir, "memory", "daily"),
		PluginManager: adminPluginMgr, ThemeManager: themeMgr,
	})
	srv := dev.New(dev.ServerOptions{OutputDir: tmpDir, Bind: "127.0.0.1", Port: port, Hub: hub, AdminHandler: adminHandler, Logf: r.logf})
	done, adminURL := make(chan struct{}), devBaseURL+"admin/"
	withLock(&r.mu, func() {
		r.cancel, r.done, r.cfg, r.adminURL, r.siteURL, r.token = cancel, done, cfg, adminURL, devBaseURL, token
	})
	go func() {
		defer close(done)
		defer func() {
			if rec := recover(); rec != nil {
				storeLocked(&r.mu, &r.running, false)
				if r.OnServeExited != nil {
					r.OnServeExited(fmt.Errorf("serve panic: %v", rec))
				}
				cancel()
			}
		}()
		err := srv.Run(ctx)
		wg.Wait()
		queue.Close()
		queue.Wait()
		swapper.Wait()
		_ = os.RemoveAll(tmpDir)
		_ = os.RemoveAll(nextDir)
		var wasRunning bool
		withLock(&r.mu, func() { wasRunning, r.running = r.running, false })
		if wasRunning && r.OnServeExited != nil {
			r.OnServeExited(err)
		}
	}()
	for probe, deadline := (&http.Client{Timeout: 2 * time.Second}), time.Now().Add(10*time.Second); ; time.Sleep(100 * time.Millisecond) {
		if resp, err := probe.Get(devBaseURL); err == nil {
			_ = resp.Body.Close()
			break
		} else if time.Now().After(deadline) {
			cancel()
			<-done
			return "", fmt.Errorf("server did not become ready: %w", err)
		}
	}
	storeLocked(&r.mu, &r.running, true)
	return adminURL, nil
}
func (r *ServeRuntime) Stop(timeout time.Duration) error {
	var cancel context.CancelFunc
	var done chan struct{}
	var running bool
	withLock(&r.mu, func() { cancel, done, running = r.cancel, r.done, r.running })
	if !running {
		return nil
	}
	cancel()
	select {
	case <-done:
	case <-time.After(timeout):
		return fmt.Errorf("serve stop timed out after %v", timeout)
	}
	withLock(&r.mu, func() { r.cancel, r.done, r.cfg, r.adminURL, r.siteURL, r.token = nil, nil, nil, "", "", "" })
	return nil
}
