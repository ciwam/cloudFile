// 右键菜单：本地/云端行菜单、空白处菜单、菜单样式与选中改写。
package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"github.com/wangs/cloudFile/app/icons"
	"github.com/wangs/cloudFile/transfer"
	"github.com/wangs/cloudFile/vfs"
)

type closurePane struct {
	p *pane
	e vfs.Info
}

// chosenEntries 返回当前多选的条目（按表格顺序）。选中集合为空或只有

func (a *App) menuLook(c *ui.Context) ui.PopoverMenuOptions {
	t := c.Theme()
	return ui.PopoverMenuOptions{
		Panel: func(panel ui.Element) {
			panel.Background(t.Background).Border(1, t.Border).Radius(12).
				Padding(4).NoShadow().Shadow(0, 10, 34, 0, ui.RGBA(0, 0, 0, 0.22))
		},
		Item: func(item ui.Element) {
			item.Radius(8).Padding(4, 10)
		},
	}
}

// rowContextMenu 给行单元格挂右键菜单。本地栏：上传/上传并删本地/
// 在 Finder 中显示/移到废纸篓/显示简介；云端栏：下载/重命名/删除/
// 详细信息。多选（Cmd 点击、Shift 点击）时批量操作。
func (a *App) rowContextMenu(c *ui.Context, cell ui.Element, p *pane, e vfs.Info) {
	if p.side == "local" {
		cell.PopoverMenu(func(m *ui.Menu) { a.rowMenu(c, closurePane{p, e}, m) }, a.menuLook(c))
	} else {
		cell.PopoverMenu(func(m *ui.Menu) { a.cloudRowMenu(c, closurePane{p, e}, m) }, a.menuLook(c))
	}
}

// rowMenu 本地栏行右键菜单（菜单打开时才跑，多选时批量）。
func (a *App) rowMenu(c *ui.Context, rp closurePane, m *ui.Menu) {
	p, e := rp.p, rp.e
	a.retargetMenu(p, e)
	es := p.chosenEntries(p.entries)
	names := entryNames(es)
	item := func(label string, fn func()) *ui.MenuItem {
		it := m.Item(label)
		if it.Chosen() {
			logf("[menu] chosen %q for %v", label, names)
			fn()
		}
		return it
	}
	item("上传到云端", func() {
		var ps []string
		for _, e := range es {
			ps = append(ps, localPath(e.Path))
		}
		a.planUpload(ps, a.cloud.cwd, 0, false)
	}).Icon(icons.MenuUpload)
	item("上传并删本地", func() {
		// 走批次：全成功才删本地副本，完成后云端/本地栏各自刷新
		//（uploadAndDeleteAwait 实现等待与刷新，确认对话框路径共用）
		batch := a.tq.NextBatchID()
		var ps []string
		for _, e := range es {
			ps = append(ps, localPath(e.Path))
		}
		a.planUpload(ps, a.cloud.cwd, batch, true)
	}).Icon(icons.MenuUpload)
	m.Separator()
	item("在 Finder 中显示", func() {
		if len(es) > 0 {
			mygo.Shell.OpenPath(filepath.Dir(localPath(es[0].Path)))
		}
	}).Icon(icons.MenuFinder)
	item("复制文件名", func() {
		ns := make([]string, len(es))
		for i, e := range es {
			ns[i] = e.Name
		}
		c.WriteClipboard(strings.Join(ns, "\n"))
	}).Icon(icons.MenuEdit)
	if len(es) == 1 {
		item("重命名…", func() { a.renameMode, a.renameSide, a.renameName = true, "local", es[0].Name }).Icon(icons.MenuEdit)
	}
	item("移到废纸篓", func() {
		// 配置 ConfirmDelete 开启（默认）时先确认；关闭则直接删
		if a.cfg.ConfirmDelete {
			a.deleteLocalPaths = append([]vfs.Info{}, es...)
			a.confirmDeleteLocal = true
			return
		}
		a.trashLocalEntries(es)
	}).Icon(icons.MenuTrash).Danger()
	m.Separator()
	item("显示简介", func() {
		e := es[len(es)-1]
		side := "local"
		a.win.Update(func() { a.infoEntry, a.infoSide = &e, side; a.showInfo = true })
	}).Icon(icons.MenuInfo)
}

