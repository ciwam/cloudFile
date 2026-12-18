// Package app 的双栏浏览状态与数据加载：pane 状态、目录加载/导航/搜索、
// 云端列表一致性校验、文件夹大小统计、栏间拖放。
package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/egoist/mygo/transfer"
	"github.com/egoist/mygo/ui"
	"github.com/wangs/cloudFile/temp"
	"github.com/wangs/cloudFile/vfs"
)

// pane 双栏中一侧的浏览状态（仅主线程读写；后台 goroutine 用 win.Update 修改）。
type pane struct {
	side      string // "local" | "cloud"
	cwd       string // 当前目录 vpath，"." 表示根
	entries   []vfs.Info
	loading   bool
	loadErr   string
	stale     bool   // 云端校验失败：正在显示缓存数据（可能与云端不同步）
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

	// searchFocus 搜索框的持久句柄（Cmd+F 聚焦用）。
	searchFocus ui.Handle

	// selectOnLoad 目录加载完成后要选中的条目路径（左右键导航的选中
	// 恢复）：空串选第一项，"-"不选。排序后在 paneFiles 里应用。
	selectOnLoad string

	// lastMouseY/lastMouseX 键盘导航态检测鼠标移动用（表格内相对坐标）。
	lastMouseX, lastMouseY float32

	// chosen 是多选集合（键为条目 vpath）：mygo 的 Selection 支持
	// Cmd/Ctrl 点击切换、Shift 范围选择，框架内建。
	chosen ui.Selection[string]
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
	p.stale = false
	cwd := p.snapshotCwd()
	a.Safego("refreshPane", func() {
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
	})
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
		// macOS TCC：访问桌面/文稿/下载等受保护目录被拒时，给可操作的
		// 提示而不是裸的 "operation not permitted"
		if errors.Is(err, os.ErrPermission) {
			return nil, fmt.Errorf("没有访问该目录的权限（系统设置 → 隐私与安全性 → 文件与文件夹，允许本应用访问）")
		}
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
	a.Safego("forceRefreshCloud", func() {
		start := time.Now()
		cloud, err := a.fs.List(context.Background(), dir)
		if err != nil {
			logf("[刷新] 云端 %s 失败: %v", dir, err)
			return // 拉取失败保留缓存，静默降级
		}
		logf("[刷新] 云端 %s %d 项 耗时=%s", dir, len(cloud), time.Since(start).Round(time.Millisecond))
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
	})
}

// entryVerify 一条待确认的缓存差异：云端与缓存不一致的路径及其状态与
// 首见时间。确认落地或差异消失后即从追踪表清除。
type entryVerify struct {
	present bool      // true=云端有而缓存无（候选新增），false=云端无而缓存有（候选删除）
	since   time.Time // 该状态首见时间
}

