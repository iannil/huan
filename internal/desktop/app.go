package desktop

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/egoist/mygo"
	"github.com/iannil/huan/internal/observability"
	"github.com/iannil/huan/internal/plugin"
)

// App wires the MyGo lifecycle, serve runtime, menus, and persistence.
type App struct {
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

// Run starts the desktop app and blocks until it quits.
func Run() error {
	app := &App{adminAuthRequired: true, sm: NewMachine(), diag: NewDiagnostics()}
	if dir, err := DefaultConfigDir(); err == nil {
		app.logDir = filepath.Join(dir, "logs")
		_ = os.MkdirAll(app.logDir, 0o755)
		if f, err := os.OpenFile(filepath.Join(app.logDir, "desktop.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
			app.log = observability.NewLoggerWithWriter("", io.MultiWriter(f, os.Stderr))
		}
	}
	if app.log == nil {
		app.log = observability.NewLogger("")
	}
	cfgPath, err := ConfigPath()
	if err != nil {
		return err
	}
	app.cfgDir = filepath.Dir(cfgPath)
	if app.cfg, err = LoadOrDefault(cfgPath); err != nil {
		return err
	}
	mygo.Bind(DesktopBindings{app: app})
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
	if !mygo.NotificationsSupported() {
		return
	}
	if err := mygo.NewNotification(mygo.NotificationOptions{ID: id, Title: title, Body: body}).Show(); err != nil && !errors.Is(err, mygo.ErrNotificationsDenied) {
		a.log.LogError("notify", err, nil)
	}
}

func (a *App) addDiag(level DiagLevel, component, msg string) {
	a.diag.Add(level, component, msg)
	a.log.Log("diag", observability.EventPoint, map[string]any{"component": component, "msg": msg})
}

func (a *App) pluginWarnHandlers(component string) (func([]plugin.LoadWarning), func([]string)) {
	return func(ws []plugin.LoadWarning) {
			for _, w := range ws {
				a.addDiag(LevelWarn, component, fmt.Sprintf("%s: %v", w.Name, w.Err))
			}
			a.refreshDiagMenu()
		}, func(ws []string) {
			for _, w := range ws {
				a.addDiag(LevelWarn, component, w)
			}
			a.refreshDiagMenu()
		}
}

func (a *App) setServingUI(serving bool) {
	a.menusDo(func(m *MenuSet) { m.SetServing(serving) })
	if !serving {
		a.showOffline()
	}
}

func (a *App) onReady() {
	if err := mygo.App.Dock.SetIcon(iconPNG); err != nil {
		a.log.LogError("dock-icon", err, nil)
	}
	mygo.App.OnNotificationClick(func(id string) {
		if id == notifStartupDiag {
			a.ShowDiagnostics()
		}
	})
	menus, err := BuildTray(a, a.cfg.RecentSites, a.adminAuthRequired)
	if err != nil {
		a.log.LogError("tray", err, nil)
	}
	a.mu.Lock()
	a.menus = menus
	a.mu.Unlock()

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
			a.log.Log("onReady", observability.EventBranch, map[string]any{"branch": "no-site-selected"})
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
		if err != nil {
			a.log.LogError("pick-site", err, nil)
			return "", false
		}
		if len(paths) == 0 || paths[0] == "" {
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
	startLog, startTime := a.log.LogFunctionStart("start-serve", map[string]any{"site": site}), time.Now()

	if a.sm.Current() == StateError {
		a.sm.Transition(StateError, StateIdle)
	}
	cur := a.sm.Current()
	claimed := (cur == StateIdle && a.sm.Transition(StateIdle, StateServing)) ||
		((cur == StateServing || cur == StateBuilding) && a.sm.Transition(cur, StateIdle) && a.sm.Transition(StateIdle, StateServing))
	if !claimed {
		a.log.Log("start-serve", observability.EventBranch, map[string]any{"branch": "state-gate-lost", "current": a.sm.Current().String(), "site": site})
		return
	}

	a.mu.Lock()
	old := a.rt
	a.rt = nil
	a.mu.Unlock()
	if old != nil {
		_ = old.Stop(5 * time.Second)
	}

	onPluginWarn, onConfigWarn := a.pluginWarnHandlers("plugin")
	rt := NewServeRuntime(ServeOptions{
		SourceDir: site, Logger: a.log, OnPluginWarnings: onPluginWarn, OnConfigWarnings: onConfigWarn,
		Logf: func(format string, args ...any) {
			a.log.Log("serve", observability.EventPoint, map[string]any{"msg": fmt.Sprintf(format, args...)})
		},
	})
	rt.OnServeExited = func(err error) {
		if a.runtime() != rt {
			a.log.Log("serve-exited", observability.EventBranch, map[string]any{"branch": "stale-exit-skipped"})
			return
		}
		switch {
		case a.sm.Transition(StateServing, StateIdle):
		case a.sm.Transition(StateBuilding, StateIdle):
			a.log.Log("serve-exited", observability.EventBranch, map[string]any{"branch": "serve-exited-during-building"})
		default:
			a.log.Log("serve-exited", observability.EventBranch, map[string]any{"branch": "unexpected-state-skip", "current": a.sm.Current().String()})
			return
		}
		if err != nil && !errors.Is(err, context.Canceled) {
			a.log.LogError("serve-exited", err, nil)
			a.diag.Add(LevelError, "serve", err.Error())
			a.refreshDiagMenu()
			a.notify("", "huan 预览服务已停止", "可通过托盘菜单重新启动")
		}
		a.setServingUI(false)
	}
	rt.OnRebuildFailed = func(err error) {
		a.diag.Add(LevelError, "build", err.Error())
		a.refreshDiagMenu()
		a.notify("", "重建失败", err.Error())
	}

	adminURL, err := rt.Start()
	if err != nil {
		a.log.LogError(startLog, err, nil)
		a.addDiag(LevelError, "serve", err.Error())
		a.refreshDiagMenu()
		mygo.Dialog.Error("预览服务启动失败", err.Error())
		a.menusDo(func(m *MenuSet) { m.SetServing(false) })
		a.sm.Transition(StateServing, StateIdle)
		return
	}

	a.mu.Lock()
	a.rt, a.adminAuthRequired = rt, rt.AdminAuthRequired()
	a.cfg.AddRecentSite(site)
	a.mu.Unlock()
	if err := Save(filepath.Join(a.cfgDir, "config.json"), a.cfg); err != nil {
		a.log.LogError("save-config", err, nil)
	}
	a.menusDo(func(m *MenuSet) {
		m.SetServing(true)
		_ = m.RefreshRecents(a, a.cfg.RecentSites, a.adminAuthRequired)
	})
	a.refreshDiagMenu()
	a.log.LogFunctionEnd(startLog, time.Since(startTime), map[string]any{"admin_url": adminURL})
	a.openWindow(true)
}

func adminOrigin(adminURL string) []string {
	u, err := url.Parse(adminURL)
	if err != nil || u.Host == "" {
		return nil
	}
	return []string{u.Scheme + "://" + u.Host}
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
		adminURL = rt.AdminURL()
		origins = adminOrigin(adminURL)
	}
	newWin := mygo.NewWindow(mygo.WindowOptions{Title: "huan", Width: 1280, Height: 800, Page: mygo.PageOptions{TrustedOrigins: origins}})
	a.mu.Lock()
	a.win = newWin
	a.mu.Unlock()
	newWin.OnClosed(func() {
		a.mu.Lock()
		if a.win == newWin {
			a.win = nil
		}
		a.mu.Unlock()
	})
	if adminURL != "" {
		if err := newWin.Page().LoadURL(adminURL); err != nil {
			a.log.LogError("load-admin", err, nil)
		}
	}
}

func (a *App) showOffline() {
	if win := a.window(); win != nil {
		win.Page().LoadHTML(`<!DOCTYPE html><html lang="zh"><head><meta charset="utf-8"><title>huan</title></head><body style="font-family:-apple-system,sans-serif;display:grid;place-items:center;height:100vh;margin:0"><div style="text-align:center"><h1>预览服务已停止</h1><p>通过菜单栏托盘图标可重新启动预览服务。</p></div></body></html>`, "")
	}
}

// ShowWindow implements Controller to open the admin window.
func (a *App) ShowWindow() { a.openWindow(false) }

// ToggleServe starts or stops the in-process preview server.
func (a *App) ToggleServe() {
	go func() {
		if rt := a.runtime(); rt != nil && rt.Running() {
			if !a.sm.Transition(StateServing, StateIdle) {
				a.log.Log("toggle-serve", observability.EventBranch, map[string]any{"branch": "state-gate-lost", "current": a.sm.Current().String()})
				return
			}
			if err := rt.Stop(5 * time.Second); err != nil {
				mygo.Dialog.Error("停止失败", err.Error())
			}
			a.setServingUI(false)
			return
		}
		if site := a.currentSourceDir(); site != "" {
			a.startAndServe(site)
		} else {
			a.ChooseSite()
		}
	}()
}

// Rebuild runs a one-click production build of the active site.
func (a *App) Rebuild() {
	go func() {
		rt := a.runtime()
		if rt == nil || !rt.Running() || !a.sm.Transition(StateServing, StateBuilding) {
			mygo.Dialog.Error("无法构建", "预览服务未运行，请先选择站点")
			return
		}
		a.menusDo(func(m *MenuSet) { m.SetBuilding(true) })
		outDir := filepath.Join(rt.SourceDir(), rt.Config().PublishDir)
		onPluginWarn, onConfigWarn := a.pluginWarnHandlers("build")
		err := BuildSiteTo(rt.SourceDir(), outDir, func(format string, args ...any) {
			a.log.Log("build", observability.EventPoint, map[string]any{"msg": fmt.Sprintf(format, args...)})
		}, onPluginWarn, onConfigWarn)
		if !a.sm.Transition(StateBuilding, StateServing) {
			a.log.Log("build", observability.EventBranch, map[string]any{"branch": "build-return-transition-lost", "current": a.sm.Current().String()})
		}
		a.menusDo(func(m *MenuSet) { m.SetBuilding(false) })
		if err != nil {
			a.log.LogError("build", err, map[string]any{"out": outDir})
			a.notify("", "构建失败", err.Error())
			return
		}
		a.notify("", "构建完成", "输出目录："+outDir)
	}()
}

// CopyAdminToken copies the active session's admin API token to the clipboard.
func (a *App) CopyAdminToken() {
	go func() {
		token := ""
		if rt := a.runtime(); rt != nil {
			token = rt.Token()
		}
		if token == "" {
			mygo.Dialog.Error("预览服务未运行", "启动预览服务后再复制管理 Token")
			return
		}
		mygo.Clipboard.WriteText(token)
		a.notify("", "已复制管理 Token", "请粘贴到管理界面的认证提示中")
	}()
}

// OpenSiteFolder reveals the active site directory in Finder.
func (a *App) OpenSiteFolder() {
	if dir := a.currentSourceDir(); dir != "" {
		mygo.Shell.ShowItemInFolder(dir)
	}
}

// OpenSiteInBrowser opens the active site URL in the default browser.
func (a *App) OpenSiteInBrowser() {
	if rt := a.runtime(); rt != nil && rt.SiteURL() != "" {
		mygo.Shell.OpenExternal(rt.SiteURL())
	}
}

// SwitchSite validates path and switches the preview server to it.
func (a *App) SwitchSite(path string) {
	go func() {
		if err := ValidateSite(path); err != nil {
			mygo.Dialog.Error("站点不可用", err.Error())
			return
		}
		a.startAndServe(path)
	}()
}

// ChooseSite opens a directory picker and switches to the chosen site.
func (a *App) ChooseSite() {
	go func() {
		if site, ok := a.pickSiteDialog(); ok {
			a.startAndServe(site)
		}
	}()
}

// OpenLogs reveals the desktop log directory in Finder.
func (a *App) OpenLogs() {
	if a.logDir != "" {
		mygo.Shell.ShowItemInFolder(a.logDir)
	}
}

// Quit stops the server and exits the desktop app.
func (a *App) Quit() {
	go func() {
		if rt := a.runtime(); rt != nil {
			_ = rt.Stop(5 * time.Second)
		}
		mygo.App.Quit()
	}()
}

// ShowDiagnostics opens the startup diagnostics dialog.
func (a *App) ShowDiagnostics() {
	title, detail := diagSummary(a.diag.Snapshot())
	dialogType := mygo.MessageNone
	if a.diag.HasErrors() {
		dialogType = mygo.MessageError
	}
	if _, err := mygo.Dialog.Message(mygo.MessageOptions{Type: dialogType, Title: "启动诊断", Message: title, Detail: detail}); err != nil {
		a.log.LogError("show-diagnostics", err, nil)
	}
}

func (a *App) reportStartupDiag() {
	items := a.diag.Snapshot()
	a.refreshDiagMenu()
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
	a.log.Log("startup-diag", observability.EventBranch, map[string]any{"errors": errs, "warnings": warns})
	a.notify(notifStartupDiag, notifyTitle(errs, warns),
		truncMsg(fmt.Sprintf("%s: %s", items[0].Component, items[0].Message), 100)+"（点击通知查看详情）")
}

func (a *App) refreshDiagMenu() {
	if a.diag != nil {
		a.menusDo(func(m *MenuSet) { m.SetDiagCount(len(a.diag.Snapshot())) })
	}
}

var _ Controller = (*App)(nil)
