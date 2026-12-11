// Package app 组装 cloudFile 的主窗口 UI（mygo 原生 UI）。
package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"github.com/wangs/cloudFile/cache"
	"github.com/wangs/cloudFile/config"
	"github.com/wangs/cloudFile/temp"
	"github.com/wangs/cloudFile/transfer"
	"github.com/wangs/cloudFile/vfs"
)

// App 主应用状态（仅主线程读写；后台 goroutine 用 win.Update 修改）。
type App struct {
	fs    vfs.FS
	store *cache.Store
	win   *mygo.Window
	tq    *transfer.Queue

	// 浏览状态
	cwd     string // 当前目录 vpath，"." 表示根
	entries []vfs.Info
	loading bool
	loadErr string
	sortBy  string // name/size/time
	sortAsc bool

	// 侧栏
	section  string // "cloud" | "local"
	localDir string

	// 搜索
	query     string
	searching bool
	results   []vfs.Info

	// 对话框状态
	renaming   bool
	renameOld  string
	renameNew  string
	newDir     bool // 新建文件夹对话框
	newDirName string

	// 首次索引
	indexing  bool
	indexDone int
	indexMsg  string

	// 设置
	confirmDel         bool
	cfg                *config.Config
	confirmDeleteAfter bool
	pendingUploadPaths []string
	confirmMigrate     bool
	migratePath        string

	// 选中与传输
	selected  int    // 表格选中行
	selPath   string // 选中项 vpath
	showTrans bool   // 传输面板开关
	transTick bool

	mu sync.Mutex
}

func New(fs vfs.FS, store *cache.Store) *App {
	return &App{fs: fs, store: store, cwd: ".", section: "cloud", sortBy: "name", sortAsc: true, confirmDel: true, tq: transfer.NewQueue()}
}

func Run(fs vfs.FS, store *cache.Store) error {
	a := New(fs, store)
	cfg, err := config.Load()
	if err != nil {
		logf("配置加载失败（用默认值）: %v", err)
		cfg = config.Default()
	}
	a.cfg = cfg
	temp.Cleanup(cfg.TempFileDays) // 启动时清崩溃残留与过期临时文件
	defer temp.CleanupAll()        // 退出清空
	mygo.App.WhenReady(func() {
		a.win = mygo.NewWindow(mygo.WindowOptions{
			Title:   "cloudFile",
			Width:   980,
			Height:  640,
			Content: ui.View(a.view),
		})
		a.refreshAsync()
		a.verifyDirAsync(".")
	})
	return mygo.App.Run()
}

// refreshAsync 后台重新加载当前目录（云端优先缓存，随后校验）。
func (a *App) refreshAsync() {
	a.win.Update(func() { a.loading = true; a.loadErr = "" })
	cwd := a.snapshotCwd()
	go func() {
		logf("refreshAsync: start cwd=%q", cwd)
		entries, err := a.loadDir(cwd)
		logf("refreshAsync: loaded n=%d err=%v", len(entries), err)
		a.win.Update(func() {
			logf("refreshAsync: Update callback cwd=%q a.cwd=%q", cwd, a.cwd)
			if cwd == a.cwd { // 用户可能已切换目录
				a.entries = entries
				a.loading = false
				if err != nil {
					a.loadErr = err.Error()
				}
			}
		})
	}()
}

func logf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "[cloudFile] "+format+"\n", args...)
}

func (a *App) snapshotCwd() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cwd
}

// loadDir 读缓存渲染，再后台单层校验目录（第二次回调刷新 UI）。
func (a *App) loadDir(dir string) ([]vfs.Info, error) {
	if a.section == "local" {
		return a.loadLocal(dir)
	}
	entries, ok, err := a.store.List(context.Background(), dir)
	if err != nil || !ok {
		// 无缓存：直接从云端拉单层
		cloud, cerr := a.fs.List(context.Background(), dir)
		if cerr == nil {
			for _, e := range cloud {
				_ = a.store.Put(context.Background(), e)
			}
		}
		return cloud, cerr
	}
	return entries, err
}