// verifyDirAsync 后台单层校验云端目录与缓存是否一致。
// 123 盘 LIST 有最终一致性（实测同一目录相邻两次 PROPFIND 结果可能不同，
// 抖动窗口达数秒），单次结果不可直接采信：与缓存有差异的条目经过宽限
// 仍维持原状态才写缓存/删除并更新视图，期间静默。只追踪差异路径，
// 确认落地即清除，追踪表不随浏览的目录数增长。
func (a *App) verifyDirAsync(dir string) {
	a.Safego("verifyDirAsync", func() {
		cloud, err := a.fs.List(context.Background(), dir)
		if err != nil {
			// 校验失败降级用缓存：UI 标注"未同步"（需求验收口径——
			// 不白屏不卡死，但用户得知道数据可能过期）
			a.win.Update(func() {
				if a.cloud.cwd == dir {
					a.cloud.stale = true
				}
			})
			return
		}
		a.win.Update(func() {
			if a.cloud.cwd == dir {
				a.cloud.stale = false
			}
		})
		now := time.Now()
		cloudSet := map[string]vfs.Info{}
		for _, e := range cloud {
			cloudSet[e.Path] = e
		}
		cachedList, _, _ := a.store.List(context.Background(), dir)
		cachedSet := map[string]bool{}
		for _, e := range cachedList {
			cachedSet[e.Path] = true
		}

		a.mu.Lock()
		if a.verify == nil {
			a.verify = map[string]map[string]*entryVerify{}
		}
		m := a.verify[dir]
		if m == nil {
			m = map[string]*entryVerify{}
		}
		observe := func(path string, present bool) {
			if v, ok := m[path]; ok {
				if v.present != present {
					v.present, v.since = present, now // 状态翻转：重新计时
				}
				return
			}
			m[path] = &entryVerify{present: present, since: now}
		}
		// 已与缓存一致的路径停止追踪；仍在差异中的翻转状态重新计时
		for path := range m {
			inCloud := false
			if _, ok := cloudSet[path]; ok {
				inCloud = true
			}
			if cachedSet[path] == inCloud {
				delete(m, path)
			} else {
				observe(path, inCloud)
			}
		}
		for path := range cloudSet {
			if !cachedSet[path] {
				observe(path, true)
			}
		}
		for path := range cachedSet {
			if _, ok := cloudSet[path]; !ok {
				observe(path, false)
			}
		}
		// 经过宽限期状态仍稳定的差异才生效。
		// 近期在本应用删除过的条目（墓碑）即使云端 LIST 仍残留也不写入——
		// 123 盘删除后的 PROPFIND 残留窗口达分钟级，宽限挡不住，保持追踪。
		var stable []vfs.Info
		var gone []string
		for path, v := range m {
			delay := verifyDeleteDelay
			if v.present {
				delay = verifyAddDelay
				if a.store.Tombstoned(context.Background(), path, tombstoneTTL) {
					continue
				}
			}
			if now.Sub(v.since) >= delay {
				if v.present {
					stable = append(stable, cloudSet[path])
				} else {
					gone = append(gone, path)
				}
				delete(m, path) // 已落地，不再追踪
			}
		}
		if len(m) == 0 {
			delete(a.verify, dir)
		} else {
			a.verify[dir] = m
		}
		// 还有待确认的差异：按最早到期的宽限时刻安排一次复检——否则用户
		// 停在目录里不动，永远等不到第二次校验，删除收敛就得靠来回导航
		// 触发。复检后无差异则不再续期，自动停止。
		if len(m) > 0 {
			next := now.Add(verifyAddDelay)
			for _, v := range m {
				delay := verifyDeleteDelay
				if v.present {
					delay = verifyAddDelay
				}
				if at := v.since.Add(delay); at.Before(next) {
					next = at
				}
			}
			a.Safego("verifyRecheck", func() {
				time.Sleep(time.Until(next))
				a.verifyDirAsync(dir)
			})
		}
		a.mu.Unlock()

		// 缓存落地无条件执行：校验结论（stable/gone）是云端事实，写缓存
		// 与用户看哪个目录无关——此前绑在 cwd 检查里，用户切走目录后差异
		// 被丢弃、回来要重新走一遍宽限期。视图刷新（a.cloud.entries）才
		// 需要检查当前目录。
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
		a.win.Update(func() {
			if a.cloud.cwd != dir {
				return
			}
			entries, _, _ := a.store.List(context.Background(), dir)
			if sameEntries(entries, a.cloud.entries) {
				return
			}
			a.cloud.entries = entries
		})
	})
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
	from := p.cwd
	p.cwd = dir
	logf("[导航] %s %s → %s", p.side, from, dir)
	p.query = ""
	p.searching = false // 搜索中导航走：复位状态，旧搜索结果到达时 query 不匹配会被丢弃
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
	a.Safego("searchPane", func() {
		start := time.Now()
		var hits []vfs.Info
		if p.side == "cloud" {
			hits, _ = a.store.Search(context.Background(), q)
		} else {
			hits = searchLocal(localPath(p.cwd), q)
		}
		logf("[搜索] %s %q 命中 %d 项 耗时=%s", p.side, q, len(hits), time.Since(start).Round(time.Millisecond))
		a.win.Update(func() {
			if p.query == q {
				p.results = hits
				p.searching = false
				return
			}
			// 搜索期间用户改了关键词：旧结果作废，立即按新词重搜——
			// 否则 searching 永远不复位，该栏搜索卡死
			p.results = nil
			p.searching = true
			a.searchPane(p)
		})
	})
}

