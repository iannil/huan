package desktop

import (
	"fmt"

	"github.com/egoist/mygo"
)

// Controller abstracts the app-level actions triggered by desktop menus.
type Controller interface {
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

const (
	itemToggleServe = "toggle-serve"
	itemRebuild     = "rebuild"
	itemCopyToken   = "copy-token"
	itemDiag        = "startup-diag"
)

func menuBtn(label, id string, fn func()) *mygo.MenuItem {
	return &mygo.MenuItem{Label: label, ID: id, Click: func(*mygo.MenuItem, *mygo.Window) { fn() }}
}

func commonSiteItems(c Controller, adminAuthRequired bool) []*mygo.MenuItem {
	items := []*mygo.MenuItem{
		menuBtn("打开预览窗口", "show-window", c.ShowWindow),
		menuBtn("启动/停止预览服务", itemToggleServe, c.ToggleServe),
		menuBtn("一键构建站点", itemRebuild, c.Rebuild),
	}
	if adminAuthRequired {
		items = append(items, menuBtn("复制管理 Token", itemCopyToken, c.CopyAdminToken))
	}
	return append(items,
		menuBtn(diagMenuLabel(0), itemDiag, c.ShowDiagnostics), mygo.Separator(),
		menuBtn("打开站点目录", "open-folder", c.OpenSiteFolder),
		menuBtn("在浏览器打开站点", "open-browser", c.OpenSiteInBrowser),
	)
}

// BuildTrayMenu assembles the tray menu with recent site paths.
func BuildTrayMenu(c Controller, recents []string, adminAuthRequired bool) *mygo.Menu {
	items := append(commonSiteItems(c, adminAuthRequired), menuBtn("打开日志目录", "open-logs", c.OpenLogs), mygo.Separator())
	if len(recents) > 0 {
		subs := make([]*mygo.MenuItem, 0, len(recents)+1)
		for _, p := range recents {
			p := p
			subs = append(subs, menuBtn(p, "", func() { c.SwitchSite(p) }))
		}
		subs = append(subs, menuBtn("选择其他目录…", "choose-site", c.ChooseSite))
		items = append(items, &mygo.MenuItem{Label: "切换站点", Type: mygo.MenuItemSubmenu, Submenu: subs})
	} else {
		items = append(items, menuBtn("选择站点目录…", "choose-site", c.ChooseSite))
	}
	return mygo.NewMenu(append(items, mygo.Separator(), menuBtn("退出 huan", "quit", c.Quit)))
}

// BuildAppMenu assembles the macOS application menu.
func BuildAppMenu(c Controller, adminAuthRequired bool) *mygo.Menu {
	return mygo.NewMenu([]*mygo.MenuItem{
		{Role: mygo.RoleAppMenu},
		{Label: "站点", Submenu: commonSiteItems(c, adminAuthRequired)},
		{Role: mygo.RoleClose},
		{Role: mygo.RoleQuit},
	})
}

// MenuSet holds the live tray and application menus.
type MenuSet struct {
	Tray     *mygo.Tray
	AppMenu  *mygo.Menu
	TrayMenu *mygo.Menu
}

// BuildTray creates the tray icon and installs the tray and app menus.
func BuildTray(c Controller, recents []string, adminAuthRequired bool) (*MenuSet, error) {
	trayMenu := BuildTrayMenu(c, recents, adminAuthRequired)
	tray, err := mygo.NewTray(mygo.TrayOptions{Icon: trayPNG, IconIsTemplate: true, ToolTip: "huan", Menu: trayMenu})
	if err != nil {
		return nil, err
	}
	appMenu := BuildAppMenu(c, adminAuthRequired)
	mygo.App.SetMenu(appMenu)
	tray.OnClick(func() { c.ShowWindow() })
	return &MenuSet{Tray: tray, AppMenu: appMenu, TrayMenu: trayMenu}, nil
}

// SetServing updates the serve toggle label in place.
func (m *MenuSet) SetServing(serving bool) {
	label := "启动预览服务"
	if serving {
		label = "停止预览服务"
	}
	if item := m.TrayMenu.ItemByID(itemToggleServe); item != nil {
		item.SetLabel(label)
	}
}

// SetBuilding disables the build item while a build is in flight.
func (m *MenuSet) SetBuilding(building bool) {
	if item := m.TrayMenu.ItemByID(itemRebuild); item != nil {
		item.SetEnabled(!building)
	}
}

func diagMenuLabel(n int) string {
	if n <= 0 {
		return "启动诊断…"
	}
	return fmt.Sprintf("启动诊断（%d 个问题）…", n)
}

// SetDiagCount updates the startup-diagnostics item label in both menus.
func (m *MenuSet) SetDiagCount(n int) {
	label := diagMenuLabel(n)
	for _, menu := range []*mygo.Menu{m.TrayMenu, m.AppMenu} {
		if item := menu.ItemByID(itemDiag); item != nil {
			item.SetLabel(label)
		}
	}
}

// RefreshRecents rebuilds both live menus when recents or auth requirements change.
func (m *MenuSet) RefreshRecents(c Controller, recents []string, adminAuthRequired bool) error {
	m.TrayMenu = BuildTrayMenu(c, recents, adminAuthRequired)
	m.Tray.SetMenu(m.TrayMenu)
	m.AppMenu = BuildAppMenu(c, adminAuthRequired)
	mygo.App.SetMenu(m.AppMenu)
	return nil
}