// cloudRowMenu 云端栏行右键菜单（多选时批量；重命名/详细信息只在单选时给）。
func (a *App) cloudRowMenu(c *ui.Context, rp closurePane, m *ui.Menu) {
	p, e := rp.p, rp.e
	a.retargetMenu(p, e)
	es := p.chosenEntries(p.entries)
	names := entryNames(es)
	item := func(label string, fn func()) *ui.MenuItem {
		it := m.Item(label)
		if it.Chosen() {
			logf("[menu] chosen %q for %v", label, names)
			fn()
		}
		return it
	}
	item("下载", func() {
		for _, e := range es {
			a.migratePaths = append(a.migratePaths, e.Path)
		}
		// 目标每次打开都回到默认（左侧当前目录），自选路径草稿清空
		a.migrateCustom = false
		a.migrateCustomDir = ""
		a.confirmMigrate = true
	}).Icon(icons.MenuDownload)
	item("复制文件名", func() {
		ns := make([]string, len(es))
		for i, e := range es {
			ns[i] = e.Name
		}
		c.WriteClipboard(strings.Join(ns, "\n"))
	}).Icon(icons.MenuEdit)
	m.Separator()
	if len(es) == 1 {
		item("重命名…", func() { a.renameMode, a.renameSide, a.renameName = true, "cloud", es[0].Name }).Icon(icons.MenuEdit)
	}
	item("删除", func() {
		// WebDAV 删除即永久丢失（无最近删除兜底），必须确认
		a.deleteCloudPaths = append([]vfs.Info{}, es...)
		a.confirmDeleteCloud = true
	}).Icon(icons.MenuTrash).Danger()
	m.Separator()
	item("详细信息", func() {
		e := es[len(es)-1]
		side := "cloud"
		a.win.Update(func() { a.infoEntry, a.infoSide = &e, side; a.showInfo = true })
	}).Icon(icons.MenuInfo)
}

// retargetMenu 右键一个未选中的行时改选它（Finder 习惯）。mygo 的
// MenuKeepsSelection 只保留已选中行的多选，未选中行要自己改选。
// 只在菜单打开的这一刻跑——不能放 build 路径，否则每帧都清空多选。
func (a *App) retargetMenu(p *pane, e vfs.Info) {
	if p.chosen.Has(e.Path) {
		return
	}
	p.chosen.Clear()
	for i, en := range p.entries {
		if en.Path == e.Path {
			p.selected, p.selPath = i, e.Path
			break
		}
	}
	p.chosen.Add(e.Path)
}

// entryNames 最多取前 3 个名字，用于菜单日志。
func entryNames(es []vfs.Info) []string {
	ns := make([]string, 0, len(es))
	for i, e := range es {
		if i == 3 {
			ns = append(ns, fmt.Sprintf("等 %d 项", len(es)))
			break
		}
		ns = append(ns, e.Name)
	}
	return ns
}

// blankMenuItems 右键空白处（未选中任何行）的菜单：按当前目录操作。
func (a *App) blankMenuItems(m *ui.Menu, p *pane) {
	// 与行菜单同款留痕：空白菜单此前无任何点击记录
	item := func(label string, fn func()) {
		if m.Item(label).Chosen() {
			logf("[menu] chosen %q blank %s cwd=%s", label, p.side, p.cwd)
			fn()
		}
	}
	if p.side == "local" {
		item("新建文件夹", func() { a.win.Update(func() { a.newDir, a.newDirSide, a.newDirName = true, "local", "" }) })
		item("上传文件到云端", func() { a.pickAndUpload(false, false) })
		item("上传文件夹到云端", func() { a.pickAndUpload(true, false) })
		item("上传并删本地…", func() { a.pickAndUpload(false, true) })
	} else {
		item("新建文件夹", func() { a.win.Update(func() { a.newDir, a.newDirSide, a.newDirName = true, "cloud", "" }) })
		item("上传文件到当前目录", func() { a.pickAndUpload(false, false) })
	}
	m.Separator()
	if m.Item("刷新").Icon(icons.MenuRefresh).Chosen() {
		logf("[menu] chosen %q blank %s cwd=%s", "刷新", p.side, p.cwd)
		a.refreshPane(p)
		if p.side == "cloud" {
			// 同上：手动刷新强制以云端为准
			a.forceRefreshCloud(p.cwd)
		}
	}
}

// trashLocalEntry 把本地条目移入废纸篓并刷新本地栏。
func (a *App) trashLocalEntry(e vfs.Info) {
	a.trashLocalEntries([]vfs.Info{e})
}

// trashLocalEntries 批量移入废纸篓（串行避免与 Finder 竞态），完成后
// 统一刷新本地栏；任一失败在状态行汇总提示（此前逐个 goroutine 无
// 汇总，多选部分失败界面毫无提示）。
func (a *App) trashLocalEntries(es []vfs.Info) {
	a.Safego("trashLocalEntries", func() {
		var failed []string
		for _, e := range es {
			if err := transfer.TrashLocal(localPath(e.Path)); err != nil {
				logf("移到废纸篓失败 %s: %v", e.Path, err)
				failed = append(failed, e.Name)
				continue
			}
			logf("[废纸篓] %s", e.Path)
		}
		a.win.Update(func() {
			a.refreshPane(a.local)
			if len(failed) > 0 {
				msg := fmt.Sprintf("%d 个文件移到废纸篓失败（可能没有删除权限），其余已删除", len(failed))
				if len(failed) == len(es) {
					msg = "没有删除权限，文件未删除（系统设置 → 隐私与安全性 → 文件与文件夹）"
				}
				a.local.loadErr = msg
			}
		})
	})
}