// searchLocal 本地栏搜索：带深度与遍历总量上限——从主目录搜会递归
// 近整个磁盘，期间搜索一直转圈。命中结果仍截断 200 条。
func searchLocal(dir, q string) []vfs.Info {
	if dir == "/" || dir == "" || strings.HasSuffix(dir, ":") {
		return nil // 根全盘搜索太大，仅支持进入子目录后搜
	}
	const (
		maxDepth   = 8    // 目录层级上限（相对起始目录）
		maxScanned = 5000 // 最多扫过的条目数，防巨目录
	)
	baseDepth := strings.Count(dir, "/")
	var out []vfs.Info
	scanned := 0
	_ = filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		scanned++
		if scanned > maxScanned {
			return filepath.SkipAll
		}
		if info.IsDir() {
			// 深度超限不再下钻；包管理/构建目录整棵跳过（海量小文件）
			if strings.Count(path, "/")-baseDepth >= maxDepth ||
				info.Name() == ".git" || info.Name() == "node_modules" ||
				info.Name() == "Library" || info.Name() == ".Trash" {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.Contains(strings.ToLower(info.Name()), strings.ToLower(q)) {
			out = append(out, vfs.Info{Path: toLocalVPath(path), Name: info.Name(), Size: info.Size(), ModTime: info.ModTime()})
			if len(out) >= 200 {
				return filepath.SkipAll
			}
		}
		return nil
	})
	return out
}

// stepDir 左右键目录导航：-1 回上级（已在根则不动），+1 进入最近操作
// 栏当前选中的文件夹（文件不响应）。导航后恢复选中：进入下级默认选
// 第一个条目，回到上级选中刚才所在的那个子目录。
// applySelectOnLoad 目录加载完成后应用待选中项（左右键导航的恢复），
// 匹配不到（目录刚被删等）就回落到第一项。条目还没加载出来时不消费
// selectOnLoad（本地栏异步加载的空帧会先到这里），等加载完的那帧再应用。

type cloudDrag struct{ Paths []string }

// sortEntries 就地排序条目，完全按当前排序列比较（目录不特殊处理，
// 与文件混排——Finder 的修改时间视图行为）。默认列（名称）大小写不敏感。
// equalEntry 判断两条目在当前排序列上是否相等（倒序时相等的元素不反转）。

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
	a.Safego("dirSize", func() {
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
	})
	return 0, false
}

// transferPanel 底部停靠的传输队列面板：横向排开任务，活跃在前，
// 每项含状态图标、进度条、百分比/速度。

func (a *App) dirSizeOf(side, path string) (int64, bool) {
	a.dirMu.Lock()
	defer a.dirMu.Unlock()
	sz, ok := a.dirSizes[side+"/"+path]
	if !ok || sz < 0 {
		return 0, false
	}
	return sz, true
}

func (a *App) setupDrop(c *ui.Context, p *pane, col ui.Element) {
	t := c.Theme()
	if p.side == "cloud" {
		// 接收本地栏拖出的本地绝对路径 → 上传
		if _, over := ui.DragOver[[]string](col); over {
			col.Border(2, t.Accent)
		}
		if paths, ok := ui.Drop[[]string](col); ok && len(paths) > 0 {
			a.uploadLocalPaths(paths)
		}
		// 接收 Finder 拖入的文件 → 上传。本应用自己拖出期间不高亮：
		// self-drag 也会触发 FileDragOver 且拖拽结束不一定有 Leave 事件
		//（AppKit 对 draggingExited 的回调不可靠），高亮会卡住
		if files := col.DroppedFiles(); len(files) > 0 {
			a.uploadLocalPaths(files)
		}
		if col.FileDragOver() && !a.selfDragOut {
			col.Border(2, t.Accent)
		}
		return
	}
	// 本地栏：接收云端栏拖出的云端 vpath → 下载到当前本地目录
	if _, over := ui.DragOver[cloudDrag](col); over {
		col.Border(2, t.Accent)
	}
	if d, ok := ui.Drop[cloudDrag](col); ok && len(d.Paths) > 0 {
		a.downloadToPane(d.Paths)
	}
}

