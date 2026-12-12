// Package app 组装 cloudFile 的主窗口 UI（mygo 原生 UI）。
// 布局：左右双栏——左侧本地文件，右侧云端存储（123 网盘）。
package app

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"github.com/wangs/cloudFile/app/icons"
	"github.com/wangs/cloudFile/cache"
	"github.com/wangs/cloudFile/config"
	"github.com/wangs/cloudFile/filecache"
	"github.com/wangs/cloudFile/mcp"
	"github.com/wangs/cloudFile/temp"
	"github.com/wangs/cloudFile/transfer"
	"github.com/wangs/cloudFile/vfs"
)

// pane 双栏中一侧的浏览状态（仅主线程读写；后台 goroutine 用 win.Update 修改）。
type pane struct {
	side      string // "local" | "cloud"
	cwd       string // 当前目录 vpath，"." 表示根
	entries   []vfs.Info
	loading   bool
	loadErr   string
	query     string // 本栏搜索词
	results   []vfs.Info
	searching bool
	selected  int    // 表格选中行
	selPath   string // 选中项 vpath

	// sortCol/sortDesc 是表头排序状态：点击列名切换正/倒序。entries 按
	// 此排序展示；上次持久排序不保留，切目录恢复默认（名称正序，目录在前）。
	sortCol  string // ""=默认（名称正序目录在前），"名称"/"大小"/"修改时间"
	sortDesc bool

	// tableState 跨帧持有：mygo 的 List/Table 要求每帧用同一个
	// ListState，每帧新建会把列表当成"刚换的新列表"，用户滚动被丢弃
	// （表现为触控板滑动无效、画面回弹）。导航到新目录时置 nil 重建。
	tableState *ui.ListState

	// selectOnLoad 目录加载完成后要选中的条目路径（左右键导航的选中
	// 恢复）：空串选第一项，"-"不选。排序后在 paneFiles 里应用。
	selectOnLoad string

	// lastMouseY/lastMouseX 键盘导航态检测鼠标移动用（表格内相对坐标）。
	lastMouseX, lastMouseY float32

	// chosen 是多选集合（键为条目 vpath）：mygo 的 Selection 支持
	// Cmd/Ctrl 点击切换、Shift 范围选择，框架内建。
	chosen ui.Selection[string]
}

// App 主应用状态。
type App struct {
	fs    vfs.FS
	store *cache.Store
	win   *mygo.Window
	tq    *transfer.Queue
	cfg   *config.Config

	local *pane // 左栏：本地文件
	cloud *pane // 右栏：云端存储

	// 对话框状态
	newDir     bool   // 新建文件夹（云端栏）
	newDirName string // 新建文件夹名称输入草稿
	renameMode bool   // 云端重命名
	renameName string

	showInfo  bool // 文件详细信息对话框
	infoEntry *vfs.Info
	infoSide  string // infoEntry 来自哪一栏（"local"/"cloud"）

	// 空格预览（QuickLook 风格）：选中文件按空格弹出，再按空格或 Esc 关闭
	preview         previewState
	previewSeq      int       // 加载序号：取消过期加载结果
	previewClosedAt time.Time // 上次关闭时刻：空格自动重复防抖

	confirmDeleteAfter bool
	pendingUploadPaths []string
	confirmMigrate     bool
	migratePaths       []string // 待下载的云端路径（多选时可多个）

	showTrans bool

	lastPane string // 最近被操作的栏（"local"/"cloud"）：空格预览的目标

	// kbNav 键盘导航态：空格预览/左右/上下切换期间隐藏表格行悬浮灰底，
	// 避免悬浮行与蓝色选中行混淆。鼠标在表上移动即退出。
	kbNav bool

	// dirSizes 文件夹递归大小缓存（键 = side + "/" + path），表格大小
	// 列与空格预览共用。正在统计的目录记 -1 防止重复发起。
	dirSizes map[string]int64
	dirMu    sync.Mutex

	panelKind    int             // 底部面板：0=进度 1=记录 2=索引
	transHistory []transfer.Task // 已完成/失败/取消的任务快照（最新在前）

	// MCP 服务端（扩展 → AI）
	mcpSrv        *mcp.Server
	showMCPSet    bool   // 设置对话框开关
	mcpPortText   string // 端口输入框草稿
	startDirText  string // 本地启动目录输入框草稿
	previewMBText string // 文本预览上限输入框草稿（MB）

	// 123 盘 LIST 最终一致性：刚删除的条目会瞬时残留在结果里、刚创建的可能
	// 短暂缺失（实测抖动窗口可达数秒，且各次 PROPFIND 结果不一致）。
	// verifyDirAsync 用"首见时间 + 宽限"确认：条目首次出现/缺失后经过
	// verifyConfirmDelay 仍维持原状态，才写入/删除缓存并更新视图。
	verifySeen    map[string]map[string]int       // dir -> path -> 连续出现次数
	verifyMissing map[string]map[string]int       // dir -> path -> 连续缺失次数
	verifyAt      map[string]map[string]time.Time // dir -> path -> 状态首见时间

	// 索引任务（后台全量索引/校验，底部面板"索引"Tab 展示进度）
	idxRunning  bool   // 任务进行中（索引或校验）
	idxDone     int    // 已处理条目数（索引时）
	idxTotal    int    // 估算总条目数（校验完成前未知，索引时即快照长度）
	idxErr      string // 失败信息
	idxNotice   string // 最近一次完成通知（"校验完成，2 项更新"之类）
	idxCancel   context.CancelFunc
	idxNeedStop bool // 已请求取消，goroutine 尚未退出（期间按钮置灰）

	panelHeight float32 // 底部面板高度（SplitVertical 分隔条可拖动）

	mu sync.Mutex
}

// 云端列表抖动窗口：状态持续超过该时长才视为真实变化。删除方向短一些——
// 已删文件的残留早清掉早好（期间重进目录会看到不存在的文件）；新增方向
// 长一些——写入幽灵条目后还要再等它被确认删除，闪烁更久。
const (
	verifyAddDelay    = 4 * time.Second
	verifyDeleteDelay = 1500 * time.Millisecond
	// tombstoneTTL 墓碑有效期：PROPFIND 残留窗口实测达分钟级，取 1 小时。
	// 同名文件重新上传时由 Put 直接覆盖（Put 不查墓碑），不受影响。
	tombstoneTTL = time.Hour
)

func New(fs vfs.FS, store *cache.Store) *App {
	a := &App{fs: fs, store: store, tq: transfer.NewQueue(), panelHeight: 190}
	a.local = &pane{side: "local", cwd: strings.TrimPrefix(mustHome(), "/")}
	a.cloud = &pane{side: "cloud", cwd: "."}
	return a
}

func Run(fs vfs.FS, store *cache.Store) error {
	a := New(fs, store)
	cfg, err := config.Load()
	if err != nil {
		logf("配置加载失败（用默认值）: %v", err)
		cfg = config.Default()
	}
	a.cfg = cfg
	a.mcpPortText = fmt.Sprintf("%d", cfg.MCPPort)
	a.startDirText = cfg.LocalStartDir
	a.local.sortCol, a.local.sortDesc = cfg.LocalSortCol, cfg.LocalSortDesc
	a.cloud.sortCol, a.cloud.sortDesc = cfg.CloudSortCol, cfg.CloudSortDesc
	if dir := strings.TrimSpace(cfg.LocalStartDir); dir != "" {
		if st, err := os.Stat(dir); err == nil && st.IsDir() {
			a.local.cwd = strings.TrimPrefix(dir, "/")
		} else {
			logf("启动目录无效，用主目录: %s", dir)
		}
	}
	a.wireTransferCallbacks()
	a.wireMCP(cfg)
	temp.Cleanup(cfg.TempFileDays) // 启动时清崩溃残留与过期临时文件
	defer temp.CleanupAll()        // 退出清空
	mygo.App.WhenReady(func() {
		a.win = mygo.NewWindow(mygo.WindowOptions{
			Title:   "cloudFile",
			Width:   1280,
			Height:  720,
			Content: ui.View(a.view),
		})
		a.refreshPane(a.local)
		a.refreshPane(a.cloud)
		a.startupCloudSync()
	})
	return mygo.App.Run()
}

// wireTransferCallbacks 任务终态回调：上传成功写穿云端缓存并刷新云端栏，
// 下载成功刷新本地栏（不阻塞传输 goroutine）；终态任务记入传输记录。
func (a *App) wireTransferCallbacks() {
	a.tq.SetOnTaskDone(func(tk transfer.Task) {
		a.win.Update(func() {
			// 记入传输历史（最新在前，上限 200 条）
			switch tk.State {
			case transfer.StateDone, transfer.StateFailed, transfer.StateCanceled:
				a.transHistory = append([]transfer.Task{tk}, a.transHistory...)
				if len(a.transHistory) > 200 {
					a.transHistory = a.transHistory[:200]
				}
			}
			switch {
			case tk.Kind == "upload" && tk.State == transfer.StateDone:
				// 写穿：上传成功的文件立即进缓存，云端栏马上可见
				name := filepath.Base(tk.Remote)
				_ = a.store.Put(context.Background(), vfs.Info{
					Path: tk.Remote, Name: name, Size: tk.Size, ModTime: time.Now(), ETag: tk.ResultETag,
				})
				a.refreshPane(a.cloud)
			case tk.Kind == "upload":
				a.refreshPane(a.cloud) // 失败/取消也刷新（可能有部分残留）
			case tk.Kind == "download" && tk.State == transfer.StateDone:
				a.refreshPane(a.local)
			}
		})
	})
}

func logf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "[cloudFile] "+format+"\n", args...)
}

// wireMCP 创建 MCP 服务端并按配置启动（扩展 → AI → 通过 MCP 连接的代理）。
func (a *App) wireMCP(cfg *config.Config) {
	a.tq.SetFS(a.fs) // MCP 下载走传输队列，fs 需在启动时就位
	a.mcpSrv = &mcp.Server{
		ListDir:  a.mcpListDir,
		GetInfo:  a.mcpGetInfo,
		Upload:   a.mcpUpload,
		Download: a.mcpDownload,
		Delete:   a.mcpDelete,
		Mkdir:    a.mcpMkdir,
		Search:   a.mcpSearch,
	}
	if cfg.MCPEnabled {
		if err := a.mcpSrv.SetEnabled(true, cfg.MCPPort); err != nil {
			logf("MCP 启动失败: %v", err)
		}
	}
}

// ---------- MCP 工具实现（复用 vfs + cache，供 AI 代理调用） ----------

func (a *App) mcpListDir(path string) (any, error) {
	ctx := context.Background()
	entries, ok, err := a.store.List(ctx, path)
	if err != nil {
		return nil, err
	}
	if !ok { // 缓存未命中，回源云端
		entries, err = a.fs.List(ctx, path)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			_ = a.store.Put(ctx, e)
		}
	}
	return entries, nil
}

