// Package app 组装 cloudFile 的主窗口 UI（mygo 原生 UI）。
// 布局：左右双栏——左侧本地文件，右侧云端存储（123 网盘）。
package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"github.com/wangs/cloudFile/app/icons"
	"github.com/wangs/cloudFile/cache"
	"github.com/wangs/cloudFile/config"
	"github.com/wangs/cloudFile/credentials"
	"github.com/wangs/cloudFile/mcp"
	"github.com/wangs/cloudFile/temp"
	"github.com/wangs/cloudFile/transfer"
	"github.com/wangs/cloudFile/vfs"
)

type App struct {
	fs    vfs.FS
	store *cache.Store
	win   *mygo.Window
	tq    *transfer.Queue
	cfg   *config.Config

	local *pane // 左栏：本地文件
	cloud *pane // 右栏：云端存储

	// 对话框状态
	newDir     bool   // 新建文件夹
	newDirSide string // 新建文件夹目标栏（"local"/"cloud"）
	newDirName string // 新建文件夹名称输入草稿
	renameMode bool   // 重命名
	renameSide string // 重命名目标栏（"local"/"cloud"）
	renameName string

	showReconnect           bool   // 重新连接（改服务器/账号/密码）对话框
	reconnectServer         string // 输入草稿
	reconnectUser, reconPwd string
	reconnectName           string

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
	migrateCustom      bool     // false=下载到左侧当前目录（默认），true=用户自选位置
	migrateCustomDir   string   // 自选位置草稿（"选择…"填入，也可手输）
	confirmDeleteCloud bool     // 云端删除确认框（WebDAV 删除即永久丢失）
	confirmDeleteLocal bool     // 本地删除确认框（配置 ConfirmDelete 开启时）
	deleteLocalPaths   []vfs.Info
	deleteCloudPaths   []vfs.Info
	confirmQuit        bool // 传输中退出确认框（OnBeforeQuit 拦下后弹）
	quitPendingCount   int  // 确认框显示的任务数
	quitConfirmed      bool // 用户已在确认框点过"仍要退出"：OnBeforeQuit 放行（与 confirmQuit 分开——对话框关闭时 confirmQuit 复位，而 Quit() 会再次触发 OnBeforeQuit，此时必须放行）

	// 同名冲突三选对话框：pendingConflicts 是检测出的冲突清单（上传批次
	// 在此暂停），选择后按策略入队；applyAll 记住"本次全部应用"的勾选
	showConflict     bool
	pendingConflicts []uploadConflict
	conflictChoice   string         // "overwrite" / "skip" / "rename"（单选草稿）
	conflictApplyAll bool           // 本次上传全部应用此选择
	conflictUpload   *pendingUpload // 冲突处理完要继续的上传批次

	showTrans bool

	lastPane string // 最近被操作的栏（"local"/"cloud"）：空格预览的目标

	// kbNav 键盘导航态：空格预览/左右/上下切换期间隐藏表格行悬浮灰底，
	// 避免悬浮行与蓝色选中行混淆。鼠标在表上移动即退出。
	kbNav bool

	// selfDragOut 本应用正在向外拖出云端文件（AppKit 对 self-drag 不一定
	// 回调 draggingExited，期间跳过云端栏的 FileDragOver 接收高亮防卡住）
	selfDragOut bool

	// dirSizes 文件夹递归大小缓存（键 = side + "/" + path），表格大小
	// 列与空格预览共用。正在统计的目录记 -1 防止重复发起。
	dirSizes map[string]int64
	dirMu    sync.Mutex

	// cloudName 云端栏显示名（来自凭据 WEBDAV_NAME，随网盘品牌变）。
	cloudName string
	// creds 凭据存取（重新连接入口用；测试构造 App 时可为 nil）
	creds *credentials.Store

	panelKind    int             // 底部面板：0=进度 1=记录 2=索引 3=日志
	logLines     []string        // 应用日志环形缓冲（logf 写入，上限 logMaxLines）
	logFull      bool            // 缓冲曾满（日志面板显示"已截断"）
	transHistory []transfer.Task // 已完成/失败/取消的任务快照（最新在前）
	transStore   *transfer.Store // 任务状态落盘（退出保存/启动恢复）

	// MCP 服务端（扩展 → AI）
	mcpSrv           *mcp.Server
	showMCPSet       bool   // 设置对话框开关
	pendingReconnect bool   // 重连待执行：索引停止后由 idxJobDone 接力
	mcpPortText      string // 端口输入框草稿
	startDirText     string // 本地启动目录输入框草稿
	previewMBText    string // 文本预览上限输入框草稿（MB）
	tempDaysText     string // 临时文件保留天数输入框草稿
	uploadConcText   string // 同时上传数输入框草稿
	downloadConcText string // 同时下载数输入框草稿

	// 123 盘 LIST 最终一致性：刚删除的条目会瞬时残留在结果里、刚创建的可能
	// 短暂缺失（实测抖动窗口可达数秒，且各次 PROPFIND 结果不一致）。
	// verifyDirAsync 用"首见时间 + 宽限"确认：条目首次出现/缺失后经过
	// 宽限仍维持原状态，才写入/删除缓存并更新视图。只追踪与缓存有差异的
	// 待确认路径，确认落地即清除，不随浏览的目录数增长。
	verify map[string]map[string]*entryVerify // dir -> path -> 待确认状态

	// 索引任务（后台全量索引/校验，底部面板"索引"Tab 展示进度）
	idxRunning  bool   // 任务进行中（索引或校验）
	idxDone     int    // 已处理条目数（索引时）
	idxTotal    int    // 估算总条目数（校验完成前未知，索引时即快照长度）
	idxErr      string // 失败信息
	idxNotice   string // 最近一次完成通知（"校验完成，2 项更新"之类）
	idxCancel   context.CancelFunc
	idxNeedStop bool // 已请求取消，goroutine 尚未退出（期间按钮置灰）

	panelHeight float32 // 底部面板高度（SplitVertical 分隔条可拖动）

	// 更新检查与下载（设置页"检查更新"行 + 启动后台检查）
	upd                  updateState
	confirmUpdateInstall bool // 更新包下载完成：现在安装/稍后确认框

	mu sync.Mutex
}