// uploadLocalPaths 把一组本地路径加入上传队列（目标为云端栏当前目录）。
// downloadToPane 把云端路径下载到本地栏当前目录。
// ---------- 文件操作 ----------

// cloudDragLimit 单个云端文件拖出到 Finder 的大小上限（手势开始时同步
// 下载进临时文件，下载期间指针一移动就被判为拖拽、吞掉点击——上限越低
// 误伤点击的概率越小；更大文件走右键下载）。
// 文件夹不支持拖出（要同步递归下载整棵树）：用户 2026-12-13 决定先不做，
// 文件夹导出走右键下载。
const cloudDragLimit = 1 << 20

// setupCloudDragOut 云端文件行拖出到 Finder：DragDataFrom 的回调在拖拽
// 手势真正开始（移动过阈值）后才跑——此刻把文件下载到应用临时目录再以
// FileData 提供，Finder 复制走的是本地路径。回调要求迅速返回且不能等
// 主线程动作，所以 20MB 上限：超限返回空数据（Finder 落不下文件），
// 右键下载是兜底路径。临时文件由 temp.Cleanup 按天回收。
func (a *App) setupCloudDragOut(c *ui.Context, cell ui.Element, e vfs.Info) {
	cell.DragDataFrom(func() transfer.Data {
		// 本应用发起的原生拖出：AppKit 对 self-drag 不一定回调
		// draggingExited，云端栏的 FileDragOver 高亮会卡住——期间跳过高亮，
		// 拖拽结束（含取消）的 Done 回调清除
		a.selfDragOut = true
		logf("[拖出] %s size=%d", e.Path, e.Size)
		if e.Size > cloudDragLimit {
			logf("[拖出] %s 超过 1MB，请用右键下载", e.Path)
			return transfer.Data{}
		}
		tmp, err := temp.Prepare(e.Size)
		if err != nil {
			logf("[拖出] 临时空间不足 %s: %v", e.Path, err)
			return transfer.Data{}
		}
		rc, err := a.fs.Open(context.Background(), e.Path)
		if err != nil {
			logf("[拖出] 读取失败 %s: %v", e.Path, err)
			return transfer.Data{}
		}
		defer rc.Close()
		f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			logf("[拖出] 写临时文件失败 %s: %v", e.Path, err)
			return transfer.Data{}
		}
		n, cpErr := io.Copy(f, rc)
		closeErr := f.Close()
		if cpErr != nil || closeErr != nil || n != e.Size {
			logf("[拖出] 下载不完整 %s: n=%d err=%v/%v", e.Path, n, cpErr, closeErr)
			return transfer.Data{}
		}
		// 改名成真实文件名：Prepare 生成的是 open-<纳秒>.bin，Finder 复制
		// 用的是提供的路径名，不改名落盘的文件就叫 open-xxx.bin。同名冲突
		// 用 (1) 后缀（与下载落盘的 uniqueLocalPath 语义一致）。
		named := filepath.Join(filepath.Dir(tmp), vfs.SafeName(e.Name)+filepath.Ext(e.Name))
		for i := 1; ; i++ {
			if _, err := os.Stat(named); os.IsNotExist(err) {
				break
			}
			ext := filepath.Ext(e.Name)
			base := strings.TrimSuffix(vfs.SafeName(e.Name), ext)
			named = filepath.Join(filepath.Dir(tmp), fmt.Sprintf("%s(%d)%s", base, i, ext))
		}
		if err := os.Rename(tmp, named); err != nil {
			logf("[拖出] 改名失败 %s: %v", tmp, err)
			return transfer.Data{}
		}
		fd, ferr := transfer.FileData(named)
		if ferr != nil {
			logf("[拖出] 构建拖拽数据失败: %v", ferr)
			return transfer.Data{}
		}
		return fd
	}, transfer.DragOptions{
		Done: func(transfer.Result) {
			a.selfDragOut = false
			a.win.Invalidate() // 立即重绘清掉可能残留的高亮
		},
	})
}