func (a *App) mcpGetInfo(path string) (any, error) {
	return a.fs.Stat(context.Background(), path)
}

func (a *App) mcpUpload(remotePath, localPath string) (any, error) {
	f, err := os.Open(localPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	info, err := a.fs.Put(context.Background(), remotePath, f, st.Size(), vfs.ConflictOverwrite)
	if err != nil {
		return nil, err
	}
	name := filepath.Base(remotePath)
	if info == nil {
		info = &vfs.Info{Path: remotePath, Name: name, Size: st.Size(), ModTime: time.Now()}
	}
	_ = a.store.Put(context.Background(), *info)
	a.win.Update(func() {
		a.showTrans = true // MCP 触发的传输也展示进度面板
		a.refreshPane(a.cloud)
	})
	return info, nil
}

func (a *App) mcpDownload(remotePath, destPath string) (any, error) {
	st, err := a.fs.Stat(context.Background(), remotePath)
	if err != nil {
		return nil, err
	}
	if st.IsDir {
		return nil, fmt.Errorf("%s 是目录，仅支持下载文件", remotePath)
	}
	// 复用传输队列：走 CDN 截断重试 + 完成回调（自动同步本地栏）
	done := make(chan error, 1)
	a.win.Update(func() {
		a.showTrans = true // MCP 触发的传输也展示进度面板
		tk := a.tq.EnqueueDownload(remotePath, destPath, st.Size)
		go func() {
			for range 600 { // 最多等 5 分钟
				time.Sleep(500 * time.Millisecond)
				for _, t := range a.tq.Tasks() {
					if t.ID == tk.ID {
						switch t.State {
						case transfer.StateDone:
							done <- nil
							return
						case transfer.StateFailed, transfer.StateCanceled:
							if t.Err != "" {
								done <- fmt.Errorf("%s", t.Err)
							} else {
								done <- fmt.Errorf("下载失败")
							}
							return
						}
					}
				}
			}
			done <- fmt.Errorf("下载超时")
		}()
	})
	if err := <-done; err != nil {
		return nil, err
	}
	return map[string]any{"local_path": destPath, "size": st.Size}, nil
}

func (a *App) mcpDelete(path string) (any, error) {
	if err := a.fs.Delete(context.Background(), path); err != nil {
		return nil, err
	}
	_ = a.store.Delete(context.Background(), path)
	a.win.Update(func() { a.refreshPane(a.cloud) })
	return map[string]any{"deleted": path}, nil
}

func (a *App) mcpMkdir(path string) (any, error) {
	if err := a.fs.MkdirAll(context.Background(), path); err != nil {
		return nil, err
	}
	_ = a.store.Put(context.Background(), vfs.Info{Path: path, Name: filepath.Base(path), IsDir: true, ModTime: time.Now()})
	a.win.Update(func() { a.refreshPane(a.cloud) })
	return map[string]any{"created": path}, nil
}

func (a *App) mcpSearch(query string) (any, error) {
	return a.store.Search(context.Background(), query)
}

// saveMCPSettings 应用设置对话框的全部设置：MCP 即时开关/换端口生效，
// 本地启动目录即时切换本地栏，并持久化配置。
func (a *App) saveMCPSettings() {
	port := 0
	_, _ = fmt.Sscanf(strings.TrimSpace(a.mcpPortText), "%d", &port)
	if port < 1024 || port > 65535 {
		port = 27879
	}
	a.cfg.MCPPort = port
	a.cfg.LocalStartDir = strings.TrimSpace(a.startDirText)
	mb := 0
	_, _ = fmt.Sscanf(strings.TrimSpace(a.previewMBText), "%d", &mb)
	if mb <= 0 || mb > 200 {
		mb = 5
	}
	a.cfg.TextPreviewMB = mb
	if err := a.mcpSrv.SetEnabled(a.cfg.MCPEnabled, port); err != nil {
		logf("MCP 应用设置失败: %v", err)
	}
	if err := a.cfg.Save(); err != nil {
		logf("配置保存失败: %v", err)
	}
	a.showMCPSet = false
	// 启动目录立即生效：目录存在才切，并清空选择回到顶部
	if dir := a.cfg.LocalStartDir; dir != "" {
		if st, err := os.Stat(dir); err == nil && st.IsDir() {
			a.navigatePane(a.local, strings.TrimPrefix(dir, "/"))
		}
	}
	a.win.Update(func() {})
}

// pickStartDir 打开文件夹选择对话框，把结果填进启动目录输入框。
func (a *App) pickStartDir() {
	win := a.win
	go func() {
		dirs, err := mygo.Dialog.Open(mygo.OpenDialogOptions{Parent: win, Title: "选择启动目录", Directory: true})
		if err != nil || len(dirs) == 0 {
			return
		}
		win.Update(func() { a.startDirText = dirs[0] })
	}()
}

func mustHome() string {
	h, _ := os.UserHomeDir()
	return h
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

// localPath 把本地栏 vpath 转回真实文件系统路径。
func localPath(vpath string) string {
	if vpath == "." || vpath == "" {
		return "/"
	}
	return "/" + vpath
}

func (p *pane) snapshotCwd() string {
	return p.cwd
}

// ---------- 数据加载 ----------

// refreshPane 后台重新加载某一栏（云端优先缓存）。
func (a *App) refreshPane(p *pane) {
	// loading 必须同步置位：调用点都在主线程（含左右键导航的同一帧），
	// 若走 win.Update 异步投递，本帧 paneFiles 构建时 loading 还是 false、
	// entries 还是旧目录，selectOnLoad 会在旧目录上被误消费
	p.loading = true
	p.loadErr = ""
	cwd := p.snapshotCwd()
	go func() {
		entries, err := a.loadPane(p, cwd)
		a.win.Update(func() {
			if cwd == p.cwd { // 用户可能已切换目录
				p.entries = entries
				p.loading = false
				if err != nil {
					p.loadErr = err.Error()
				}
			}
		})
	}()
}

func (a *App) loadPane(p *pane, dir string) ([]vfs.Info, error) {
	if p.side == "local" {
		return a.loadLocal(dir)
	}
	entries, ok, err := a.store.List(context.Background(), dir)
	if err != nil || !ok {
		// 无缓存：直接从云端拉单层（过滤近期删除过的残留条目，同 verify）
		cloud, cerr := a.fs.List(context.Background(), dir)
		if cerr == nil {
			for _, e := range cloud {
				if a.store.Tombstoned(context.Background(), e.Path, tombstoneTTL) {
					continue
				}
				_ = a.store.Put(context.Background(), e)
			}
		}
		return cloud, cerr
	}
	return entries, err
}

func (a *App) loadLocal(dir string) ([]vfs.Info, error) {
	d := localPath(dir)
	items, err := os.ReadDir(d)
	if err != nil {
		return nil, err
	}
	var out []vfs.Info
	for _, it := range items {
		if strings.HasPrefix(it.Name(), ".") {
			continue // 本地栏默认不显示隐藏文件
		}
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
	// 目录在前，各自按名称排序
	sortByName(out)
	return out, nil
}

func sortByName(entries []vfs.Info) {
	for i := 1; i < len(entries); i++ {
		for j := i; j > 0; j-- {
			a, b := entries[j], entries[j-1]
			if (a.IsDir && !b.IsDir) || (a.IsDir == b.IsDir && strings.ToLower(a.Name) < strings.ToLower(b.Name)) {
				entries[j], entries[j-1] = entries[j-1], entries[j]
			} else {
				break
			}
		}
	}
}

// forceRefreshCloud 手动刷新：强制以云端为准重建某目录的单层缓存。
// 清掉该目录的缓存条目与墓碑（用户显式刷新即声明"以我看到的云端为准"），
// 直接 PROPFIND 全量写入并更新视图，绕过确认宽限——网页端删除等应用
// 感知不到的操作由此收敛。
func (a *App) forceRefreshCloud(dir string) {
	vdir := dir
	if vdir == "." {
		vdir = ""
	}
	go func() {
		cloud, err := a.fs.List(context.Background(), dir)
		if err != nil {
			return // 拉取失败保留缓存，静默降级
		}
		a.win.Update(func() {
			if a.cloud.cwd != dir {
				return
			}
			_ = a.store.ClearDir(context.Background(), vdir)
			for _, e := range cloud {
				_ = a.store.Put(context.Background(), e)
			}
			entries, _, _ := a.store.List(context.Background(), dir)
			a.cloud.entries = entries
			a.cloud.selected, a.cloud.selPath = -1, ""
			a.cloud.chosen.Clear()
			a.cloud.tableState = nil
		})
	}()
}

// verifyDirAsync 后台单层校验云端目录与缓存是否一致。
// 123 盘 LIST 有最终一致性（实测同一目录相邻两次 PROPFIND 结果可能不同，
// 抖动窗口达数秒），单次结果不可直接采信：条目新出现/新缺失后经过
// verifyConfirmDelay 仍维持原状态才写缓存/删除并更新视图，期间静默。
func (a *App) verifyDirAsync(dir string) {
	go func() {
		cloud, err := a.fs.List(context.Background(), dir)
		if err != nil {
			return // 校验失败静默降级，继续用缓存
		}
		now := time.Now()
		cloudSet := map[string]vfs.Info{}
		for _, e := range cloud {
			cloudSet[e.Path] = e
		}

		a.mu.Lock()
		if a.verifySeen == nil {
			a.verifySeen = map[string]map[string]int{}
		}
		if a.verifyMissing == nil {
			a.verifyMissing = map[string]map[string]int{}
		}
		if a.verifyAt == nil {
			a.verifyAt = map[string]map[string]time.Time{}
		}
		for _, m := range []map[string]map[string]int{a.verifySeen, a.verifyMissing} {
			if m[dir] == nil {
				m[dir] = map[string]int{}
			}
		}
		if a.verifyAt[dir] == nil {
			a.verifyAt[dir] = map[string]time.Time{}
		}
		seen, missing, at := a.verifySeen[dir], a.verifyMissing[dir], a.verifyAt[dir]
		// 记录本轮每个 path 的状态与首见时间；状态翻转的路径重置计时
		state := func(path string, inCloud bool) {
			cur := 0
			if inCloud {
				cur = 1
			}
			prev := seen[path]
			if prev != cur {
				at[path] = now // 状态翻转：重新计时
			}
			if _, ok := at[path]; !ok {
				at[path] = now // 首次见到
			}
			seen[path] = cur
			if inCloud {
				delete(missing, path)
			}
		}
		for path := range seen {
			if _, ok := cloudSet[path]; !ok {
				state(path, false)
			}
		}
		for path := range cloudSet {
			state(path, true)
		}
		// 经过宽限期状态仍稳定（连续同一状态）的才生效。
		// 近期在本应用删除过的条目（墓碑）即使云端 LIST 仍残留也不写入——
		// 123 盘删除后的 PROPFIND 残留窗口达分钟级，宽限挡不住。
		var stable []vfs.Info
		var gone []string
		for path, e := range cloudSet {
			if seen[path] != 1 || now.Sub(at[path]) < verifyAddDelay {
				continue
			}
			if a.store.Tombstoned(context.Background(), path, tombstoneTTL) {
				continue
			}
			stable = append(stable, e)
		}
		cachedList, _, _ := a.store.List(context.Background(), dir)
		for _, cur := range cachedList {
			if _, ok := cloudSet[cur.Path]; !ok {
				if missing[cur.Path] == 0 {
					missing[cur.Path] = 1
					at[cur.Path] = now
				}
				if now.Sub(at[cur.Path]) >= verifyDeleteDelay {
					gone = append(gone, cur.Path)
				}
			}
		}
		a.mu.Unlock()

		a.win.Update(func() {
			if a.cloud.cwd != dir {
				return
			}
			// 缓存为空（首次列目录）时直接信任云端，否则永远等不到确认
			cached, ok, _ := a.store.List(context.Background(), dir)
			if ok && len(cached) == 0 && len(cloud) > 0 {
				for _, e := range cloud {
					if a.store.Tombstoned(context.Background(), e.Path, tombstoneTTL) {
						continue
					}
					_ = a.store.Put(context.Background(), e)
				}
			}
			for _, e := range stable {
				_ = a.store.Put(context.Background(), e)
			}
			for _, path := range gone {
				_ = a.store.Delete(context.Background(), path)
			}
			entries, _, _ := a.store.List(context.Background(), dir)
			if sameEntries(entries, a.cloud.entries) {
				return
			}
			a.cloud.entries = entries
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

// navigatePane 切换某一栏的目录。
func (a *App) navigatePane(p *pane, dir string) {
	// 调用点都在主线程 build 帧内（双击/上级按钮），直接改 cwd：
	// win.Update 会把赋值排到下一帧，refreshPane 的 snapshotCwd 就读到
	// 旧目录，加载结果与已更新的 cwd 不符而被丢弃——表现为"进了目录
	// 但列表不刷新"
	p.cwd = dir
	p.query = ""
	p.selected, p.selPath = -1, ""
	p.chosen.Clear()
	p.tableState = nil // 新目录：重建表状态，滚动回顶部
	// 文件夹大小缓存按目录前缀失效：本目录与所有子目录的大小可能已变
	prefix := p.side + "/" + dir + "/"
	a.dirMu.Lock()
	for k := range a.dirSizes {
		if strings.HasPrefix(k, prefix) || k == p.side+"/"+dir {
			delete(a.dirSizes, k)
		}
	}
	a.dirMu.Unlock()
	// 同步读缓存：命中则本帧直接换数据，无任何中间帧（SQLite 单查询 <1ms），
	// 这是消除"返回上级闪一下"的关键——异步 refreshPane 再快也要跨 goroutine
	// 调度，必然有 1-2 帧渲染旧目录内容。未命中（真网络拉取）才走异步。
	if p.side == "cloud" {
		if entries, ok, _ := a.store.List(context.Background(), dir); ok {
			p.entries = entries
		}
	}
	a.refreshPane(p)
	if p.side == "cloud" {
		a.verifyDirAsync(dir)
	}
}

// searchPane 后台搜索某一栏。
func (a *App) searchPane(p *pane) {
	q := p.query
	go func() {
		var hits []vfs.Info
		if p.side == "cloud" {
			hits, _ = a.store.Search(context.Background(), q)
		} else {
			hits = searchLocal(localPath(p.cwd), q)
		}
		a.win.Update(func() {
			if p.query == q {
				p.results = hits
				p.searching = false
			}
		})
	}()
}

func searchLocal(dir, q string) []vfs.Info {
	if dir == "/" {
		return nil // 根全盘搜索太大，仅支持进入子目录后搜
	}
	var out []vfs.Info
	filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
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

// ---------- 索引任务 ----------

// startupCloudSync 启动时的云端缓存统一入口：
//   - 从未索引过 / 上次索引中途退出：后台全量索引（整树一次拉取），带进度条；
//   - 已有索引：按配置校验——"three" 根目录起三层逐层校验（复用 verify 宽限），
//     "tree" 整树一次拉取做差量同步。跑完在索引面板留通知。
func (a *App) startupCloudSync() {
	ctx := context.Background()
	if a.store.LastIndexed(ctx).IsZero() || a.store.IndexInterrupted(ctx) {
		logf("[索引] 缓存为空或上次中断，启动全量索引")
		a.startIndexJob(false)
		return
	}
	if a.cfg.VerifyThree() {
		go func() {
			adds, dels, missing := a.verifyTree(ctx, ".", 3)
			a.win.Update(func() {
				if missing {
					a.idxNotice = "云端不可达，校验未完成"
					return
				}
				a.idxNotice = fmt.Sprintf("校验完成：新增 %d 项、移除 %d 项", adds, dels)
			})
		}()
	} else {
		a.startIndexJob(true) // 整树校验：同一套拉取，只是不先清空
	}
}

// startIndexJob 后台全量索引（整树一次拉取 + 单事务差量同步）。
// rebuild=true 为用户手动重建或整树校验（不设"进行中"中断标志之外的差别：
// 两者都走 SyncAll 差量，旧条目由快照决定去留）。完成后刷新当前云端目录视图。
func (a *App) startIndexJob(verifyOnly bool) {
	if a.idxRunning {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	a.idxRunning = true
	a.idxCancel = cancel
	a.idxNeedStop = false
	a.idxErr = ""
	a.idxTotal = 0
	if !verifyOnly {
		a.idxDone = 0
		_ = a.store.StartIndexing(ctx)
	}
	go func() {
		defer cancel()
		var items []vfs.Info
		err := a.fs.Walk(ctx, ".", func(i vfs.Info) error {
			items = append(items, i)
			a.win.Update(func() { a.idxDone = len(items) })
			return nil
		})
		if err != nil {
			a.win.Update(func() { a.idxJobDone(verifyOnly, err) })
			return
		}
		a.win.Update(func() { a.idxTotal = len(items) })
		err = a.store.SyncAll(ctx, items, func(done int) {
			a.win.Update(func() { a.idxDone = done })
		})
		a.win.Update(func() {
			if err == nil && !verifyOnly {
				_ = a.store.FinishIndexing(context.Background())
			}
			a.idxJobDone(verifyOnly, err)
		})
	}()
}

// idxJobDone 索引/整树校验收尾：更新状态、留通知、刷新当前云端目录。
func (a *App) idxJobDone(verifyOnly bool, err error) {
	a.idxRunning = false
	a.idxCancel = nil
	a.idxNeedStop = false
	if err != nil {
		if ctxErr := context.Canceled; err == ctxErr || strings.Contains(err.Error(), "context canceled") {
			a.idxNotice = "已停止"
		} else {
			a.idxErr = err.Error()
			a.idxNotice = ""
		}
		return
	}
	if verifyOnly {
		a.idxNotice = fmt.Sprintf("整树校验完成，共 %d 项", a.idxTotal)
	} else {
		a.idxNotice = fmt.Sprintf("索引完成，共 %d 项", a.idxTotal)
	}
	// 当前在云端某目录则刷新视图（SyncAll 用差量，当前目录大概率有变化）
	if a.cloud.cwd == "." {
		entries, _, _ := a.store.List(context.Background(), ".")
		a.cloud.entries = entries
	} else {
		a.refreshPane(a.cloud)
		a.verifyDirAsync(a.cloud.cwd)
	}
}

// stopIndexJob 用户点击"停止"。
func (a *App) stopIndexJob() {
	if a.idxCancel != nil {
		a.idxNeedStop = true
		a.idxCancel()
	}
}

// verifyTree 逐层校验 depth 层（根为第 1 层）：每层 PROPFIND 后按 verify 宽限
// 确认，同时向未访问的子目录递归。返回 (确认新增数, 确认移除数, 云端是否不可达)。
// 复用 verifyDirAsync 的确认逻辑（该函数在 mu 锁内做判断，本函数顺序调用即可）。
func (a *App) verifyTree(ctx context.Context, root string, depth int) (adds, dels int, missing bool) {
	type job struct {
		dir   string
		level int
	}
	jobs := []job{{root, 1}}
	for len(jobs) > 0 {
		j := jobs[0]
		jobs = jobs[1:]
		add, del, err := a.verifyDirOnce(ctx, j.dir)
		logf("[校验] %s: +%d -%d err=%v", j.dir, add, del, err)
		if err != nil {
			return adds, dels, true
		}
		adds += add
		dels += del
		if j.level < depth {
			entries, ok, _ := a.store.List(ctx, j.dir)
			if ok {
				for _, e := range entries {
					if e.IsDir {
						jobs = append(jobs, job{e.Path, j.level + 1})
					}
				}
			}
		}
	}
	return adds, dels, false
}

// verifyDirOnce 对单目录做启动校验：PROPFIND 两次（隔 2 秒），只应用两次
// 快照一致的差异——新增须两次都在，缺失须两次都缺。启动校验是一次性后台
// 任务，没有 verifyDirAsync 的跨轮宽限，而 123 盘相邻两次 PROPFIND 结果
// 可能漂移（实测抖动窗口达数秒），单次快照不可直接采信。两次快照完全相同
// 时跳过第二次请求。
func (a *App) verifyDirOnce(ctx context.Context, dir string) (adds, dels int, err error) {
	cloud, err := a.fs.List(ctx, dir)
	if err != nil {
		return 0, 0, err
	}
	cloudSet := map[string]vfs.Info{}
	for _, e := range cloud {
		cloudSet[e.Path] = e
	}
	cached, _, _ := a.store.List(ctx, dir)
	cachedSet := map[string]vfs.Info{}
	for _, c := range cached {
		cachedSet[c.Path] = c
	}
	// 先算差异候选，有差异才复核
	var addCandidates []vfs.Info
	var goneCandidates []string
	for _, e := range cloud {
		if a.store.Tombstoned(ctx, e.Path, tombstoneTTL) {
			continue
		}
		if c, ok := cachedSet[e.Path]; ok &&
			c.Size == e.Size && c.ETag == e.ETag && c.IsDir == e.IsDir {
			continue // 无变化
		}
		addCandidates = append(addCandidates, e)
	}
	for _, c := range cached {
		if _, ok := cloudSet[c.Path]; !ok {
			goneCandidates = append(goneCandidates, c.Path)
		}
	}
	if len(addCandidates) == 0 && len(goneCandidates) == 0 {
		return 0, 0, nil
	}
	select {
	case <-ctx.Done():
		return 0, 0, ctx.Err()
	case <-time.After(2 * time.Second):
	}
	cloud2, err := a.fs.List(ctx, dir)
	if err != nil {
		return 0, 0, err // 复核失败不应用，宁保守
	}
	cloudSet2 := map[string]vfs.Info{}
	for _, e := range cloud2 {
		cloudSet2[e.Path] = e
	}
	for _, e := range addCandidates {
		if c, ok := cloudSet2[e.Path]; ok &&
			c.Size == e.Size && c.ETag == e.ETag && c.IsDir == e.IsDir {
			_ = a.store.Put(ctx, e)
			adds++
		}
	}
	for _, path := range goneCandidates {
		if _, ok := cloudSet2[path]; !ok {
			_ = a.store.Delete(ctx, path)
			dels++
		}
	}
	return adds, dels, nil
}

// ---------- 视图 ----------

func (a *App) view(c *ui.Context) {
	a.toolbar(c)
	// 底部面板（传输/记录/索引）用 SplitVertical：first 是双栏区，second 是
	// 面板，分隔条可拖动调整面板高度（*size 为面板高度，DIP）
	if a.showTrans {
		ui.SplitVertical(c, &a.panelHeight,
			func() {
				// Stretch：Row 默认垂直居中、不拉伸子项，paneView 的内容高度
				// 会成为 Row 的最小高度，把面板底部推出窗口外
				ui.Row(c).Grow(1).AlignItems(ui.Stretch).Children(func() {
					a.paneView(c, a.local, "本地文件", icons.Disk)
					a.paneView(c, a.cloud, "123 网盘", icons.Cloud)
				})
			},
			func() {
				switch a.panelKind {
				case 1:
					a.historyPanel(c)
				case 2:
					a.indexPanel(c)
				default:
					a.transferPanel(c)
				}
			}).SplitSecond().SplitLimits(ui.SplitLimits{SecondMin: 120, SecondMax: 480}).Fill()
	} else {
		ui.Row(c).Grow(1).Children(func() {
			a.paneView(c, a.local, "本地文件", icons.Disk)
			a.paneView(c, a.cloud, "123 网盘", icons.Cloud)
		})
	}
	// 空格预览：QuickLook 习惯——选中文件按空格弹出，开着时再按关闭。
	// 焦点元素（输入框等）吃掉的空格不会到这里。
	if c.Shortcut(0, ui.KeySpace) {
		a.togglePreview()
	}
	// 左右键导航：左回上级目录，右进选中的文件夹（作用于最近操作的栏，
	// 与空格预览同源）。焦点元素吃掉的键不会到这里。
	if c.Shortcut(0, ui.KeyLeft) {
		a.stepDir(-1)
	}
	if c.Shortcut(0, ui.KeyRight) {
		a.stepDir(1)
	}
	a.dialogs(c)
	a.previewView(c)
}

// enterKbNav 进入键盘导航态：隐藏表格行悬浮灰底（悬浮色会盖住蓝色选
// 中色）。基准坐标置 NaN——指针操作后多半就停在表上，位置是现成的，
// 不能当成"鼠标动了"而立刻退出；之后真的移动才退出。
func (a *App) enterKbNav() {
	a.kbNav = true
	a.local.lastMouseX, a.local.lastMouseY = float32(math.NaN()), float32(math.NaN())
	a.cloud.lastMouseX, a.cloud.lastMouseY = float32(math.NaN()), float32(math.NaN())
}

// stepDir 左右键目录导航：-1 回上级（已在根则不动），+1 进入最近操作
// 栏当前选中的文件夹（文件不响应）。导航后恢复选中：进入下级默认选
// 第一个条目，回到上级选中刚才所在的那个子目录。
func (a *App) stepDir(dir int) {
	a.enterKbNav()
	p := a.local
	if a.lastPane == "cloud" {
		p = a.cloud
	}
	if dir < 0 {
		if p.cwd != "." {
			p.selectOnLoad = p.cwd // 回上级后选中刚才所在的子目录
			a.navigatePane(p, parentDir(p.cwd))
		}
		return
	}
	if p.selected >= 0 && p.selected < len(p.entries) {
		if e := p.entries[p.selected]; e.IsDir {
			p.selectOnLoad = "-" // 进入下级后默认选第一个条目
			a.navigatePane(p, e.Path)
		}
	}
}

// applySelectOnLoad 目录加载完成后应用待选中项（左右键导航的恢复），
// 匹配不到（目录刚被删等）就回落到第一项。条目还没加载出来时不消费
// selectOnLoad（本地栏异步加载的空帧会先到这里），等加载完的那帧再应用。
func (a *App) applySelectOnLoad(p *pane, entries []vfs.Info) {
	if len(entries) == 0 {
		return
	}
	want := p.selectOnLoad
	p.selectOnLoad = ""
	sel := 0
	if want != "" && want != "-" {
		for i, e := range entries {
			if e.Path == want {
				sel = i
				break
			}
		}
	}
	p.selected = sel
	p.selPath = entries[sel].Path
	p.chosen.Clear()
	p.chosen.Add(entries[sel].Path)
	// 调用点在 paneFiles 排序之后，表状态本帧已建好，直接同步与滚动
	if p.tableState != nil {
		p.tableState.Choose(sel)
		p.tableState.ScrollIntoView(sel)
	}
}

// toolbar 顶部全局工具栏（作用于选中的一侧；简化：云端操作放云端栏头）。
func (a *App) toolbar(c *ui.Context) {
	ui.Toolbar(c, func() {
		// 进度、记录是两个独立面板：panelKind 记录当前显示的面板，
		// 再次点击同一按钮收起，点另一按钮切换
		if ui.Button(c.Key("trans-toggle"), "进度").Clicked() {
			if a.showTrans && a.panelKind == 0 {
				a.showTrans = false
			} else {
				a.panelKind = 0
				a.showTrans = true
			}
		}
		if ui.Button(c.Key("history-toggle"), "记录").Clicked() {
			if a.showTrans && a.panelKind == 1 {
				a.showTrans = false
			} else {
				a.panelKind = 1
				a.showTrans = true
			}
		}
		if ui.Button(c.Key("index-toggle"), "索引").Clicked() {
			if a.showTrans && a.panelKind == 2 {
				a.showTrans = false
			} else {
				a.panelKind = 2
				a.showTrans = true
			}
		}
		if ui.Button(c.Key("settings"), "设置").Clicked() {
			a.mcpPortText = fmt.Sprintf("%d", a.cfg.MCPPort)
			a.startDirText = a.cfg.LocalStartDir
			mb := a.cfg.TextPreviewMB
			if mb <= 0 {
				mb = 5
			}
			a.previewMBText = fmt.Sprintf("%d", mb)
			a.win.Update(func() { a.showMCPSet = true })
		}
		ui.Spacer(c)
		t := c.Theme()
		ui.Icon(c, icons.Cloud).Size(14, 14).TextColor(t.TextMuted)
		ui.Text(c, "本地 ⇄ 123 网盘").FontSize(12).TextColor(t.TextMuted)
	})
}

// cloudDrag 云端栏拖出的值：要上传/下载的云端 vpath 列表。
type cloudDrag struct{ Paths []string }

// paneView 一侧栏：标题行 + 操作按钮 + 文件表 + 状态行。
// 整栏是对方的放置目标：本地栏接收云端拖出（下载），云端栏接收本地拖出（上传）
// 与 Finder 拖入的文件。
func (a *App) paneView(c *ui.Context, p *pane, title string, icon *ui.SVG) {
	t := c.Theme()
	col := ui.Column(c).Grow(1).Fill().MinWidth(360).MinHeight(0).Border(1, t.Border)
	a.setupDrop(c, p, col)
	col.Children(func() {
		// 栏头
		ui.Row(c).Padding(8, 12).Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Icon(c, icon).Size(16, 16).TextColor(t.Accent)
			ui.Text(c, title).Bold()
			if p.loading {
				ui.Spinner(c)
			}
			ui.Spacer(c)
			if ui.Button(c.Key(p.side+"-refresh"), "刷新").Clicked() {
				a.refreshPane(p)
				if p.side == "cloud" {
					// 手动刷新强制以云端为准：清掉该目录缓存与墓碑后全量
					// 重拉，绕过确认宽限与墓碑——用户显式要求最新数据
					a.forceRefreshCloud(p.cwd)
				}
			}
			if ui.Button(c.Key(p.side+"-up"), "上级").Disabled(p.cwd == ".").Clicked() {
				a.navigatePane(p, parentDir(p.cwd))
			}
		})
		// 云端操作全部在右键菜单中（行右键/空白右键），不再放按钮行
		// 搜索
		ui.Row(c).Padding(0, 12).Gap(6).Children(func() {
			ui.SearchField(c, &p.query).Placeholder(searchPlaceholder(p.side)).Grow(1)
			if p.query != "" && !p.searching {
				p.searching = true
				a.searchPane(p)
			}
		})
		// 文件区
		a.paneFiles(c, p)
		// 状态行
		ui.Box(c).FillWidth().Height(1).Background(t.Border)
		ui.Row(c).Padding(6, 12).Gap(12).Shrink(0).Children(func() {
			dir := p.cwd
			if dir == "." {
				dir = "根目录"
			}
			if p.side == "local" {
				dir = "/" + dir
			}
			ui.Icon(c, icons.Folder).Size(12, 12).TextColor(t.TextMuted)
			ui.Text(c, dir).TextColor(t.TextMuted).SingleLine()
			ui.Spacer(c)
			if p.loadErr != "" {
				ui.Icon(c, icons.X).Size(12, 12).TextColor(t.Danger)
				ui.Text(c, p.loadErr).TextColor(t.Danger).SingleLine()
			} else if p.query != "" {
				ui.Textf(c, "搜索 %q · %d 项", p.query, len(p.results)).TextColor(t.TextMuted)
			} else {
				ui.Textf(c, "%d 项", len(p.entries)).TextColor(t.TextMuted)
			}
		})
	})
}

// saveSortState 把某栏的排序状态持久化到 config（下次启动恢复）。
func (a *App) saveSortState(p *pane) {
	if p.side == "local" {
		a.cfg.LocalSortCol, a.cfg.LocalSortDesc = p.sortCol, p.sortDesc
	} else {
		a.cfg.CloudSortCol, a.cfg.CloudSortDesc = p.sortCol, p.sortDesc
	}
	if err := a.cfg.Save(); err != nil {
		logf("配置保存失败: %v", err)
	}
}

// sortEntries 就地排序条目，完全按当前排序列比较（目录不特殊处理，
// 与文件混排——Finder 的修改时间视图行为）。默认列（名称）大小写不敏感。
func sortEntries(entries []vfs.Info, col string, desc bool) {
	sort.SliceStable(entries, func(i, j int) bool {
		a, b := entries[i], entries[j]
		var less bool
		switch col {
		case "大小":
			less = a.Size < b.Size
		case "修改时间":
			less = a.ModTime.Before(b.ModTime)
		default:
			less = strings.ToLower(a.Name) < strings.ToLower(b.Name)
		}
		if desc {
			return !less && !equalEntry(a, b, col)
		}
		return less
	})
}

// equalEntry 判断两条目在当前排序列上是否相等（倒序时相等的元素不反转）。
func equalEntry(a, b vfs.Info, col string) bool {
	switch col {
	case "大小":
		return a.Size == b.Size
	case "修改时间":
		return a.ModTime.Equal(b.ModTime)
	default:
		return strings.EqualFold(a.Name, b.Name)
	}
}

// paneFiles 某栏的文件表（或搜索结果）。
func (a *App) paneFiles(c *ui.Context, p *pane) {
	entries := p.entries
	if p.query != "" {
		entries = p.results
	}
	if p.loadErr != "" && p.query == "" {
		ui.Text(c, "加载失败: "+p.loadErr).TextColor(c.Theme().Danger).Padding(16)
		return
	}
	n := len(entries)
	sel := p.selected
	if p.tableState == nil {
		p.tableState = &ui.ListState{Selected: &sel}
	} else {
		p.tableState.Selected = &sel
	}
	// 键盘导航态：用 Themed 隐藏行悬浮灰底（SurfaceHover 换成背景色）。
	// 壳必须恒定存在——kbNav 关时传 nil（普通 Column），否则表格的元素
	// 树每帧在"有壳/无壳"间切换，mygo 视作表格重建，键盘移动丢帧
	var noHover *ui.Theme
	if a.kbNav {
		base := *c.Theme()
		base.SurfaceHover = c.Theme().Background
		noHover = &base
	}
	ui.Themed(c, noHover).Grow(1).Fill().Children(func() {
		a.paneFilesTable(c, p, entries, n, &sel)
	})
}

// paneFilesTable 表本体（含右键菜单、双击/回车打开、选中提交）。
// kbNav 时经 Themed 包裹调用以隐藏悬浮色；鼠标移动由 mouseMoves 检测。
func (a *App) paneFilesTable(c *ui.Context, p *pane, entries []vfs.Info, n int, selPtr *int) {
	sel := *selPtr
	t := c.Theme()
	cols := []ui.TableColumn{
		{Title: "名称", Sortable: true},
		{Title: "大小", Width: 80, Align: ui.End, Sortable: true},
		{Title: "修改时间", Width: 150, Sortable: true},
	}
	state := p.tableState
	// 表头排序：框架管理 state.Sort（点击 Sortable 列头切换正/倒序并显示
	// 箭头），应用读它排序数据；sortCol/sortDesc 持久化到 config。
	if state.Sort == nil {
		state.Sort = &ui.SortOrder{Column: p.sortCol, Descending: p.sortDesc}
	} else if state.Sort.Column != p.sortCol || state.Sort.Descending != p.sortDesc {
		p.sortCol = state.Sort.Column
		p.sortDesc = state.Sort.Descending
		a.saveSortState(p)
		// 排序变化后滚回顶部：排序后的第一行在顶部，视口停在原处会让用户
		// 以为"展示的是最下面的"
		state.ScrollTo(0, ui.Start)
	}
	sortEntries(entries, p.sortCol, p.sortDesc)
	// 左右键导航恢复的选中：在排序后的 entries 上按路径匹配（排序前行号
	// 会错位，导致上下键从错误的行开始跳）。加载中不应用——本地栏异步
	// 加载完成前 entries 还是旧目录的内容。
	if p.selectOnLoad != "" && p.query == "" && !p.loading {
		a.applySelectOnLoad(p, entries)
	}
	// 多选：键用 vpath，随条目走；Cmd/Ctrl 点击切换、Shift 范围选择由
	// 框架内建。单选（Selected）仍是"当前行"，双击/回车用它打开。
	state.Key = func(i int) any {
		if i < 0 || i >= n {
			return ""
		}
		return entries[i].Path
	}
	state.Selection = &p.chosen
	state.MenuKeepsSelection = true
	// 拖出行：本地栏拖出本地绝对路径（FileData 可直接给 Finder/云端栏），
	// 云端栏拖出云端 vpath（由本栏或对栏的 Drop 接收）
	state.DragRows = func(rows []int) any {
		if len(rows) == 0 {
			return nil
		}
		if p.side == "local" {
			paths := make([]string, 0, len(rows))
			for _, r := range rows {
				if r < n {
					paths = append(paths, localPath(entries[r].Path))
				}
			}
			return paths
		}
		vps := make([]string, 0, len(rows))
		for _, r := range rows {
			if r < n {
				vps = append(vps, entries[r].Path)
			}
		}
		return cloudDrag{Paths: vps}
	}
	state.DragLabel = func(rows []int) string {
		if len(rows) == 0 || rows[0] >= n {
			return ""
		}
		name := entries[rows[0]].Name
		if len(rows) > 1 {
			name = fmt.Sprintf("%s 等 %d 项", name, len(rows))
		}
		return name
	}
	openRow := -1
	table := ui.Table(c, state, cols, n, func(row, col int) {
		e := entries[row]
		// 双击在行上直接触发打开（不依赖选中状态，避免双击先选中、
		// 下一帧才提交导致的"要点两次"）；右键菜单挂在单元格上
		cell := ui.Box(c).FillWidth()
		cell.Children(func() {
			switch col {
			case 0:
				ic := icons.FileIcon(e.Name)
				if e.IsDir {
					ic = icons.FolderIcon(e.Name)
				}
				// Material 图标自带颜色，用 Image（按 SVG 自身颜色渲染）；
				// Icon 会按文字色渲染成单色
				ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
					ui.Image(c, ic).Size(15, 15)
					ui.Text(c, e.Name).SingleLine()
				})
			case 1:
				if !e.IsDir {
					ui.Text(c, a.fmtSize(e.Size)).TextColor(t.Text)
				} else if sz, ok := a.dirSize(p, e); ok {
					ui.Text(c, a.fmtSize(sz)).TextColor(t.Text)
				} else {
					ui.Text(c, "…").TextColor(t.TextMuted)
				}
			case 2:
				ui.Text(c, e.ModTime.Format("2006-01-02 15:04")).SingleLine()
			}
		})
		a.rowContextMenu(c, cell, p, e)
		if cell.RowDoubleClicked() {
			openRow = row
		}
	}).Grow(1).Fill().MinHeight(0)
	// 键盘导航态下检测鼠标移动：PointerPosition 要求元素追踪指针，鼠标
	// 在表上移动会重建视图——读到位置变了就退出键盘态，恢复悬浮高亮。
	// lastMouseX 为 NaN 表示还没有基准位置：第一次只记录不退出（键盘操
	// 作后指针仍停在表上，位置是现成的，不能当成"鼠标动了"）
	if a.kbNav {
		if x, y, over := table.PointerPosition(); over {
			if p.lastMouseX != p.lastMouseX { // NaN：尚无基准
				p.lastMouseX, p.lastMouseY = x, y
			} else if x != p.lastMouseX || y != p.lastMouseY {
				p.lastMouseX, p.lastMouseY = x, y
				a.kbNav = false
			}
		}
	}
	// 右键空白处（未落在行 cell 上）也弹菜单：有多选时弹行菜单（批量
	// 操作选中项，Finder 习惯——选中块内列间空白也按行处理），否则按
	// 当前目录操作
	table.PopoverMenu(func(m *ui.Menu) {
		if es := p.chosenEntries(entries); len(es) > 0 {
			rp := closurePane{p, es[len(es)-1]}
			if p.side == "local" {
				a.rowMenu(c, rp, m)
			} else {
				a.cloudRowMenu(c, rp, m)
			}
			return
		}
		a.blankMenuItems(m, p)
	}, a.menuLook(c))
	// 表构建期间，表格的按键移动经 tableState.Selected（指向 paneFiles
	// 的 sel）写回；这里重新读回，下面的提交逻辑才能看到新行号——用
	// 开头复制的旧值会丢掉表格的移动（表现为选中卡住不动）
	sel = *selPtr
	if table.Submitted() {
		openRow = sel
	}
	if sel != p.selected {
		p.selected = sel
		a.lastPane = p.side
		// 选择变化（点击或表格内建上下键移动）：进入键盘导航态——悬浮
		// 灰底会盖住蓝色选中色，选择后指针多半就停在这行上，让蓝色露出
		// 来；指针再移动即恢复悬浮
		a.enterKbNav()
		if sel >= 0 && sel < n {
			p.selPath = entries[sel].Path
		}
	}
	if openRow >= 0 && openRow < n {
		e := entries[openRow]
		if e.IsDir {
			a.navigatePane(p, e.Path)
		} else if p.side == "cloud" {
			a.openRemoteFile(e)
		} else {
			a.openLocalFile(e.Path)
		}
	}
}

// closurePane 行右键菜单闭包需要的最小信息（菜单打开时才跑）。
type closurePane struct {
	p *pane
	e vfs.Info
}

// chosenEntries 返回当前多选的条目（按表格顺序）。选中集合为空或只有
// 一行时，回落到当前行（p.selected），保证右键菜单始终有操作对象。
func (p *pane) chosenEntries(entries []vfs.Info) []vfs.Info {
	if p.chosen.Len() == 0 {
		if p.selected >= 0 && p.selected < len(entries) {
			return []vfs.Info{entries[p.selected]}
		}
		return nil
	}
	out := make([]vfs.Info, 0, p.chosen.Len())
	for i, e := range entries {
		if p.chosen.Has(e.Path) {
			out = append(out, entries[i])
		}
	}
	return out
}

// menuLook 自绘右键菜单的样式（PopoverMenu）：比系统菜单更圆润现代的
// 面板与行。t 在菜单构建时捕获，每帧重建，主题切换后自然跟随。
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
		for _, e := range es {
			a.uploadPath(localPath(e.Path), a.cloud.cwd, false)
		}
		a.showTrans = true
	}).Icon(icons.MenuUpload)
	item("上传并删本地", func() {
		for _, e := range es {
			a.uploadPath(localPath(e.Path), a.cloud.cwd, true)
		}
		a.showTrans = true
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
	item("移到废纸篓", func() {
		for _, e := range es {
			a.trashLocalEntry(e)
		}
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
		item("重命名…", func() { a.renameMode, a.renameName = true, es[0].Name }).Icon(icons.MenuEdit)
	}
	item("删除", func() {
		for _, e := range es {
			a.deleteCloudEntry(e)
		}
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
	if p.side == "local" {
		if m.Item("上传文件到云端").Icon(icons.MenuUpload).Chosen() {
			a.pickAndUpload(false, false)
		}
		if m.Item("上传文件夹到云端").Icon(icons.MenuFolder).Chosen() {
			a.pickAndUpload(true, false)
		}
		if m.Item("上传并删本地…").Icon(icons.MenuUpload).Chosen() {
			a.pickAndUpload(false, true)
		}
	} else {
		if m.Item("新建文件夹").Icon(icons.MenuFolderPlus).Chosen() {
			a.win.Update(func() { a.newDir, a.newDirName = true, "" })
		}
		if m.Item("上传文件到当前目录").Icon(icons.MenuUpload).Chosen() {
			a.pickAndUpload(false, false)
		}
	}
	m.Separator()
	if m.Item("刷新").Icon(icons.MenuRefresh).Chosen() {
		a.refreshPane(p)
		if p.side == "cloud" {
			// 同上：手动刷新强制以云端为准
			a.forceRefreshCloud(p.cwd)
		}
	}
}

// trashLocalEntry 把本地条目移入废纸篓并刷新本地栏。
func (a *App) trashLocalEntry(e vfs.Info) {
	go func() {
		if err := transfer.TrashLocal(localPath(e.Path)); err != nil {
			logf("移到废纸篓失败 %s: %v", e.Path, err)
			return
		}
		a.win.Update(func() { a.refreshPane(a.local) })
	}()
}

// deleteCloudEntry 删除云端条目（递归）并同步缓存、刷新云端栏。
func (a *App) deleteCloudEntry(e vfs.Info) {
	go func() {
		if err := a.fs.Delete(context.Background(), e.Path); err != nil {
			logf("删除失败 %s: %v", e.Path, err)
			return
		}
		_ = a.store.Delete(context.Background(), e.Path)
		a.win.Update(func() { a.refreshPane(a.cloud) })
	}()
}

// applyRename 应用云端重命名：vfs.Rename + 缓存级联 + 刷新。
func (a *App) applyRename() {
	a.renameMode = false
	name := strings.TrimSpace(a.renameName)
	if name == "" || a.cloud.selPath == "" || name == filepath.Base(a.cloud.selPath) {
		return
	}
	old := a.cloud.selPath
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
	go func() {
		if err := a.fs.Rename(context.Background(), old, target); err != nil {
			logf("重命名失败 %s → %s: %v", old, target, err)
			return
		}
		_ = a.store.Rename(context.Background(), old, target)
		a.win.Update(func() { a.refreshPane(a.cloud) })
	}()
}

// infoRow 详细信息对话框里的键值行。
func (a *App) infoRow(c *ui.Context, key, val string) {
	t := c.Theme()
	ui.Row(c).Gap(12).Padding(3, 0).Children(func() {
		ui.Text(c, key).TextColor(t.TextMuted).Width(72).Shrink(0).SingleLine()
		ui.Text(c, val).Grow(1).SingleLine().Shrink(1)
	})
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

// dirSize 文件夹的递归大小：命中缓存直接返回；未命中显示占位并在后台
// 统计（本地递归目录，云端查缓存索引树），完成后 Invalidate 刷新。
// ok=false 表示尚在统计，调用方显示占位符。
func (a *App) dirSize(p *pane, e vfs.Info) (int64, bool) {
	key := p.side + "/" + e.Path
	a.dirMu.Lock()
	if sz, ok := a.dirSizes[key]; ok {
		a.dirMu.Unlock()
		if sz < 0 {
			return 0, false // 统计中
		}
		return sz, true
	}
	if a.dirSizes == nil {
		a.dirSizes = map[string]int64{}
	}
	a.dirSizes[key] = -1
	a.dirMu.Unlock()

	side, path, win := p.side, e.Path, a.win
	go func() {
		var info previewDirInfo
		if side == "local" {
			info = statLocalDir(localPath(path))
		} else {
			info = statCloudDir(a.store, path)
		}
		a.dirMu.Lock()
		a.dirSizes[key] = info.size
		a.dirMu.Unlock()
		win.Update(func() {}) // 触发重绘，让 "…" 换成数字
	}()
	return 0, false
}

// transferPanel 底部停靠的传输队列面板：横向排开任务，活跃在前，
// 每项含状态图标、进度条、百分比/速度。
func (a *App) transferPanel(c *ui.Context) {
	t := c.Theme()
	tasks := a.tq.Tasks()
	active := a.tq.ActiveCount()

	// 活跃（进行中/等待）在前，其后按状态：失败 > 完成 > 取消
	rank := func(tk transfer.Task) int {
		switch tk.State {
		case transfer.StateRunning, transfer.StateVerifying, transfer.StatePending:
			return 0
		case transfer.StateFailed:
			return 1
		case transfer.StateDone:
			return 2
		default:
			return 3
		}
	}
	sorted := make([]transfer.Task, len(tasks))
	copy(sorted, tasks)
	sort.SliceStable(sorted, func(i, j int) bool { return rank(sorted[i]) < rank(sorted[j]) })

	ui.Column(c).Grow(1).Fill().Border(1, t.Border).Background(t.Background).Children(func() {
		// 标题：状态摘要 + 关闭（进度/记录已拆为两个独立面板，面板内不再有 Tab）
		ui.Row(c).Padding(8, 14).Gap(10).AlignItems(ui.Center).Children(func() {
			if active > 0 {
				ui.Spinner(c)
				ui.Textf(c, "传输 %d 个进行中", active).TextColor(t.TextMuted)
			} else {
				ui.Text(c, "传输全部完成").TextColor(t.Success)
			}
			ui.Spacer(c)
			if ui.Button(c.Key("trans-close"), "×").Clicked() {
				a.showTrans = false
			}
		})
		if len(sorted) == 0 {
			ui.Column(c).Grow(1).Fill().Justify(ui.Center).AlignItems(ui.Center).Children(func() {
				ui.Text(c, "暂无传输任务").TextColor(t.TextMuted)
			})
		} else {
			// 一行一个任务，纵向滚动
			ui.Scroll(c).Grow(1).Fill().Padding(0, 8, 8, 8).Children(func() {
				ui.Column(c).Fill().Gap(4).Children(func() {
					for i := range sorted {
						a.transferCard(c, sorted[i])
					}
				})
			})
		}
		// 进度 Tab 专属操作
		if active > 0 {
			ui.Row(c).Padding(0, 14, 8, 8).Justify(ui.End).Children(func() {
				if ui.Button(c.Key("clear"), "清除已完成").Clicked() {
					a.tq.ClearFinished()
				}
			})
		}
	})
}

// transferCard 底部面板里的单个传输任务行。
func (a *App) transferCard(c *ui.Context, tk transfer.Task) {
	t := c.Theme()
	stateText, stateColor := a.transState(tk, t)
	ui.Row(c).Fill().Padding(6, 10).Gap(10).AlignItems(ui.Center).Border(1, t.Border).Background(t.Surface).Children(func() {
		ic, iconColor := icons.Upload, t.Accent
		switch {
		case tk.Kind == "download":
			ic, iconColor = icons.Download, t.Accent
		case tk.State == transfer.StateDone:
			ic, iconColor = icons.Check, t.Success
		case tk.State == transfer.StateFailed:
			ic, iconColor = icons.X, t.Danger
		case tk.State == transfer.StateCanceled:
			ic, iconColor = icons.Dash, t.TextMuted
		}
		ui.Icon(c, ic).Size(14, 14).TextColor(iconColor)
		ui.Text(c, filepath.Base(tk.Remote)).Grow(1).SingleLine()
		// 进行中：进度条 + 已传/总量 + 速度；失败：错误信息
		switch tk.State {
		case transfer.StateRunning, transfer.StateVerifying:
			if tk.Size > 0 {
				frac := float64(tk.Done) / float64(tk.Size)
				ui.Textf(c, "%s / %s", a.fmtSize(tk.Done), a.fmtSize(tk.Size)).FontSize(11).TextColor(t.TextMuted).SingleLine()
				ui.Progress(c, frac).Width(120).Height(4)
				if speed := a.transSpeed(tk); speed != "" {
					ui.Text(c, speed).FontSize(11).TextColor(t.TextMuted).SingleLine()
				} else {
					ui.Textf(c, "%.0f%%", frac*100).FontSize(11).TextColor(t.TextMuted)
				}
			} else {
				ui.Progress(c, -1).Width(120).Height(4)
			}
		case transfer.StateFailed:
			if tk.Err != "" {
				ui.Text(c, tk.Err).FontSize(11).TextColor(t.Danger).Grow(2).SingleLine()
			}
		}
		ui.Text(c, stateText).TextColor(stateColor).FontSize(11).SingleLine()
		if tk.State == transfer.StateRunning || tk.State == transfer.StatePending {
			if ui.Button(c.Key(fmt.Sprintf("cancel-%d", tk.ID)), "取消").Clicked() {
				a.tq.Cancel(tk.ID)
			}
		}
	})
}

// transState 任务状态文案与颜色。
func (a *App) transState(tk transfer.Task, t *ui.Theme) (string, ui.Color) {
	switch tk.State {
	case transfer.StateDone:
		return "完成", t.Success
	case transfer.StateFailed:
		return "失败", t.Danger
	case transfer.StateCanceled:
		return "已取消", t.TextMuted
	case transfer.StatePending:
		return "等待中", t.TextMuted
	case transfer.StateVerifying:
		return "校验中", t.TextMuted
	default:
		return "", t.TextMuted
	}
}

// transSpeed 任务进行中的传输速度（基于 StartedAt 平均速度）。
func (a *App) transSpeed(tk transfer.Task) string {
	if tk.StartedAt.IsZero() || tk.Done <= 0 {
		return ""
	}
	secs := time.Since(tk.StartedAt).Seconds()
	if secs < 1 {
		return ""
	}
	return fmt.Sprintf("%s/s · %.0f%%", a.fmtSize(int64(float64(tk.Done)/secs)), float64(tk.Done)/float64(tk.Size)*100)
}

// historyPanel 底部传输记录面板：已完成/失败/取消的任务（最新在前）。
func (a *App) historyPanel(c *ui.Context) {
	t := c.Theme()
	// 方向：最早 → 最近
	timeOf := func(tk transfer.Task) time.Time { return tk.StartedAt }
	sorted := make([]transfer.Task, len(a.transHistory))
	copy(sorted, a.transHistory)
	sort.SliceStable(sorted, func(i, j int) bool {
		return timeOf(sorted[i]).After(timeOf(sorted[j]))
	})

	ui.Column(c).Grow(1).Fill().Border(1, t.Border).Background(t.Background).Children(func() {
		ui.Row(c).Padding(8, 14).Gap(10).AlignItems(ui.Center).Children(func() {
			ui.Text(c, "传输记录").Bold()
			ui.Textf(c, "%d 条", len(sorted)).TextColor(t.TextMuted)
			ui.Spacer(c)
			if ui.Button(c.Key("history-clear"), "清空记录").Clicked() {
				a.transHistory = nil
			}
			if ui.Button(c.Key("trans-close"), "×").Clicked() {
				a.showTrans = false
			}
		})
		if len(sorted) == 0 {
			ui.Column(c).Grow(1).Fill().Justify(ui.Center).AlignItems(ui.Center).Children(func() {
				ui.Text(c, "暂无传输记录").TextColor(t.TextMuted)
			})
		} else {
			// 一行一条记录，纵向滚动
			ui.Scroll(c).Grow(1).Fill().Padding(0, 8, 8, 8).Children(func() {
				ui.Column(c).Fill().Gap(4).Children(func() {
					for i := range sorted {
						a.historyCard(c, sorted[i])
					}
				})
			})
		}
	})
}

// historyCard 传输记录里的单条行。
func (a *App) historyCard(c *ui.Context, tk transfer.Task) {
	t := c.Theme()
	stateText, stateColor := a.transState(tk, t)
	when := tk.StartedAt
	if when.IsZero() {
		when = time.Now()
	}
	ui.Row(c).Fill().Padding(6, 10).Gap(10).AlignItems(ui.Center).Border(1, t.Border).Background(t.Surface).Children(func() {
		ic, iconColor := icons.Upload, t.Accent
		switch {
		case tk.Kind == "download":
			ic, iconColor = icons.Download, t.Accent
		case tk.State == transfer.StateDone:
			ic, iconColor = icons.Check, t.Success
		case tk.State == transfer.StateFailed:
			ic, iconColor = icons.X, t.Danger
		case tk.State == transfer.StateCanceled:
			ic, iconColor = icons.Dash, t.TextMuted
		}
		ui.Icon(c, ic).Size(14, 14).TextColor(iconColor)
		name := filepath.Base(tk.Remote)
		if tk.Kind == "upload" {
			name = filepath.Base(tk.Local)
		}
		ui.Text(c, name).Grow(1).SingleLine()
		if tk.State == transfer.StateFailed && tk.Err != "" {
			ui.Text(c, tk.Err).FontSize(11).TextColor(t.Danger).Grow(2).SingleLine()
		} else if tk.Size > 0 {
			ui.Text(c, a.fmtSize(tk.Size)).FontSize(11).TextColor(t.TextMuted)
		}
		dir := "→ 云端"
		if tk.Kind == "download" {
			dir = "→ 本地"
		}
		ui.Text(c, dir).FontSize(11).TextColor(t.TextMuted).SingleLine()
		ui.Textf(c, "%s %s", stateText, when.Format("15:04")).FontSize(11).TextColor(stateColor).SingleLine()
	})
}

// dialogTitle 对话框统一标题：15 号加粗，与内容留出间距。
func (a *App) dialogTitle(c *ui.Context, title string) {
	ui.Text(c, title).Bold().FontSize(15).Padding(0, 0, 8, 0)
}

// dialogActions 对话框统一的底部按钮行：左侧取消，右侧主操作。
func (a *App) dialogActions(c *ui.Context, primary string, onPrimary, onCancel func()) {
	ui.Row(c).Gap(8).Justify(ui.End).Padding(10, 0, 0, 0).Children(func() {
		if ui.Button(c, "取消").Clicked() {
			onCancel()
		}
		if ui.PrimaryButton(c, primary).Clicked() {
			onPrimary()
		}
	})
}

// dirSizeOf 只读查询文件夹大小缓存（不触发后台统计），详细信息对话框用。
func (a *App) dirSizeOf(side, path string) (int64, bool) {
	a.dirMu.Lock()
	defer a.dirMu.Unlock()
	sz, ok := a.dirSizes[side+"/"+path]
	if !ok || sz < 0 {
		return 0, false
	}
	return sz, true
}

func searchPlaceholder(side string) string {
	if side == "cloud" {
		return "搜索云端文件"
	}
	return "搜索本地文件"
}

// indexPanel 底部面板的"索引"Tab：全量索引/启动校验的进度与操作。
func (a *App) indexPanel(c *ui.Context) {
	t := c.Theme()
	last := a.store.LastIndexed(context.Background())
	ui.Column(c).Grow(1).Fill().Border(1, t.Border).Background(t.Background).Children(func() {
		ui.Row(c).Padding(8, 14).Gap(10).AlignItems(ui.Center).Children(func() {
			if a.idxRunning {
				ui.Spinner(c)
				ui.Text(c, "正在索引云端文件…").TextColor(t.TextMuted)
			} else if a.idxErr != "" {
				ui.Text(c, "索引失败").TextColor(t.Danger)
			} else if !last.IsZero() {
				ui.Icon(c, icons.Check).Size(14, 14).TextColor(t.Success)
				ui.Textf(c, "上次索引 %s", last.Format("2006-01-02 15:04")).TextColor(t.TextMuted)
			} else {
				ui.Text(c, "尚未索引").TextColor(t.TextMuted)
			}
			ui.Spacer(c)
			// 重建索引/停止放标题行：面板底部可能被双栏内容的最小高度推出窗口外
			if a.idxRunning {
				if !a.idxNeedStop {
					if ui.Button(c.Key("index-stop"), "停止").Clicked() {
						a.stopIndexJob()
					}
				} else {
					ui.Text(c, "正在停止…").TextColor(t.TextMuted)
				}
			} else if ui.PrimaryButton(c.Key("index-rebuild"), "重建索引").Clicked() {
				a.startIndexJob(false)
			}
			if ui.Button(c.Key("index-close"), "×").Clicked() {
				a.showTrans = false
			}
		})
		ui.Column(c).Grow(1).Fill().Justify(ui.Center).AlignItems(ui.Center).Gap(8).Padding(0, 24).Children(func() {
			if a.idxErr != "" {
				ui.Text(c, a.idxErr).TextColor(t.Danger).Wrap()
			}
			if a.idxRunning {
				if a.idxTotal > 0 {
					frac := float64(a.idxDone) / float64(a.idxTotal)
					ui.Progress(c, frac).Grow(1)
					ui.Textf(c, "%d / %d 项 (%.0f%%)", a.idxDone, a.idxTotal, frac*100).TextColor(t.TextMuted)
				} else {
					ui.Progress(c, -1).Grow(1)
					ui.Textf(c, "已获取 %d 项…", a.idxDone).TextColor(t.TextMuted)
				}
			} else if a.idxNotice != "" {
				ui.Icon(c, icons.Check).Size(14, 14).TextColor(t.Success)
				ui.Text(c, a.idxNotice).TextColor(t.TextMuted)
			} else if a.idxErr == "" {
				ui.Text(c, "索引用于加速云端目录浏览与搜索，不影响云端数据。").TextColor(t.TextMuted).Wrap()
			}
		})
	})
}

// setupDrop 让整栏接收对侧拖出的值。云端栏还接收 Finder 拖入的文件。
func (a *App) setupDrop(c *ui.Context, p *pane, col ui.Element) {
	t := c.Theme()
	highlight := func() {
		if a.dragOverPane(p) {
			col.Border(2, t.Accent)
		}
	}
	if p.side == "cloud" {
		// 接收本地栏拖出的本地绝对路径 → 上传
		if _, over := ui.DragOver[[]string](col); over {
			col.Border(2, t.Accent)
		}
		highlight()
		if paths, ok := ui.Drop[[]string](col); ok && len(paths) > 0 {
			a.uploadLocalPaths(paths)
		}
		// 接收 Finder 拖入的文件 → 上传
		if files := col.DroppedFiles(); len(files) > 0 {
			a.uploadLocalPaths(files)
		}
		if col.FileDragOver() {
			col.Border(2, t.Accent)
		}
		return
	}
	// 本地栏：接收云端栏拖出的云端 vpath → 下载到当前本地目录
	if _, over := ui.DragOver[cloudDrag](col); over {
		col.Border(2, t.Accent)
	}
	highlight()
	if d, ok := ui.Drop[cloudDrag](col); ok && len(d.Paths) > 0 {
		a.downloadToPane(d.Paths)
	}
}

// dragOverPane 判断是否有拖拽悬停在某一栏上（供两栏互相高亮；简单起见
// 各栏只响应直接悬停在自己身上的高亮——由 setupDrop 内 DragOver 处理）。
func (a *App) dragOverPane(p *pane) bool { return false }

// uploadLocalPaths 把一组本地路径加入上传队列（目标为云端栏当前目录）。
func (a *App) uploadLocalPaths(paths []string) {
	base := a.cloud.cwd
	for _, p := range paths {
		a.uploadPath(p, base, false)
	}
	a.showTrans = true // 拖拽传输自动展开进度面板
	a.win.Invalidate()
}

// downloadToPane 把云端路径下载到本地栏当前目录。
func (a *App) downloadToPane(remotePaths []string) {
	destBase := localPath(a.local.cwd)
	a.tq.SetFS(a.fs)
	a.tq.SetOnChange(func() { a.win.Invalidate() })
	for _, remote := range remotePaths {
		var info *vfs.Info
		for i := range a.cloud.entries {
			if a.cloud.entries[i].Path == remote {
				info = &a.cloud.entries[i]
				break
			}
		}
		if info == nil {
			continue
		}
		dest := filepath.Join(destBase, filepath.Base(remote))
		if info.IsDir {
			go func(remote string) {
				a.win.Update(func() { a.downloadTree(remote, destBase); a.showTrans = true })
			}(remote)
			continue
		}
		a.tq.EnqueueDownload(remote, dest, info.Size)
	}
	a.showTrans = true // 拖拽传输自动展开进度面板
	a.win.Invalidate()
}

// ---------- 文件操作 ----------

// openRemoteFile 云端文件用系统默认应用打开：内容缓存命中直接开，
// 未命中经传输队列下载后入缓存（下次打开/预览零下载）。
func (a *App) openRemoteFile(e vfs.Info) {
	win := a.win
	key := filecache.Key(e)
	ext := filepath.Ext(e.Name)
	go func() {
		if filecache.Has(key, ext) {
			filecache.Touch(key, ext)
			a.openLocalPath(filecache.Path(key, ext))
			return
		}
		local, err := temp.Prepare(e.Size)
		if err != nil {
			win.Update(func() { a.cloud.loadErr = "无法打开: " + err.Error() })
			return
		}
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
			// 入内容缓存（改名/复制），打开与预览共用；失败则直接开临时文件
			path, ferr := filecache.Finalize(key, ext, local)
			if ferr != nil {
				path = local
			}
			a.openLocalPath(path)
		} else {
			os.Remove(local)
			win.Update(func() { a.cloud.loadErr = "下载失败: " + e.Name })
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

// createDir 云端栏新建文件夹。
func (a *App) createDir() {
	name := strings.TrimSpace(a.newDirName)
	a.newDir = false
	if name == "" {
		return
	}
	dir := a.cloud.cwd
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
				a.refreshPane(a.cloud)
			} else {
				a.cloud.loadErr = "创建失败: " + err.Error()
			}
		})
	}()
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
			base := a.cloud.cwd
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
	base := a.cloud.cwd
	batch := a.tq.NextBatchID()
	for _, p := range a.pendingUploadPaths {
		a.uploadPathBatch(p, base, batch)
	}
	a.pendingUploadPaths = nil
	a.tq.SetBatchCompletion(batch, func(failed int) {
		if failed > 0 {
			a.win.Update(func() {
				a.cloud.loadErr = fmt.Sprintf("上传批次有 %d 个失败，本地文件已全部保留", failed)
			})
		} else {
			a.win.Update(func() { a.refreshPane(a.cloud) })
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

// startMigrate 下载云端条目到本地（多选时逐个入队），delRemote 时校验后删云端副本。
func (a *App) startMigrate(delRemote bool) {
	if len(a.migratePaths) == 0 {
		return
	}
	win := a.win
	remotes := a.migratePaths
	a.migratePaths = nil
	go func() {
		dests, err := mygo.Dialog.Open(mygo.OpenDialogOptions{Parent: win, Title: "选择下载位置", Directory: true})
		if err != nil || len(dests) == 0 {
			return
		}
		win.Update(func() {
			for _, remote := range remotes {
				a.downloadTree(remote, dests[0])
			}
			a.showTrans = true
		})
		if delRemote {
			go func() {
				deadline := time.Now().Add(2 * time.Hour)
				for time.Now().Before(deadline) {
					if a.tq.ActiveCount() == 0 {
						for _, remote := range remotes {
							_ = a.fs.Delete(context.Background(), remote)
							_ = a.store.Delete(context.Background(), remote)
						}
						win.Update(func() {
							a.refreshPane(a.cloud)
						})
						return
					}
					time.Sleep(time.Second)
				}
			}()
		}
	}()
}

// ---------- 对话框 ----------

func (a *App) dialogs(c *ui.Context) {
	// 新建文件夹（云端）
	ui.Modal(c, &a.newDir, func() {
		a.dialogTitle(c, "新建文件夹")
		if ui.TextInput(c, &a.newDirName).Width(360).Placeholder("文件夹名称").AutoFocus().Submitted() {
			a.createDir()
		}
		a.dialogActions(c, "创建", a.createDir, func() { a.newDir = false })
	})
	// 云端重命名
	ui.Modal(c, &a.renameMode, func() {
		a.dialogTitle(c, "重命名")
		if ui.TextInput(c, &a.renameName).Width(360).Placeholder("新名称").AutoFocus().Submitted() {
			a.applyRename()
		}
		a.dialogActions(c, "重命名", a.applyRename, func() { a.renameMode = false })
	})
	// 文件详细信息（本地/云端通用）
	ui.Modal(c, &a.showInfo, func() {
		t := c.Theme()
		if a.infoEntry != nil {
			e := *a.infoEntry
			kind, icon := "文件", icons.File
			if e.IsDir {
				kind, icon = "文件夹", icons.Folder
			}
			ui.Row(c).Gap(8).AlignItems(ui.Center).Padding(0, 0, 10, 0).Children(func() {
				ui.Icon(c, icon).Size(18, 18).TextColor(t.Accent)
				ui.Text(c, e.Name).Bold().FontSize(15).Grow(1).SingleLine()
				ui.Text(c, kind).TextColor(t.TextMuted)
			})
			ui.Column(c).Gap(2).Padding(4, 0).Children(func() {
				a.infoRow(c, "路径", e.Path)
				if !e.IsDir {
					a.infoRow(c, "大小", a.fmtSize(e.Size))
				} else if sz, ok := a.dirSizeOf(a.infoSide, e.Path); ok {
					a.infoRow(c, "大小", a.fmtSize(sz))
				}
				a.infoRow(c, "修改时间", e.ModTime.Format("2006-01-02 15:04:05"))
				if e.ETag != "" {
					a.infoRow(c, "ETag", e.ETag)
				}
			})
		}
		ui.Row(c).Gap(8).Justify(ui.End).Padding(8, 0, 0, 0).Children(func() {
			if ui.PrimaryButton(c, "好").Clicked() {
				a.showInfo = false
			}
		})
	})
	// 上传后删本地确认框（说明删除语义）
	ui.Modal(c, &a.confirmDeleteAfter, func() {
		a.dialogTitle(c, "上传后删除本地副本？")
		ui.Text(c, "所有文件上传成功并校验通过后，本地副本会移入废纸篓。").Wrap()
		ui.Text(c, "如有任何一个文件失败，本地文件将全部保留。").Wrap().TextColor(c.Theme().TextMuted)
		ui.Textf(c, "共 %d 个路径待上传。", len(a.pendingUploadPaths)).TextColor(c.Theme().TextMuted)
		a.dialogActions(c, "开始上传", a.confirmDeleteAfterUpload, func() {
			a.confirmDeleteAfter = false
			a.pendingUploadPaths = nil
		})
	})
	// 下载（文件或整个文件夹回本地；删云端副本请手动操作）
	ui.Modal(c, &a.confirmMigrate, func() {
		a.dialogTitle(c, "下载到本地")
		if len(a.migratePaths) == 1 {
			ui.Textf(c, "将把 %s 下载到所选位置。", a.migratePaths[0]).Wrap()
		} else {
			ui.Textf(c, "将把 %d 项下载到所选位置。", len(a.migratePaths)).Wrap()
		}
		ui.Text(c, "文件夹会递归下载整个目录树，下载并校验完成后可在云端栏手动删除副本。").Wrap().TextColor(c.Theme().TextMuted)
		a.dialogActions(c, "下载", func() {
			a.confirmMigrate = false
			a.startMigrate(false)
		}, func() { a.confirmMigrate = false })
	})
	// 设置：文件（本地启动目录）+ 扩展 → AI → 通过 MCP 连接的代理
	ui.Modal(c, &a.showMCPSet, func() {
		t := c.Theme()
		ui.Column(c).Width(560).Children(func() {
			// 标题 + 关闭
			ui.Row(c).Gap(8).AlignItems(ui.Center).Padding(0, 0, 12, 0).Children(func() {
				ui.Icon(c, icons.Gear).Size(16, 16).TextColor(t.TextMuted)
				ui.Text(c, "设置").Bold().FontSize(15)
				ui.Spacer(c)
				if ui.Button(c.Key("settings-close"), "×").Clicked() {
					a.showMCPSet = false
				}
			})
			ui.Scroll(c).MaxHeight(460).Children(func() {
				ui.Column(c).Fill().Gap(2).Children(func() {
					a.settingsSection(c, "文件")
					a.settingsRow(c, "启动时打开的本地目录", "留空打开主目录。下次启动生效，保存后立即切换。", func() {
						ui.TextInput(c, &a.startDirText).Grow(1).Shrink(1).Placeholder(mustHome())
						if ui.Button(c, "选择…").Clicked() {
							a.pickStartDir()
						}
					})
					a.settingsSection(c, "缓存")
					a.settingsRow(c, "启动时自动校验范围", "下次启动生效。手动重建索引时始终整树拉取。", func() {
						sel := ui.SelectBase(c, &a.cfg.VerifyMode)
						label := map[string]string{"three": "根目录起三层", "tree": "整树一次拉取"}
						sel.Trigger.Fill().Padding(6, 10).Radius(6).Background(t.Surface).Border(1, t.Border).
							Justify(ui.SpaceBetween).AlignItems(ui.Center).Children(func() {
								ui.Text(c, label[a.cfg.VerifyMode]).SingleLine()
								ui.Text(c, "▾").TextColor(t.TextMuted)
							})
						sel.Popup(func(panel ui.Element) {
							panel.Padding(4).Background(t.Surface).Border(1, t.Border)
							for _, mode := range []string{"three", "tree"} {
								item := sel.Item(mode).Padding(6, 12)
								if item.Highlighted() {
									item.Background(t.Accent)
								}
								item.Children(func() { ui.Text(c, label[mode]) })
							}
						})
					})
					a.settingsRow(c, "文本预览大小上限 (MB)", "空格预览文本/代码文件的最大体积，超过只提示不预览。", func() {
						ui.TextInput(c, &a.previewMBText).Width(80)
					})
					a.settingsSection(c, "扩展 · AI")
					a.settingsRow(c, "通过 MCP 连接的代理", "开启后，AI 代理可以通过本地 MCP 接口浏览和传输文件。", func() {
						ui.Switch(c, &a.cfg.MCPEnabled)
					})
					if a.cfg.MCPEnabled {
						a.settingsRow(c, "端口", "MCP 服务监听的本地端口（仅 127.0.0.1）。", func() {
							ui.TextInput(c, &a.mcpPortText).Width(120)
						})
					}
					ui.Row(c).Gap(8).Justify(ui.End).Padding(12, 0, 0, 0).Children(func() {
						if ui.Button(c, "取消").Clicked() {
							a.showMCPSet = false
						}
						if ui.PrimaryButton(c, "保存").Clicked() {
							a.saveMCPSettings()
						}
					})
				})
			})
		})
	})
}

// settingsSection 设置对话框的分区标题：小号加粗 + 下分隔线。
func (a *App) settingsSection(c *ui.Context, title string) {
	t := c.Theme()
	ui.Column(c).Gap(4).Padding(10, 0, 4, 0).Children(func() {
		ui.Text(c, title).FontSize(12).Bold().TextColor(t.TextMuted)
		ui.Box(c).FillWidth().Height(1).Background(t.Border)
	})
}

// settingsRow 设置对话框的一行：左侧标题+说明，右侧控件（控件区约
// 200 DIP，路径输入等长内容用 Shrink 自缩的走 Grow 覆盖）。
func (a *App) settingsRow(c *ui.Context, title, desc string, control func()) {
	t := c.Theme()
	ui.Row(c).Gap(16).Padding(6, 0).AlignItems(ui.Center).Children(func() {
		ui.Column(c).Gap(4).Grow(1).Children(func() {
			ui.Text(c, title)
			ui.Text(c, desc).FontSize(11).TextColor(t.TextMuted).Wrap()
		})
		ui.Row(c).Gap(8).AlignItems(ui.Center).Shrink(0).Children(control)
	})
}