// logMaxLines 日志面板保留的行数上限（环形截断，最旧的丢）。
const logMaxLines = 500

// localGOOS 本地栏路径语义的平台（localPath/toLocalVPath 依赖）。
// 独立变量而非直接读 runtime.GOOS：测试可覆盖来验证 Windows 分支。
var localGOOS = runtime.GOOS

// 云端列表抖动窗口：状态持续超过该时长才视为真实变化。删除方向短一些——
// 已删文件的残留早清掉早好（期间重进目录会看到不存在的文件）；新增方向

func New(fs vfs.FS, store *cache.Store) *App {
	a := &App{fs: fs, store: store, tq: transfer.NewQueue(), panelHeight: 190, lastPane: "local"}
	a.local = &pane{side: "local", cwd: toLocalVPath(mustHome()), selected: -1}
	a.cloud = &pane{side: "cloud", cwd: ".", selected: -1}
	return a
}

func Run(fs vfs.FS, store *cache.Store, creds *credentials.Store, cloudName string, needSetup bool) error {
	a := New(fs, store)
	a.creds = creds
	a.cloudName = strings.TrimSpace(cloudName)
	if a.cloudName == "" {
		a.cloudName = "云端" // .env.local 未配 WEBDAV_NAME 时的默认
	}
	activeApp.Store(a)
	transfer.Logf = logf // 队列层日志统一走应用的 logf（stderr+面板+文件）
	openLogFile()
	defer func() {
		logMu.Lock()
		if logFile != nil {
			logFile.Close()
			logFile = nil
		}
		logMu.Unlock()
	}()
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
			a.local.cwd = toLocalVPath(dir)
		} else {
			logf("启动目录无效，用主目录: %s", dir)
		}
	}
	a.wireTransferCallbacks()
	a.wireMCP(cfg)
	a.tq.SetConcurrency(cfg.UploadConcurrency, cfg.DownloadConcurrency)
	// 任务状态落盘：恢复上次退出未完成的任务（中断状态，可重试），
	// 退出时保存未完成任务与传输历史
	a.transStore = transfer.NewStore(config.Dir())
	if saved, history := a.transStore.LoadPersisted(); len(saved) > 0 {
		a.tq.Restore(saved)
		a.transHistory = append(a.transHistory, history...)
		logf("[队列] 恢复 %d 个未完成任务、%d 条历史", len(saved), len(history))
	}
	defer a.saveTransState()
	temp.Cleanup(cfg.TempFileDays) // 启动时清崩溃残留与过期临时文件
	defer temp.CleanupAll()        // 退出清空
	// 长驻会话期间每 6 小时清理一次超期临时文件（此前只在启动时跑一次，
	// 挂机几天临时目录会一直占着盘）。quitCh 在 Run 返回时关闭，清扫
	// goroutine 随之退出。
	quitCh := make(chan struct{})
	defer close(quitCh)
	a.Safego("tempSweeper", func() {
		for {
			select {
			case <-quitCh:
				return
			case <-time.After(6 * time.Hour):
				temp.Cleanup(cfg.TempFileDays)
			}
		}
	})
	// 单实例锁：两个实例共写同一 SQLite 缓存库会互相损坏（modernc/sqlite
	// 无跨进程写锁保护）。拿到锁的实例继续跑，后启动的把命令行交给
	// 第一实例后退出。锁按应用名识别，先固定名避免 dev/打包名不一致。
	mygo.App.SetName("cloudFile")
	if !mygo.App.RequestSingleInstanceLock() {
		logf("[启动] 检测到已有实例在运行，本次启动退出")
		return nil
	}
	mygo.App.WhenReady(func() {
		a.win = mygo.NewWindow(mygo.WindowOptions{
			Title:         "cloudFile",
			Width:         1280,
			Height:        720,
			TitleBarStyle: mygo.TitleBarHiddenInset, // 隐藏系统标题栏，红绿灯叠在自绘工具栏上
			Content:       ui.View(a.view),
		})
		a.refreshPane(a.local)
		a.refreshPane(a.cloud)
		a.startupCloudSync()
		a.setupAppMenu()
		// 首次使用（无凭据）：自动打开配置弹窗
		if needSetup {
			a.openReconnect()
		}
		// 启动 8 秒后后台检查更新（打包版才有；dev 无签名更新，检查必报
		// 错）。结果只记状态，不弹窗打扰——设置页查看与手动检查。
		if mygo.Updater.Enabled() {
			a.Safego("startupUpdateCheck", func() {
				time.Sleep(8 * time.Second)
				a.win.Update(func() { a.upd.checking = true })
				a.checkForUpdate()
			})
		}
	})
	// 传输中退出确认：拦下第一次退出请求，弹确认框（confirmQuit），用户
	// 确认"仍要退出"后置 quitConfirmed 再调 Quit——Quit 内部会再触发
	// OnBeforeQuit，靠 quitConfirmed 放行（confirmQuit 此时已随对话框
	// 关闭复位，不能用作放行标志，否则二次拦截退出失败）。
	// SessionEnding（注销/关机）不能拦也不该拦。
	mygo.App.OnBeforeQuit(func(e *mygo.QuitEvent) {
		if e.SessionEnding || a.quitConfirmed {
			return
		}
		if n := a.tq.ActiveCount(); n > 0 {
			e.PreventDefault()
			a.quitPendingCount = n
			a.win.Update(func() { a.confirmQuit = true })
		}
	})
	return mygo.App.Run()
}