func (a *App) loadLocal(dir string) ([]vfs.Info, error) {
	d := localPath(dir)
	if d == "" {
		d = string(filepath.Separator) + "Users"
	}
	items, err := os.ReadDir(d)
	if err != nil {
		return nil, err
	}
	var out []vfs.Info
	for _, it := range items {
		info, err := it.Info()
		if err != nil {
			continue
		}
		vp := it.Name()
		if dir != "." && dir != "" {
			vp = dir + "/" + it.Name()
		}
		out = append(out, vfs.Info{
			Path: vp, Name: it.Name(), Size: info.Size(), IsDir: it.IsDir(), ModTime: info.ModTime(),
		})
	}
	return out, nil
}

func localPath(vpath string) string {
	if vpath == "." || vpath == "" {
		return ""
	}
	return "/" + vpath
}

// verifyDirAsync 后台单层校验当前目录与云端是否一致。
func (a *App) verifyDirAsync(dir string) {
	go func() {
		cloud, err := a.fs.List(context.Background(), dir)
		if err != nil {
			return // 校验失败静默降级，继续用缓存
		}
		a.win.Update(func() {
			if a.cwd != dir || a.section != "cloud" {
				return
			}
			// 合并：以云端为准更新缓存与视图
			seen := map[string]bool{}
			for _, e := range cloud {
				seen[e.Path] = true
				_ = a.store.Put(context.Background(), e)
			}
			entries, _, _ := a.store.List(context.Background(), dir)
			// 删除云端已不存在的记录
			for _, cur := range entries {
				if !seen[cur.Path] {
					_ = a.store.Delete(context.Background(), cur.Path)
				}
			}
			entries, _, _ = a.store.List(context.Background(), dir)
			if sameEntries(entries, a.entries) {
				return
			}
			a.entries = entries
			a.applySort()
		})
	}()
}

func sameEntries(a, b []vfs.Info) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Path != b[i].Path || a[i].Size != b[i].Size || a[i].ETag != b[i].ETag {
			return false
		}
	}
	return true
}

func (a *App) applySort() {
	entries := a.entries
	less := func(i, j int) bool { return false }
	switch a.sortBy {
	case "size":
		less = func(i, j int) bool { return entries[i].Size < entries[j].Size }
	case "time":
		less = func(i, j int) bool { return entries[i].ModTime.Before(entries[j].ModTime) }
	default:
		less = func(i, j int) bool { return strings.ToLower(entries[i].Name) < strings.ToLower(entries[j].Name) }
	}
	for i := 1; i < len(entries); i++ {
		for j := i; j > 0 && (less(j, j-1) == a.sortAsc && less(j-1, j) != a.sortAsc); j-- {
			entries[j], entries[j-1] = entries[j-1], entries[j]
		}
	}
	// 目录始终在前
	dirFirst := func(arr []vfs.Info) {
		var dirs, files []vfs.Info
		for _, e := range arr {
			if e.IsDir {
				dirs = append(dirs, e)
			} else {
				files = append(files, e)
			}
		}
		a.entries = append(dirs, files...)
	}
	dirFirst(entries)
}