// deleteCloudEntry 删除云端条目（递归）并同步缓存、刷新云端栏。
func (a *App) deleteCloudEntry(e vfs.Info) {
	a.Safego("deleteCloudEntry", func() {
		if err := a.fs.Delete(context.Background(), e.Path); err != nil {
			logf("删除失败 %s: %v", e.Path, err)
			a.win.Update(func() { a.cloud.loadErr = "删除失败: " + err.Error() })
			return
		}
		logf("[删除云端] %s 目录=%v", e.Path, e.IsDir)
		_ = a.store.Delete(context.Background(), e.Path)
		a.win.Update(func() { a.refreshPane(a.cloud) })
	})
}

// applyRename 应用重命名（renameSide 决定目标栏：云端 vfs.Rename +
// 缓存级联；本地 os.Rename），完成后刷新对应栏。
func (a *App) applyRename() {
	a.renameMode = false
	name := strings.TrimSpace(a.renameName)
	if name == "" || name == filepath.Base(a.renamePath()) {
		return
	}
	name = vfs.SafeName(name)
	switch a.renameSide {
	case "local":
		old := a.local.selPath
		if old == "" {
			return
		}
		dir := filepath.Dir(old)
		target := name
		if dir != "." {
			target = dir + "/" + name
		}
		a.Safego("renameLocal", func() {
			if err := os.Rename(localPath(old), localPath(target)); err != nil {
				logf("[重命名] 本地 %s → %s 失败: %v", old, target, err)
				a.win.Update(func() { a.local.loadErr = "重命名失败: " + err.Error() })
				return
			}
			logf("[重命名] 本地 %s → %s", old, target)
			a.win.Update(func() { a.refreshPane(a.local) })
		})
	default:
		old := a.cloud.selPath
		if old == "" {
			return
		}
		dir := old
		if i := strings.LastIndex(old, "/"); i >= 0 {
			dir = old[:i]
		} else {
			dir = "."
		}
		var target string
		if dir == "." {
			target = name
		} else {
			target = dir + "/" + name
		}
		a.Safego("renameCloud", func() {
			if err := a.fs.Rename(context.Background(), old, target); err != nil {
				logf("重命名失败 %s → %s: %v", old, target, err)
				a.win.Update(func() { a.cloud.loadErr = "重命名失败: " + err.Error() })
				return
			}
			logf("[重命名] %s → %s", old, target)
			_ = a.store.Rename(context.Background(), old, target)
			a.win.Update(func() { a.refreshPane(a.cloud) })
		})
	}
}

// renamePath 当前重命名对话框对应的原路径（预填输入框用）。
func (a *App) renamePath() string {
	if a.renameSide == "local" {
		return a.local.selPath
	}
	return a.cloud.selPath
}

// infoRow 详细信息对话框里的键值行。

// renameSelected 对最近操作栏的选中项发起就地重命名（F2）。
func (a *App) renameSelected() {
	p := a.lastPanePtr()
	if es := p.chosenEntries(p.entries); len(es) == 1 {
		a.renameMode, a.renameSide, a.renameName = true, p.side, es[0].Name
	}
}

// trashSelected 把最近操作栏的选中项移入废纸篓（Backspace/Delete），
// 走与右键菜单相同的确认路径。
func (a *App) trashSelected() {
	p := a.lastPanePtr()
	es := p.chosenEntries(p.entries)
	if len(es) == 0 {
		return
	}
	if p.side == "local" {
		if a.cfg.ConfirmDelete {
			a.deleteLocalPaths = append([]vfs.Info{}, es...)
			a.confirmDeleteLocal = true
			return
		}
		a.trashLocalEntries(es)
		return
	}
	// 云端删除即永久丢失，必须确认
	a.deleteCloudPaths = append([]vfs.Info{}, es...)
	a.confirmDeleteCloud = true
}

// lastPanePtr 最近操作栏的指针（键盘操作的作用目标）。
func (a *App) lastPanePtr() *pane {
	if a.lastPane == "cloud" {
		return a.cloud
	}
	return a.local
}

// emptyHint 空目录的引导文案。
func emptyHint(side string) string {
	if side == "cloud" {
		return "此目录为空——从左侧拖入文件或从 Finder 拖入即可上传"
	}
	return "此目录为空——从右侧拖入云端文件即可下载"
}