// saveTransState 退出时把未完成任务与传输历史落盘（Run 的 defer）。
func (a *App) saveTransState() {
	a.transStore.SavePersisted(a.tq.ActiveSnapshot(), a.transHistory)
}

// wireTransferCallbacks 任务终态回调：上传成功写穿云端缓存并刷新云端栏，
// 下载成功刷新本地栏（不阻塞传输 goroutine）；终态任务记入传输记录。
// SetFS/SetOnChange 在这里一次性接好——任务入队点不再重复设置。
func (a *App) wireTransferCallbacks() {
	a.tq.SetFS(a.fs)
	// win 可能为 nil：Restore（启动恢复中断任务）在窗口创建前调用 notify。
	// 窗口就绪后第一帧自会画出来，此前的 Invalidate 无意义。
	a.tq.SetOnChange(func() {
		if a.win != nil {
			a.win.Invalidate()
		}
	})
	a.tq.SetOnTaskDone(func(tk transfer.Task) {
		if a.win == nil {
			return // 窗口未就绪，无 UI 可刷
		}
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
				// 写穿：上传成功的文件立即进缓存，云端栏马上可见。
				// ConflictRename 改名后实际落点在 FinalRemote——写原始路径
				// 会产生幽灵条目（真实文件在 xxx(1).ext）
				final := cmp.Or(tk.FinalRemote, tk.Remote)
				name := filepath.Base(final)
				_ = a.store.Put(context.Background(), vfs.Info{
					Path: final, Name: name, Size: tk.Size, ModTime: time.Now(), ETag: tk.ResultETag,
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

// 当前 App 实例：logf 是包级函数（调用点遍布各文件），日志同时写
// stderr、实例的环形缓冲（日志面板显示）与日志文件（打包版无终端，
// 靠文件留存供分析）。Run 前调用只落 stderr。
var activeApp atomic.Pointer[App]

// logFile 应用日志文件句柄，按天分文件（app-2006-01-02.log）；logDay
// 是当前文件对应的日期，跨天首次写入时轮换。打不开则跳过文件日志。
var (
	logFile *os.File
	logDay  string
	logMu   sync.Mutex
)

func logf(format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	fmt.Fprintln(os.Stderr, "[cloudFile] "+line)
	stamped := time.Now().Format("2006-01-02 15:04:05") + " " + line
	logMu.Lock()
	rotateLogFile(time.Now())
	if logFile != nil {
		fmt.Fprintln(logFile, stamped)
	}
	logMu.Unlock()
	if a := activeApp.Load(); a != nil {
		a.mu.Lock()
		a.logLines = append(a.logLines, line)
		if len(a.logLines) > logMaxLines {
			a.logLines = a.logLines[len(a.logLines)-logMaxLines:]
			a.logFull = true
		}
		a.mu.Unlock()
	}
}

// openLogFile 首次打开应用日志文件（mygo PathLogs，macOS 为
// ~/Library/Logs/<应用名>/）。文件名带日期，按天分文件。
func openLogFile() {
	logMu.Lock()
	defer logMu.Unlock()
	rotateLogFile(time.Now())
}

// rotateLogFile 跨天时关闭旧文件并打开当天的（须持 logMu）。
// 超过 5MB 的当天文件轮转为 .1（保留一代），避免单日刷爆。
func rotateLogFile(now time.Time) {
	day := now.Format("2006-01-02")
	if day == logDay {
		return
	}
	if logFile != nil {
		logFile.Close()
		logFile = nil
	}
	dir, err := mygo.App.Path(mygo.PathLogs)
	if err != nil {
		logDay = day // 目录拿不到也置位，避免每次写入都重试
		return
	}
	path := filepath.Join(dir, "app-"+day+".log")
	if st, err := os.Stat(path); err == nil && st.Size() > 5<<20 {
		_ = os.Rename(path, path+".1") // 旧轮转文件直接覆盖
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		logDay = day
		return
	}
	logFile, logDay = f, day
	pruneLogFiles(dir, day)
}

// logKeepDays 日志文件保留天数（每天一个，超出删除；挂机数月不堆积）。
const logKeepDays = 7

// pruneLogFiles 删除保留期之外的日志文件（app-YYYY-MM-DD.log 与其 .1）。
// 目录读不到静默放弃——清理失败不该影响日志主流程。
func pruneLogFiles(dir, today string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	cutoff, err := time.Parse("2006-01-02", today)
	if err != nil {
		return
	}
	cutoff = cutoff.AddDate(0, 0, -logKeepDays)
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "app-") || len(name) < 14 {
			continue
		}
		day := strings.TrimSuffix(strings.TrimPrefix(name, "app-"), ".log.1")
		day = strings.TrimSuffix(day, ".log")
		d, err := time.Parse("2006-01-02", day)
		if err != nil || !d.Before(cutoff) {
			continue
		}
		_ = os.Remove(filepath.Join(dir, name))
	}
}

// wireMCP 创建 MCP 服务端并按配置启动（扩展 → AI → 通过 MCP 连接的代理）。
func (a *App) wireMCP(cfg *config.Config) {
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

// mcpTokenDisplay 设置面板展示的令牌：完整的太长，显示前 8 位 + 省略号
// （复制按钮给完整值）。
func (a *App) mcpTokenDisplay() string {
	if a.mcpSrv == nil {
		return "（未启动）"
	}
	tok := a.mcpSrv.Token()
	if tok == "" {
		return "（未启动）"
	}
	if len(tok) > 12 {
		return tok[:12] + "…"
	}
	return tok
}

// rotateMCPToken 用户主动轮换 MCP 令牌：立即生效。新值经剪贴板交付
// （在按钮点击处用 c.WriteClipboard 完成，见 dialogs.go）。
func (a *App) rotateMCPToken() (string, error) {
	tok, err := a.mcpSrv.RotateAndApply()
	if err != nil {
		logf("[MCP] 令牌轮换失败: %v", err)
		return "", err
	}
	logf("[MCP] 令牌已重新生成（旧会话失效）")
	return tok, nil
}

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
	days := 0
	_, _ = fmt.Sscanf(strings.TrimSpace(a.tempDaysText), "%d", &days)
	if days <= 0 || days > 365 {
		days = 7
	}
	a.cfg.TempFileDays = days
	up := 0
	_, _ = fmt.Sscanf(strings.TrimSpace(a.uploadConcText), "%d", &up)
	if up <= 0 || up > 10 {
		up = 3
	}
	a.cfg.UploadConcurrency = up
	down := 0
	_, _ = fmt.Sscanf(strings.TrimSpace(a.downloadConcText), "%d", &down)
	if down <= 0 || down > 10 {
		down = 3
	}
	a.cfg.DownloadConcurrency = down
	a.tq.SetConcurrency(up, down) // 立即生效
	if err := a.mcpSrv.SetEnabled(a.cfg.MCPEnabled, port); err != nil {
		logf("MCP 应用设置失败: %v", err)
	}
	if err := a.cfg.Save(); err != nil {
		logf("配置保存失败: %v", err)
	} else {
		logf("[设置] 已保存 启动目录=%q MCP=%v 端口=%d 预览上限=%dMB 校验范围=%s 删本地=%v 确认删除=%v 临时天数=%d 并发=%d/%d",
			a.cfg.LocalStartDir, a.cfg.MCPEnabled, a.cfg.MCPPort, a.cfg.TextPreviewMB, a.cfg.VerifyMode,
			a.cfg.DeleteAfterUpload, a.cfg.ConfirmDelete, a.cfg.TempFileDays, up, down)
	}
	a.showMCPSet = false
	// 启动目录立即生效：目录存在才切，并清空选择回到顶部
	if dir := a.cfg.LocalStartDir; dir != "" {
		if st, err := os.Stat(dir); err == nil && st.IsDir() {
			a.navigatePane(a.local, toLocalVPath(dir))
		}
	}
	a.win.Update(func() {})
}

// pickStartDir 打开文件夹选择对话框，把结果填进启动目录输入框。
func (a *App) pickStartDir() {
	win := a.win
	a.Safego("pickStartDir", func() {
		dirs, err := mygo.Dialog.Open(mygo.OpenDialogOptions{Parent: win, Title: "选择启动目录", Directory: true})
		if err != nil || len(dirs) == 0 {
			return
		}
		logf("[设置] 选择启动目录 %s", dirs[0])
		win.Update(func() { a.startDirText = dirs[0] })
	})
}

func mustHome() string {
	h, _ := os.UserHomeDir()
	return h
}

// parentDir 取 vpath 的上级目录。Windows 下 vpath 是 "C:/x" 形式：
// LastIndex("C:/x","/") 返回 2，得到 "C:"；"C:" 没有斜杠，返回 "."。
func parentDir(p string) string {
	if i := strings.LastIndex(p, "/"); i >= 0 {
		if i == 0 {
			return "."
		}
		return p[:i]
	}
	return "."
}

// windowsVPath 把 Windows 绝对路径转成本地栏 vpath（slash 形式的绝对
// 路径，如 C:/Users/x）。本地栏 vpath 全程用 slash 分隔（与云端一致，
// 拼接/前缀/parentDir 逻辑复用），仅在 localPath 出口换回平台分隔符。
func windowsVPath(p string) string {
	return strings.ReplaceAll(p, `\`, "/")
}

// toLocalPath 把本地栏 vpath 转回真实文件系统路径（与 localPath 成对，
// 供 vpath 与绝对路径互转的入口用）。
func toLocalVPath(p string) string {
	if localGOOS == "windows" {
		return windowsVPath(p)
	}
	return strings.TrimPrefix(p, "/")
}

// localPath 把本地栏 vpath 转回真实文件系统路径。
//   - macOS/Linux：vpath 是去掉前导 / 的绝对路径，出口补回。
//   - Windows：vpath 是 slash 形式的绝对路径（C:/Users/x），原样返回——
//     Windows API 接受 slash 分隔；加前导 / 会拼出 /C:\... 非法路径
//     （"volume label syntax is incorrect"）。
func localPath(vpath string) string {
	if vpath == "." || vpath == "" {
		if localGOOS == "windows" {
			// 根：用户主目录的盘符根（vpath 根目录实际显示主目录，
			// 这里只在越界回落时用到）
			return volumeRoot(mustHome())
		}
		return "/"
	}
	if localGOOS == "windows" {
		return vpath
	}
	return "/" + vpath
}

// volumeRoot 取 Windows 路径的盘符根（C:\）；其他平台返回 /。
func volumeRoot(p string) string {
	if localGOOS != "windows" {
		return "/"
	}
	v := strings.SplitN(windowsVPath(p), "/", 2)[0]
	if v == "" {
		return `C:\`
	}
	return v + `/`
}

// ---------- 索引任务 ----------

// startupCloudSync 启动时的云端缓存统一入口：
//   - 从未索引过 / 上次索引中途退出：后台全量索引（整树一次拉取），带进度条；
//   - 已有索引：按配置校验——"three" 根目录起三层逐层校验（复用 verify 宽限），
//     "tree" 整树一次拉取做差量同步。跑完在索引面板留通知。
func (a *App) startupCloudSync() {
	ctx := context.Background()
	// 账号指纹比对：重连换过账号/密码（云端可读路径变化）则旧索引对新
	// 视角无效——清缓存后走全量重建。密码取凭据库当前值（与重连时算的
	// 同源）。
	if c, err := a.creds.Load(); err == nil && c.Server != "" {
		if reset, err := a.store.ResetForAccount(ctx, a.accountFingerprint(c.Server, c.Username, c.Password)); err != nil {
			logf("[索引] 账号指纹比对失败: %v", err)
		} else if reset {
			logf("[索引] 账号已变化，清除旧索引，启动全量重建")
		}
	}
	// 墓碑清理：超过 1 天的墓碑行删除（PROPFIND 残留窗口分钟级，1 天
	// 余量充足），防 tombstones 表无限增长。启动清一次 + 长驻每 6 小时。
	if n, err := a.store.CleanTombstones(ctx, 24*time.Hour); err != nil {
		logf("[索引] 墓碑清理失败: %v", err)
	} else {
		logf("[索引] 墓碑清理完成: %d 行", n)
	}
	a.Safego("tombstoneSweeper", func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(6 * time.Hour):
				_, _ = a.store.CleanTombstones(ctx, 24*time.Hour)
			}
		}
	})
	// 从未成功索引过（LastIndexed 为零）：缓存无完整快照，必须全量。
	// 上次索引中断（indexing 标志残留）：entries 表仍是上次成功索引的
	// 完整快照——全量索引的 SyncAll 是单事务，中断即未提交——增量校验
	// 逐层比对云端可直接修补，不必清掉重建。增量失败再回退全量。
	if a.store.LastIndexed(ctx).IsZero() {
		logf("[索引] 缓存为空，启动全量索引")
		a.startIndexJob()
		return
	}
	// 中断态区分：全量中断（SyncAll 单事务未提交，entries 仍是上次完整
	// 快照）可增量修补；增量中断（写入逐条即时提交，缓存部分状态 +
	// 已更新的目录 mtime 可能让重跑增量跳过缺失子树）必须全量。
	if a.store.IndexInterrupted(ctx) {
		if mode := a.store.IndexInterruptedMode(ctx); mode != "full" {
			logf("[索引] 上次增量校验中断，缓存状态不可信，走全量重建")
			a.startIndexJob()
			return
		}
		logf("[索引] 上次全量索引中断，缓存仍是上次完整快照，走增量校验修补")
	}
	if a.store.IndexInterrupted(ctx) {
		// 中断恢复必须走增量校验（IncrementalSync 收尾会 FinishIndexing
		// 清中断标志）：三层校验的 verifyTree 不写索引状态，中断标志会
		// 永久残留，且三层之外的云端变化不会被索引。
		logf("[索引] 中断恢复：整树增量校验（覆盖中断标志清理）")
		a.startIncrJob()
		return
	}
	if a.cfg.VerifyThree() {
		a.Safego("startupVerifyThree", func() {
			adds, dels, missing := a.verifyTree(ctx, ".", 3)
			a.win.Update(func() {
				if missing {
					a.idxNotice = "云端不可达，校验未完成"
					logf("[校验] 云端不可达，三层校验未完成")
					return
				}
				a.idxNotice = fmt.Sprintf("校验完成：新增 %d 项、移除 %d 项", adds, dels)
				logf("[校验] 三层校验完成: +%d -%d", adds, dels)
			})
		})
	} else {
		logf("[索引] 启动整树增量校验")
		a.startIncrJob() // 增量：目录 mtime 未变的子树整支跳过，秒级完成
	}
}

// startIncrJob 后台增量校验（cache.IncrementalSync）：逐层比对，目录
// mtime 未变的子树整支跳过。失败回退全量（同 startIndexJob 链路，进度
// 照常展示）。完成后刷新当前云端目录视图。
func (a *App) startIncrJob() {
	// 调用点都在主线程（启动/回退），检查与置位同步完成——win.Update 是
	// 异步投递，用它包检查会让 started 恒 false、索引永不启动（8a8bc09
	// 的回归，Round 4 C1 + Round 7 #1 抓出）。
	if a.idxRunning {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	a.idxRunning = true
	a.idxCancel = cancel
	a.idxNeedStop = false
	a.idxErr = ""
	a.idxTotal = 0
	a.idxDone = 0
	a.Safego("startIncrJob", func() {
		defer cancel()
		lastPosted := -1
		progress := func(done int) {
			if done-lastPosted < 200 {
				return
			}
			lastPosted = done
			a.win.Update(func() { a.idxDone = done })
		}
		res, err := a.store.IncrementalSync(ctx, a.fs, ".", progress)
		a.win.Update(func() {
			a.idxDone = res.Added
			a.idxTotal = res.Added
			if err != nil {
				// 用户点"停止"（context canceled）：尊重停止，不回退全量——
				// 否则用户为跳过慢校验按停止，反而触发 38 分钟全量遍历
				if errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "context canceled") {
					a.idxRunning = false
					a.idxCancel = nil
					a.idxNotice = "已停止"
					logf("[索引] 增量校验已停止")
					return
				}
				// 增量失败（网络/限流）：回退全量重建（非 verifyOnly——
				// 成功后要清中断标志并写 indexed_at，否则状态机不闭合）
				logf("[索引] 增量校验失败，回退全量: %v", err)
				a.idxRunning = false
				a.idxCancel = nil
				go a.startIndexJob()
				return
			}
			a.idxNotice = fmt.Sprintf("增量校验完成：扫描 %d 个目录（跳过 %d 个未变化的），更新 %d 项、移除 %d 项，共 %d 项",
				res.Scanned, res.Skipped, res.Added, res.Removed, res.Total)
			logf("[索引] 增量校验完成: 扫描 %d 跳过 %d +%d -%d 共 %d",
				res.Scanned, res.Skipped, res.Added, res.Removed, res.Total)
			if a.cloud.cwd == "." {
				entries, _, _ := a.store.List(context.Background(), ".")
				a.cloud.entries = entries
			} else {
				a.refreshPane(a.cloud)
				a.verifyDirAsync(a.cloud.cwd)
			}
		})
	})
}

// startIndexJob 后台全量索引（整树一次拉取 + 单事务差量同步，快照外的
// 旧条目删除）。成功后清中断标志并写 indexed_at。完成后刷新当前云端目录
// 视图。可从任意 goroutine 调用（prologue 的状态写入走 win.Update 到主
// 线程；主线程调用点同步执行 win.Update 即当前帧生效）。
func (a *App) startIndexJob() {
	// 调用点都在主线程（启动/回退 goroutine 亦会先投递清标志再走到这里，
	// win.Update FIFO 保证顺序），检查与置位同步完成。回退竞态的真正
	// 防护是回退处先在 win.Update 里清 idxRunning 再 go 本函数——
	// 本函数的检查读到的已是清后状态。
	if a.idxRunning {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	a.idxRunning = true
	a.idxCancel = cancel
	a.idxNeedStop = false
	a.idxErr = ""
	a.idxTotal = 0
	a.idxDone = 0
	_ = a.store.StartIndexing(context.Background(), "full")
	a.Safego("startIndexJob", func() {
		defer cancel()
		// 进度节流：十万级条目逐条 win.Update 会把主线程消息队列灌满，
		// 索引期间 UI 卡顿。每 progressStep 条（或收尾）投递一次足够顺滑。
		const progressStep = 200
		lastPosted := -progressStep
		progress := func(done int) {
			if done-lastPosted < progressStep {
				return
			}
			lastPosted = done
			a.win.Update(func() { a.idxDone = done })
		}
		var items []vfs.Info
		err := a.fs.Walk(ctx, ".", func(i vfs.Info) error {
			items = append(items, i)
			progress(len(items))
			return nil
		})
		if err != nil {
			a.win.Update(func() { a.idxJobDone(err) })
			return
		}
		// 骤降防护：旧缓存条目较多而新快照骤减（<10%），大概率是限流静默
		// 空/截断响应穿透了 Walk 的多重校验——采信会把整棵树从缓存删光。
		// 拒绝本次同步并报错，保留旧缓存等下次重试。
		if old, cerr := a.store.Count(ctx); cerr == nil && old > 100 && len(items)*10 < old {
			err = fmt.Errorf("新快照仅 %d 项，远少于缓存 %d 项——疑似云端限流返回不完整数据，已保留旧索引；请稍后重试或手动重建", len(items), old)
			a.win.Update(func() { a.idxJobDone(err) })
			return
		}
		a.win.Update(func() { a.idxTotal = len(items) })
		err = a.store.SyncAll(ctx, items, progress)
		a.win.Update(func() { // 收尾必投递（进度终值 + 结果）
			a.idxDone = len(items)
			if err == nil {
				_ = a.store.FinishIndexing(context.Background())
			}
			a.idxJobDone(err)
		})
	})
}

// idxJobDone 索引收尾：更新状态、留通知、刷新当前云端目录。
func (a *App) idxJobDone(err error) {
	a.idxRunning = false
	a.idxCancel = nil
	a.idxNeedStop = false
	// 索引停止后有待执行的重连：接力完成（重连时索引必须已停，见
	// applyReconnect 的说明）。idxJobDone 已在主线程（win.Update 回调），
	// 同步执行 applyReconnect——它在主线程改 UI 状态与 navigatePane，
	// 后台 goroutine 直改会与 view 竞争（Round 4 I2）。
	if a.pendingReconnect {
		a.pendingReconnect = false
		logf("[重连] 索引已停止，继续执行重连")
		a.applyReconnect()
		return
	}
	if err != nil {
		if ctxErr := context.Canceled; err == ctxErr || strings.Contains(err.Error(), "context canceled") {
			a.idxNotice = "已停止"
			logf("[索引] 已停止（已处理 %d 项）", a.idxDone)
		} else {
			a.idxErr = err.Error()
			a.idxNotice = ""
			logf("[索引] 失败: %v", err)
		}
		return
	}
	a.idxNotice = fmt.Sprintf("索引完成，共 %d 项", a.idxTotal)
	logf("[索引] 索引完成 共 %d 项", a.idxTotal)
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
		logf("[索引] 用户请求停止（已处理 %d 项）", a.idxDone)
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
		// 只记有变化的层：启动校验逐层打全 0 日志是纯噪声，汇总行见 idxJobDone
		if add != 0 || del != 0 || err != nil {
			logf("[校验] %s: +%d -%d err=%v", j.dir, add, del, err)
		}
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
					a.paneView(c, a.cloud, a.cloudName, icons.Cloud)
				})
			},
			func() {
				switch a.panelKind {
				case 1:
					a.historyPanel(c)
				case 2:
					a.indexPanel(c)
				case 3:
					a.logPanel(c)
				default:
					a.transferPanel(c)
				}
			}).SplitSecond().SplitLimits(ui.SplitLimits{SecondMin: 120, SecondMax: 480}).Fill()
	} else {
		ui.Row(c).Grow(1).Children(func() {
			a.paneView(c, a.local, "本地文件", icons.Disk)
			a.paneView(c, a.cloud, a.cloudName, icons.Cloud)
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
	// Finder 标配键盘操作：F2 重命名、Backspace/Delete 删除、Cmd+F 搜索
	if c.Shortcut(0, ui.KeyF2) {
		a.renameSelected()
	}
	if (c.Shortcut(0, ui.KeyDelete) || c.Shortcut(0, ui.KeyBackspace)) && !c.FocusTakesText() {
		a.trashSelected()
	}
	if c.Shortcut(ui.Super, ui.KeyF) {
		a.lastPanePtr().searchFocus.Focus(c)
	}
	// Escape：焦点在搜索框时清空并复位搜索（与搜索框内建 Escape 一致的
	// 体验）；无预览/对话框时收起底部面板
	if c.Shortcut(0, ui.KeyEscape) && !c.FocusTakesText() {
		p := a.lastPanePtr()
		if p.query != "" {
			p.query = ""
			p.searching = false
			p.results = nil
		}
	}
	// Cmd+M 最小化窗口（隐藏标题栏后系统默认快捷键仍由系统处理，这里
	// 兜底以防自绘工具栏抢焦点后失效）；Cmd+, 打开设置（macOS 惯例）
	if c.Shortcut(ui.Super, ui.KeyM) {
		if a.win != nil {
			a.win.Minimize()
		}
	}
	if c.Shortcut(ui.Super, ui.KeyComma) {
		a.openSettings()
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
// 标题栏隐藏后窗口控件叠在本栏上：macOS 红绿灯在左（bar.Left），Windows
// 三键在右（bar.Right）——两侧都按需留位，面板入口和"本地 ⇄ 云端"夹在
// 中间；本栏是拖拽区：按住可移动窗口，双击最大化/还原（DragWindow 自带）。
func (a *App) toolbar(c *ui.Context) {
	bar := c.TitleBar()
	ui.Toolbar(c, func() {
		ui.Box(c).Width(max(bar.Left, 78)).Height(16)
		// 进度、记录是两个独立面板：panelKind 记录当前显示的面板，
		// 再次点击同一按钮收起，点另一按钮切换
		if ui.Button(c.Key("trans-toggle"), "进度").Clicked() {
			a.showPanel(0)
		}
		if ui.Button(c.Key("history-toggle"), "记录").Clicked() {
			a.showPanel(1)
		}
		if ui.Button(c.Key("index-toggle"), "索引").Clicked() {
			a.showPanel(2)
		}
		if ui.Button(c.Key("log-toggle"), "日志").Clicked() {
			a.showPanel(3)
		}
		if ui.Button(c.Key("settings"), "设置").Clicked() {
			a.openSettings()
		}
		ui.Spacer(c)
		t := c.Theme()
		ui.Icon(c, icons.Cloud).Size(14, 14).TextColor(t.TextMuted)
		ui.Text(c, "本地 ⇄ 云端").FontSize(12).TextColor(t.TextMuted)
		// Windows 窗口三键在右上角，给它们留出空间（macOS 上 Right=0）
		ui.Box(c).Width(bar.Right).Height(16)
	}).DragWindow()
}

// showPanel 切换/收起底部面板（进度、记录、索引、日志共用）。panelKind
// 记录当前面板，再次点同一按钮收起。主线程（view 构建）调用。
func (a *App) showPanel(kind int) {
	if a.showTrans && a.panelKind == kind {
		a.showTrans = false
		return
	}
	a.panelKind = kind
	a.showTrans = true
}

// openSettings 打开设置对话框（预填各输入框当前值）。
func (a *App) openSettings() {
	a.mcpPortText = fmt.Sprintf("%d", a.cfg.MCPPort)
	a.startDirText = a.cfg.LocalStartDir
	mb := a.cfg.TextPreviewMB
	if mb <= 0 {
		mb = 5
	}
	a.previewMBText = fmt.Sprintf("%d", mb)
	days := a.cfg.TempFileDays
	if days <= 0 {
		days = 7
	}
	a.tempDaysText = fmt.Sprintf("%d", days)
	up := a.cfg.UploadConcurrency
	if up <= 0 {
		up = 3
	}
	a.uploadConcText = fmt.Sprintf("%d", up)
	down := a.cfg.DownloadConcurrency
	if down <= 0 {
		down = 3
	}
	a.downloadConcText = fmt.Sprintf("%d", down)
	a.win.Update(func() { a.showMCPSet = true })
}

// setupAppMenu 系统菜单栏只留应用菜单（File/Edit/View/Window 是 mygo 的
// 默认菜单，本应用用不到，去掉）。
func (a *App) setupAppMenu() {
	mygo.App.SetMenu(mygo.NewMenu([]*mygo.MenuItem{
		{Label: "cloudFile", Submenu: []*mygo.MenuItem{
			{Role: mygo.RoleAbout, Label: "关于 cloudFile"},
			mygo.Separator(),
			{Role: mygo.RoleHide, Label: "隐藏 cloudFile", Accelerator: "CmdOrCtrl+H"},
			mygo.Separator(),
			{Role: mygo.RoleQuit, Label: "退出 cloudFile", Accelerator: "CmdOrCtrl+Q"},
		}},
	}))
}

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
			// 边沿触发：Changed 只在用户输入/清除关键词的那一帧为真。
			// 曾写成 "query != "" && !searching" 的持续条件——搜索完成
			// （searching 复位）后每帧都重新触发同一 query，无限重搜刷日志。
			// 搜索期间用户又改关键词的重搜由 searchPane 内部的过期检查负责。
			// 清空关键词不触发搜索（query 为空显示目录列表而非搜索结果）。
			sf := ui.SearchField(c, &p.query).Placeholder(searchPlaceholder(p.side)).Grow(1).Bind(&p.searchFocus)
			if sf.Changed() {
				if p.query == "" {
					// 清空关键词：复位搜索状态，显示目录列表
					p.searching = false
					p.results = nil
				} else {
					p.searching = true
					a.searchPane(p)
				}
			}
		})
		// 路径与项目数行（搜索框下，文件区上）
		ui.Row(c).Padding(4, 12, 8, 12).Gap(6).Shrink(0).AlignItems(ui.Center).Children(func() {
			dir := p.cwd
			if dir == "." {
				dir = "根目录"
			}
			if p.side == "local" {
				dir = localPath(dir) // Windows 显示 C:/… 实路径，macOS 补前导 /
			}
			ui.Icon(c, icons.Folder).Size(12, 12).TextColor(t.TextMuted)
			ui.Text(c, dir).TextColor(t.TextMuted).SingleLine()
			ui.Spacer(c)
			if p.loadErr != "" {
				ui.Icon(c, icons.X).Size(12, 12).TextColor(t.Danger)
				ui.Text(c, p.loadErr).TextColor(t.Danger).SingleLine()
			} else if p.stale {
				ui.Textf(c, "%d 项 · 未同步（校验失败，显示缓存）", len(p.entries)).TextColor(t.TextMuted)
			} else if p.query != "" {
				ui.Textf(c, "搜索 %q · %d 项", p.query, len(p.results)).TextColor(t.TextMuted)
			} else {
				ui.Textf(c, "%d 项", len(p.entries)).TextColor(t.TextMuted)
			}
		})
		// 文件区
		a.paneFiles(c, p)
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
		logf("[排序] %s %s 倒序=%v", p.side, p.sortCol, p.sortDesc)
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
	rowClicked := false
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
		if cell.RowClicked() {
			rowClicked = true
		}
		if p.side == "cloud" && !e.IsDir {
			// 云端文件行可拖出到 Finder：Lazy 表示式在手势开始后才取内容
			//（小文件直接下载字节；大文件拖不动，提示走右键下载）
			a.setupCloudDragOut(c, cell, e)
		}
		if cell.RowDoubleClicked() {
			openRow = row
		}
	}).Grow(1).Fill().MinHeight(0).Children(func() {
		// 空状态引导：空目录提示拖拽上传/下载；搜索无结果提示换关键词
		if n == 0 && p.loadErr == "" && !p.loading {
			t := c.Theme()
			ui.Column(c).Grow(1).Center().Gap(8).Children(func() {
				if p.query != "" {
					ui.Icon(c, icons.File).Size(40, 40).TextColor(t.TextMuted)
					ui.Textf(c, "没有匹配 %q 的文件", p.query).TextColor(t.TextMuted)
				} else {
					ui.Icon(c, icons.Folder).Size(40, 40).TextColor(t.TextMuted)
					ui.Text(c, emptyHint(p.side)).TextColor(t.TextMuted)
				}
			})
		}
	})
	if rowClicked {
		// 鼠标点击行：把键盘焦点移到本栏表格——上下键动的是焦点所在的
		// 表格，点击不转移焦点的话，之前聚焦在另一栏时按方向键会移动另
		// 一栏的灰色选中（偶现"点了云端、本地在动"的根源）
		table.Focus()
	}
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
	// 点击表格空白处（行区域之外——行元素只占各行自己的边界，空白点击
	// 的按下落在表格本体上，行不接收，故本体的 Clicked 为真）：取消全部
	// 选中，Finder 习惯。行上的点击不会到这里（点击归属最内层元素）。
	if table.Clicked() {
		p.selected, p.selPath = -1, ""
		*selPtr = -1
		sel = -1
		p.chosen.Clear()
		if p.tableState != nil {
			p.tableState.Choose(-1)
		}
		a.lastPane = p.side
		// 预览跟着选中走：选中清空后预览的上下键会静默失效，直接关掉
		if a.preview.open && a.preview.side == p.side {
			a.closePreview()
		}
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