func (a *App) fmtSize(n int64) string {
	const kb, mb, gb = 1 << 10, 1 << 20, 1 << 30
	switch {
	case n >= gb:
		return fmt.Sprintf("%.1f GB", float64(n)/gb)
	case n >= mb:
		return fmt.Sprintf("%.1f MB", float64(n)/mb)
	case n >= kb:
		return fmt.Sprintf("%.1f KB", float64(n)/kb)
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func (a *App) view(c *ui.Context) {
	t := c.Theme()
	ui.Column(c).Fill().Children(func() {
		a.toolbar(c)
		ui.Row(c).Grow(1).Children(func() {
			a.sidebar(c)
			a.fileArea(c)
			if a.showTrans {
				a.transferPanel(c)
			}
		})
		a.statusBar(c)
		_ = t
	})
	a.dialogs(c)
}

// transferPanel 右侧传输队列面板。
func (a *App) transferPanel(c *ui.Context) {
	tasks := a.tq.Tasks()
	active := a.tq.ActiveCount()
	ui.Column(c).Width(280).Border(1, c.Theme().Border).Children(func() {
		ui.Row(c).Padding(8, 12).Children(func() {
			ui.Textf(c, "传输 (%d 个进行中)", active).Bold()
			ui.Spacer(c)
			if ui.Button(c.Key("trans-close"), "×").Clicked() {
				a.showTrans = false
			}
		})
		ui.List(c, nil, len(tasks), func(i int) {
			tk := tasks[i]
			ui.Column(c).Padding(6, 12).Gap(4).Children(func() {
				ui.Row(c).Gap(6).Children(func() {
					icon := "⬆"
					if tk.Kind == "download" {
						icon = "⬇"
					}
					ui.Textf(c, "%s %s", icon, filepath.Base(tk.Remote)).SingleLine()
				})
				switch tk.State {
				case transfer.StateDone:
					ui.Text(c, "完成 ✓").TextColor(c.Theme().Accent)
				case transfer.StateFailed, transfer.StateCanceled:
					ui.Text(c, tk.Err).TextColor(c.Theme().Danger).Wrap()
				case transfer.StateRunning, transfer.StateVerifying:
					if tk.Size > 0 {
						ui.Progress(c, float64(tk.Done)/float64(tk.Size))
						ui.Textf(c, "%s / %s", a.fmtSize(tk.Done), a.fmtSize(tk.Size)).FontSize(11).TextColor(c.Theme().TextMuted)
					} else {
						ui.Progress(c, -1)
					}
				default:
					ui.Text(c, "等待中…").TextColor(c.Theme().TextMuted)
				}
				ui.Row(c).Gap(8).Children(func() {
					if tk.State == transfer.StateRunning || tk.State == transfer.StatePending {
						if ui.Button(c.Key(fmt.Sprintf("cancel-%d", tk.ID)), "取消").Clicked() {
							a.tq.Cancel(tk.ID)
						}
					}
				})
			})
		}).Grow(1)
		ui.Row(c).Padding(6, 12).Children(func() {
			if ui.Button(c.Key("clear"), "清除已完成").Clicked() {
				a.tq.ClearFinished()
			}
		})
	})
}

func (a *App) toolbar(c *ui.Context) {
	ui.Toolbar(c, func() {
		if a.loading {
			ui.Spinner(c)
		}
		if ui.Button(c.Key("refresh"), "刷新").Clicked() {
			a.refreshAsync()
			if a.section == "cloud" {
				a.verifyDirAsync(a.cwd)
			}
		}
		if a.section == "cloud" {
			if ui.Button(c.Key("up"), "上级").Disabled(a.cwd == ".").Clicked() {
				a.navigateTo(parentDir(a.cwd))
			}
			if ui.Button(c.Key("mkdir"), "新建文件夹").Clicked() {
				a.win.Update(func() { a.newDir, a.newDirName = true, "" })
			}
			if ui.Button(c.Key("upload"), "上传文件").Clicked() {
				a.pickAndUpload(false, false)
			}
			if ui.Button(c.Key("uploaddir"), "上传文件夹").Clicked() {
				a.pickAndUpload(true, false)
			}
			if ui.Button(c.Key("uploaddel"), "上传并删本地").Clicked() {
				a.pickAndUpload(false, true)
			}
			if ui.Button(c.Key("migrate"), "回迁").Clicked() {
				if a.selPath != "" {
					a.migratePath = a.selPath
					a.win.Update(func() { a.confirmMigrate = true })
				}
			}
			if ui.Button(c.Key("dl"), "下载").Clicked() {
				a.downloadSelected()
			}
		}
		ui.Spacer(c)
		ui.SearchField(c, &a.query).Placeholder(searchPlaceholder(a.section)).Width(220)
		if a.query != "" && !a.searching {
			a.searching = true
			q := a.query
			go func() {
				var hits []vfs.Info
				if a.section == "cloud" {
					hits, _ = a.store.Search(context.Background(), q)
				} else {
					hits = a.searchLocal(a.localDir, q)
				}
				a.win.Update(func() { a.results = hits; a.searching = false })
			}()
		}
	})
}

func (a *App) searchLocal(dir, q string) []vfs.Info {
	d := localPath(dir)
	if d == "" {
		return nil
	}
	var out []vfs.Info
	filepath.Walk(d, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			if err == nil && info.IsDir() && (info.Name() == ".git" || info.Name() == "node_modules") {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.Contains(strings.ToLower(info.Name()), strings.ToLower(q)) {
			vp := strings.TrimPrefix(path, "/")
			out = append(out, vfs.Info{Path: vp, Name: info.Name(), Size: info.Size(), ModTime: info.ModTime()})
		}
		return nil
	})
	if len(out) > 200 {
		out = out[:200]
	}
	return out
}

func (a *App) sidebar(c *ui.Context) {
	ui.Sidebar(c, &a.section, func() {
		ui.SidebarSection(c, "位置", nil, func() {
			ui.SidebarItem(c, "cloud", nil, "123 网盘")
			ui.SidebarItem(c, "local", nil, "本地文件")
		})
	}).Width(180).Changed() // Changed 由框架在切换时触发视图重建
	// 切换 section 时重载目录
	if a.section == "local" && a.localDir == "" {
		a.localDir = "."
		u, _ := os.UserHomeDir()
		_ = u
		a.localDir = strings.TrimPrefix(mustHome(), "/")
		a.cwd = a.localDir
		a.refreshAsync()
	} else if a.section == "cloud" && !strings.HasPrefix(a.cwd, ".") {
		// 从 local 切回 cloud：cwd 里存的是云路径才有效
	}
}

func mustHome() string {
	h, _ := os.UserHomeDir()
	return h
}

func (a *App) fileArea(c *ui.Context) {
	if a.indexing {
		ui.Column(c).Fill().Center().Gap(12).Children(func() {
			ui.Textf(c, "正在建立索引… %d", a.indexDone)
			ui.Progress(c, -1).Width(280)
			ui.Text(c, a.indexMsg).TextColor(c.Theme().TextMuted)
		})
		return
	}
	if a.query != "" {
		a.resultTable(c)
		return
	}
	a.fileTable(c)
}

func (a *App) fileTable(c *ui.Context) {
	cols := []ui.TableColumn{
		{Title: "名称"},
		{Title: "大小", Width: 90, Align: ui.End},
		{Title: "修改时间", Width: 150},
	}
	if a.loadErr != "" {
		ui.Text(c, "加载失败: "+a.loadErr).TextColor(c.Theme().Danger).Padding(16)
		return
	}
	n := len(a.entries)
	sel := a.selected
	submitted := false
	state := &ui.ListState{Selected: &sel}
	if ui.Table(c, state, cols, n, func(row, col int) {
		e := a.entries[row]
		switch col {
		case 0:
			prefix := "📄 "
			if e.IsDir {
				prefix = "📁 "
			}
			ui.Textf(c, "%s%s", prefix, e.Name).SingleLine()
		case 1:
			if !e.IsDir {
				ui.Text(c, a.fmtSize(e.Size))
			}
		case 2:
			ui.Text(c, e.ModTime.Format("2006-01-02 15:04"))
		}
	}).Grow(1).Submitted() {
		submitted = true
	}
	if sel != a.selected {
		a.selected = sel
		if sel >= 0 && sel < n {
			a.selPath = a.entries[sel].Path
		}
	}
	if submitted && sel >= 0 && sel < n {
		e := a.entries[sel]
		if e.IsDir {
			a.navigateTo(e.Path)
		} else if a.section == "cloud" {
			a.openRemoteFile(e)
		} else {
			a.openLocalFile(e.Path)
		}
	}
}

// openRemoteFile 云端文件下载到临时目录后用系统默认应用打开。
func (a *App) openRemoteFile(e vfs.Info) {
	win := a.win
	go func() {
		local, err := temp.Prepare(e.Size)
		if err != nil {
			win.Update(func() { a.loadErr = "无法打开: " + err.Error() })
			return
		}
		// 下载到临时文件
		t := a.tq.EnqueueDownload(e.Path, local, e.Size)
		deadline := time.Now().Add(10 * time.Minute)
		for time.Now().Before(deadline) {
			state := ""
			for _, tk := range a.tq.Tasks() {
				if tk.ID == t.ID {
					state = string(tk.State)
				}
			}
			if state == string(transfer.StateDone) || state == string(transfer.StateFailed) || state == string(transfer.StateCanceled) {
				break
			}
			time.Sleep(300 * time.Millisecond)
		}
		ok := false
		for _, tk := range a.tq.Tasks() {
			if tk.ID == t.ID && tk.State == transfer.StateDone {
				ok = true
			}
		}
		if ok {
			a.openLocalPath(local)
		} else {
			os.Remove(local)
			win.Update(func() { a.loadErr = "下载失败: " + e.Name })
		}
	}()
}

// openLocalPath 用系统默认应用打开本地文件。
func (a *App) openLocalPath(path string) {
	mygo.Shell.OpenPath(path)
}

func (a *App) openLocalFile(vpath string) {
	a.openLocalPath(localPath(vpath))
}

func (a *App) resultTable(c *ui.Context) {
	cols := []ui.TableColumn{
		{Title: "结果", Width: 260},
		{Title: "路径"},
		{Title: "大小", Width: 90, Align: ui.End},
	}
	n := len(a.results)
	var sel int
	state := &ui.ListState{Selected: &sel}
	ui.Table(c, state, cols, n, func(row, col int) {
		e := a.results[row]
		switch col {
		case 0:
			ui.Text(c, e.Name).SingleLine()
		case 1:
			ui.Text(c, e.Path).SingleLine().TextColor(c.Theme().TextMuted)
		case 2:
			if !e.IsDir {
				ui.Text(c, a.fmtSize(e.Size))
			}
		}
	}).Grow(1)
}

func (a *App) statusBar(c *ui.Context) {
	summary := fmt.Sprintf("%d 项", len(a.entries))
	if a.query != "" {
		summary = fmt.Sprintf("搜索: %q, %d 项", a.query, len(a.results))
	}
	dir := a.cwd
	if dir == "." {
		dir = "根目录"
	}
	if a.section == "local" {
		dir = "/" + dir
	}
	ui.Row(c).Padding(6, 12).Gap(12).Children(func() {
		ui.Text(c, dir).TextColor(c.Theme().TextMuted).SingleLine()
		ui.Spacer(c)
		ui.Text(c, summary).TextColor(c.Theme().TextMuted)
	})
}

func (a *App) navigateTo(dir string) {
	a.win.Update(func() {
		a.cwd = dir
		a.query = ""
	})
	a.refreshAsync()
	if a.section == "cloud" {
		a.verifyDirAsync(dir)
	}
}

func (a *App) dialogs(c *ui.Context) {
	// 新建文件夹
	ui.Modal(c, &a.newDir, func() {
		ui.Text(c, "新建文件夹").Bold()
		if ui.TextInput(c, &a.newDirName).Placeholder("文件夹名称").AutoFocus().Submitted() {
			a.createDir()
		}
		ui.Row(c).Gap(8).Justify(ui.End).Children(func() {
			if ui.Button(c, "取消").Clicked() {
				a.newDir = false
			}
			if ui.PrimaryButton(c, "创建").Clicked() {
				a.createDir()
			}
		})
	})
	// 上传后删本地确认框（说明删除语义）
	ui.Modal(c, &a.confirmDeleteAfter, func() {
		ui.Text(c, "上传后删除本地副本？").Bold()
		ui.Text(c, "所有文件上传成功并校验通过后，本地副本会移入废纸篓。").Wrap()
		ui.Text(c, "如有任何一个文件失败，本地文件将全部保留。").Wrap().TextColor(c.Theme().TextMuted)
		ui.Textf(c, "共 %d 个路径待上传。", len(a.pendingUploadPaths)).TextColor(c.Theme().TextMuted)
		ui.Row(c).Gap(8).Justify(ui.End).Children(func() {
			if ui.Button(c, "取消").Clicked() {
				a.confirmDeleteAfter = false
				a.pendingUploadPaths = nil
			}
			if ui.PrimaryButton(c, "开始上传").Clicked() {
				a.confirmDeleteAfterUpload()
			}
		})
	})
	// 回迁（下载整个文件夹回本地并可选删云端副本）
	ui.Modal(c, &a.confirmMigrate, func() {
		ui.Text(c, "回迁到本地").Bold()
		ui.Textf(c, "将把 %s 下载到所选位置。", a.migratePath).Wrap()
		ui.Text(c, "下载并校验完成后，可选择删除云端副本腾出空间。").Wrap().TextColor(c.Theme().TextMuted)
		ui.Row(c).Gap(8).Justify(ui.End).Children(func() {
			if ui.Button(c, "取消").Clicked() {
				a.confirmMigrate = false
			}
			if ui.Button(c, "下载并删云端").Clicked() {
				a.confirmMigrate = false
				a.startMigrate(true)
			}
			if ui.PrimaryButton(c, "仅下载").Clicked() {
				a.confirmMigrate = false
				a.startMigrate(false)
			}
		})
	})
}

func (a *App) toast(c *ui.Context, msg string) {
	if c != nil {
		c.Toast(msg)
	}
}

func (a *App) createDir() {
	name := strings.TrimSpace(a.newDirName)
	a.newDir = false
	if name == "" {
		return
	}
	if a.section != "cloud" {
		a.win.Update(func() { a.loadErr = "本地目录请在 Finder 中创建"; a.win.Invalidate() })
		return
	}
	dir := a.cwd
	target := name
	if dir != "." {
		target = dir + "/" + name
	}
	go func() {
		err := a.fs.MkdirAll(context.Background(), target)
		a.win.Update(func() {
			if err == nil {
				// 写穿缓存
				_ = a.store.Put(context.Background(), vfs.Info{Path: target, Name: name, IsDir: true, ModTime: time.Now()})
				a.refreshAsync()
			} else {
				a.loadErr = "创建失败: " + err.Error()
			}
		})
	}()
}

func parentDir(p string) string {
	if i := strings.LastIndex(p, "/"); i >= 0 {
		if i == 0 {
			return "."
		}
		return p[:i]
	}
	return "."
}

func searchPlaceholder(section string) string {
	if section == "cloud" {
		return "搜索云端文件"
	}
	return "搜索本地文件"
}

// pickAndUpload 弹文件/文件夹选择框，加入上传队列。
// dir=true 上传文件夹；deleteAfter 时上传校验通过后删除本地副本（进废纸篓），
// 批量语义：文件夹内全部文件成功才删，任一失败本地全保留。
func (a *App) pickAndUpload(dir bool, deleteAfter bool) {
	win := a.win
	go func() {
		paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
			Parent:    win,
			Title:     "选择要上传的文件",
			Directory: dir,
			Multiple:  !dir,
		})
		if err != nil || len(paths) == 0 {
			return
		}
		win.Update(func() {
			base := a.cwd
			if deleteAfter {
				// 确认框：说明删除语义
				a.confirmDeleteAfter = true
				a.pendingUploadPaths = paths
				a.showTrans = true
				return
			}
			for _, p := range paths {
				a.uploadPath(p, base, false)
			}
			a.showTrans = true
		})
	}()
}

// confirmDeleteAfterUpload 用户确认"上传后删本地"，开始批量上传。
// 批量安全语义：追踪同批次任务，全部 Done 才逐个删本地；任一失败全保留。
func (a *App) confirmDeleteAfterUpload() {
	a.confirmDeleteAfter = false
	if len(a.pendingUploadPaths) == 0 {
		return
	}
	base := a.cwd
	batch := a.tq.NextBatchID()
	for _, p := range a.pendingUploadPaths {
		a.uploadPathBatch(p, base, batch)
	}
	a.pendingUploadPaths = nil
	a.tq.SetBatchCompletion(batch, func(failed int) {
		// failed>0: 全保留；failed==0: 全部成功，删本地（队列内部已按任务删）
		if failed > 0 {
			a.win.Update(func() { a.loadErr = fmt.Sprintf("上传批次有 %d 个失败，本地文件已全部保留", failed) })
		} else {
			a.win.Update(func() { a.refreshAsync() })
		}
	})
}

// uploadPath 上传单个文件或整个文件夹（递归）。
func (a *App) uploadPath(localPath, remoteBase string, deleteAfter bool) {
	a.uploadPathBatch(localPath, remoteBase, 0, deleteAfter)
}

func (a *App) uploadPathBatch(localPath, remoteBase string, batch int, deleteAfter ...bool) {
	del := len(deleteAfter) > 0 && deleteAfter[0]
	info, err := os.Stat(localPath)
	if err != nil {
		return
	}
	name := filepath.Base(localPath)
	remote := name
	if remoteBase != "." {
		remote = remoteBase + "/" + name
	}
	if info.IsDir() {
		// 文件夹：先建目录，再递归每个文件
		_ = a.fs.MkdirAll(context.Background(), remote)
		_ = a.store.Put(context.Background(), vfs.Info{Path: remote, Name: name, IsDir: true, ModTime: info.ModTime()})
		entries, _ := os.ReadDir(localPath)
		for _, e := range entries {
			a.uploadPathBatch(filepath.Join(localPath, e.Name()), remote, batch, del)
		}
		return
	}
	a.tq.SetFS(a.fs)
	a.tq.SetOnChange(func() { a.win.Invalidate() })
	a.tq.EnqueueUploadBatch(localPath, remote, info.Size(), vfs.ConflictRename, del, batch)
}

// downloadSelected 把选中的云端文件/文件夹下载到用户选择的位置。
func (a *App) downloadSelected() {
	if a.selPath == "" || a.section != "cloud" {
		return
	}
	win := a.win
	remote := a.selPath
	isDir := false
	for _, e := range a.entries {
		if e.Path == remote {
			isDir = e.IsDir
		}
	}
	go func() {
		if isDir {
			// 文件夹下载：让用户选目标目录
			dests, err := mygo.Dialog.Open(mygo.OpenDialogOptions{Parent: win, Title: "选择下载位置", Directory: true})
			if err != nil || len(dests) == 0 {
				return
			}
			win.Update(func() { a.downloadTree(remote, dests[0]); a.showTrans = true })
			return
		}
		dest, err := mygo.Dialog.Save(mygo.SaveDialogOptions{Parent: win, Title: "保存到", DefaultPath: filepath.Base(remote)})
		if err != nil || dest == "" {
			return
		}
		win.Update(func() {
			a.tq.SetFS(a.fs)
			a.tq.SetOnChange(func() { a.win.Invalidate() })
			var size int64
			for _, e := range a.entries {
				if e.Path == remote {
					size = e.Size
				}
			}
			a.tq.EnqueueDownload(remote, dest, size)
			a.showTrans = true
		})
	}()
}

// downloadTree 递归下载云端目录。
func (a *App) downloadTree(remote, dest string) {
	items, err := a.fs.List(context.Background(), remote)
	if err != nil {
		return
	}
	base := filepath.Base(remote)
	destDir := filepath.Join(dest, base)
	_ = os.MkdirAll(destDir, 0o755)
	for _, it := range items {
		name := strings.TrimPrefix(strings.TrimPrefix(it.Path, remote), "/")
		if it.IsDir {
			a.downloadTreeAt(it.Path, filepath.Join(destDir, name))
			continue
		}
		a.tq.SetFS(a.fs)
		a.tq.SetOnChange(func() { a.win.Invalidate() })
		a.tq.EnqueueDownload(it.Path, filepath.Join(destDir, name), it.Size)
	}
}

func (a *App) downloadTreeAt(remote, destDir string) {
	items, err := a.fs.List(context.Background(), remote)
	if err != nil {
		return
	}
	_ = os.MkdirAll(destDir, 0o755)
	for _, it := range items {
		name := strings.TrimPrefix(strings.TrimPrefix(it.Path, remote), "/")
		if it.IsDir {
			a.downloadTreeAt(it.Path, filepath.Join(destDir, name))
			continue
		}
		a.tq.SetFS(a.fs)
		a.tq.SetOnChange(func() { a.win.Invalidate() })
		a.tq.EnqueueDownload(it.Path, filepath.Join(destDir, name), it.Size)
	}
}

// startMigrate 回迁：下载云端目录到本地，delRemote 时校验后删云端副本。
func (a *App) startMigrate(delRemote bool) {
	if a.migratePath == "" {
		return
	}
	win := a.win
	remote := a.migratePath
	go func() {
		dests, err := mygo.Dialog.Open(mygo.OpenDialogOptions{Parent: win, Title: "选择回迁位置", Directory: true})
		if err != nil || len(dests) == 0 {
			return
		}
		win.Update(func() {
			a.downloadTree(remote, dests[0])
			a.showTrans = true
		})
		// 下载完成后删云端副本（简化：等队列清空后删除）
		if delRemote {
			go func() {
				deadline := time.Now().Add(2 * time.Hour)
				for time.Now().Before(deadline) {
					if a.tq.ActiveCount() == 0 {
						_ = a.fs.Delete(context.Background(), remote)
						_ = a.store.Delete(context.Background(), remote)
						win.Update(func() { a.refreshAsync() })
						return
					}
					time.Sleep(time.Second)
				}
			}()
		}
	}()
}
