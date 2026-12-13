package app

// 空格预览（QuickLook 风格）：文件列表选中项按空格弹出预览，再按空格或
// Esc 关闭。本地文件直接读，云端文件走内容缓存（filecache，命中零下载）。
// 只预览图片与文本/代码；其余类型显示信息卡片，不下载。

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/wangs/cloudFile/app/icons"
	"github.com/wangs/cloudFile/cache"
	"github.com/wangs/cloudFile/filecache"
	"github.com/wangs/cloudFile/temp"
	"github.com/wangs/cloudFile/transfer"
	"github.com/wangs/cloudFile/vfs"
)

// previewTextLimitBytes 文本预览的大小上限（设置可配，config.TextPreviewMB）。
func (a *App) previewTextLimitBytes() int64 {
	mb := a.cfg.TextPreviewMB
	if mb <= 0 {
		mb = 5
	}
	return int64(mb) << 20
}

// 预览下载的大小上限：云端超过它不预览，提示用系统打开。
const previewDownloadLimit = 200 << 20

// 预览内容的种类。
type previewKind string

const (
	previewImage   previewKind = "image"
	previewText    previewKind = "text"
	previewUnknown previewKind = "unknown"
)

// previewState 一次预览的数据。kind 决定预览区怎么画；img/text 是解码
// 结果，loading/err 是云端下载的中间态。
type previewState struct {
	open bool
	side string // "local" | "cloud"，与来源栏一致
	path string // 云端 vpath 或本地绝对路径
	name string

	loading bool
	err     string
	kind    previewKind
	img     *ui.Bitmap
	text    string
	trunc   bool // 文本超上限被截断

	// Markdown 用渲染视图；纯文本用等长文字
	isMarkdown bool

	openedAt time.Time // 打开时刻（关闭日志算停留时长）

	// 文件夹详情
	dirInfo *previewDirInfo
}

// previewDirInfo 文件夹预览的统计：直含子项数与总大小（本地文件夹递归，
// 云端文件夹查缓存索引树）。
type previewDirInfo struct {
	dirs    int
	files   int
	size    int64
	counted bool // 总大小是否统计完整（云端目录树不在缓存时为 false）
}

// previewClassification 按扩展名决定预览种类。白名单之外的类型（视频、
// 音频、PDF、Office、压缩包等）一律不支持预览。
func previewClassification(name string) (previewKind, bool) {
	ext := strings.ToLower(filepath.Ext(name))
	switch ext {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp":
		return previewImage, false
	case ".md", ".markdown":
		return previewText, true
	}
	switch ext {
	case ".txt", ".go", ".json", ".xml", ".yml", ".yaml", ".sh",
		".py", ".js", ".ts", ".html", ".css", ".log", ".csv", ".sql",
		".toml", ".ini", ".conf", ".c", ".h", ".cpp", ".rs", ".java",
		".swift", ".kt", ".rb", ".php", ".bat", ".ps1":
		return previewText, false
	}
	// 无后缀的常见配置/脚本文件名
	base := strings.ToLower(filepath.Base(name))
	switch base {
	case "makefile", "gitignore", "dockerfile", "license", "readme":
		return previewText, base == "readme"
	}
	return previewUnknown, false
}

// previewTarget 当前要预览的条目：优先多选中的最后一项（右键/操作习惯），
// 否则当前选中行。两栏都有选中时优先最近操作的栏（a.lastPane）。
// 没有选中返回 ok=false。
func (a *App) previewTarget() (p *pane, e vfs.Info, ok bool) {
	panes := []*pane{a.local, a.cloud}
	if a.lastPane == "cloud" {
		panes = []*pane{a.cloud, a.local}
	}
	for _, cand := range panes {
		if es := cand.chosenEntries(cand.entries); len(es) > 0 {
			return cand, es[len(es)-1], true
		}
	}
	for _, cand := range panes {
		if cand.selected >= 0 && cand.selected < len(cand.entries) {
			return cand, cand.entries[cand.selected], true
		}
	}
	return nil, vfs.Info{}, false
}

// togglePreview 空格键：开着就关，否则预览当前选中项。
func (a *App) togglePreview() {
	a.enterKbNav()
	if a.preview.open {
		a.closePreview()
		return
	}
	// 按住空格的自动重复：关掉后紧接着的 repeat 会再次到这里，用时间
	// 防抖避免开-关-开抖动
	if time.Since(a.previewClosedAt) < 300*time.Millisecond {
		return
	}
	p, e, ok := a.previewTarget()
	if !ok {
		return
	}
	kind, isMD := previewClassification(e.Name)
	a.preview = previewState{
		open:       true,
		side:       p.side,
		path:       e.Path,
		name:       e.Name,
		kind:       kind,
		isMarkdown: isMD,
		openedAt:   time.Now(),
	}
	logf("[预览] 打开 %s %s kind=%v size=%d", p.side, e.Path, kind, e.Size)
	if e.IsDir {
		// 文件夹：显示详情卡片（子项统计），后台统计不阻塞
		a.preview.kind = previewUnknown
		a.previewLoadingDir(e)
		a.win.Invalidate()
		return
	}
	limit := a.previewTextLimitBytes()
	switch {
	case kind == previewUnknown:
		// 信息卡片，不下载
	case kind == previewText && e.Size > limit:
		// 文本超预览上限：不下载，提示
		a.preview.err = fmt.Sprintf("文件 %s，超过预览上限 %d MB", a.fmtSize(e.Size), limit>>20)
	case e.Size > previewDownloadLimit:
		a.preview.kind = previewUnknown
		a.preview.err = fmt.Sprintf("文件过大（%s），不支持预览", a.fmtSize(e.Size))
	case p.side == "cloud":
		// 缓存命中直接读，否则经传输队列下载入缓存
		key := filecache.Key(e)
		if filecache.Has(key, filepath.Ext(e.Name)) {
			logf("[预览] 缓存命中 %s", e.Path)
			filecache.Touch(key, filepath.Ext(e.Name))
			a.previewLoadLocal(filecache.Path(key, filepath.Ext(e.Name)))
		} else {
			a.preview.loading = true
			a.previewAsyncDownload(e, key)
		}
	default:
		a.previewLoadLocal(localPath(e.Path))
	}
	a.win.Invalidate()
}

// closePreview 关闭并释放预览状态。
func (a *App) closePreview() {
	if a.preview.open && !a.preview.openedAt.IsZero() {
		logf("[预览] 关闭 %s 停留 %s", a.preview.path, time.Since(a.preview.openedAt).Round(time.Millisecond))
	}
	a.preview.open = false
	a.preview.img = nil
	a.preview.text = ""
	a.preview.err = ""
	a.preview.loading = false
	a.previewSeq++
	a.previewClosedAt = time.Now()
}

// previewLoadingDir 统计文件夹详情：本地递归目录；云端查缓存索引树。
func (a *App) previewLoadingDir(e vfs.Info) {
	seq := a.previewSeq
	side := a.preview.side
	win := a.win
	a.Safego("previewLoad", func() {
		var info previewDirInfo
		if side == "local" {
			info = statLocalDir(localPath(e.Path))
		} else {
			info = statCloudDir(a.store, e.Path)
		}
		win.Update(func() {
			if seq != a.previewSeq || !a.preview.open {
				return
			}
			a.preview.dirInfo = &info
			win.Invalidate()
		})
	})
}

// statLocalDir 递归统计本地目录：子目录数、文件数、总大小。
func statLocalDir(root string) previewDirInfo {
	var info previewDirInfo
	filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || path == root {
			return nil
		}
		if d.IsDir() {
			info.dirs++
			return nil
		}
		info.files++
		if fi, err := d.Info(); err == nil {
			info.size += fi.Size()
		}
		return nil
	})
	info.counted = true
	return info
}

// statCloudDir 从缓存索引统计云端目录树：目录不在缓存时计数不完整。
func statCloudDir(st *cache.Store, dir string) previewDirInfo {
	var info previewDirInfo
	entries, ok, err := st.List(context.Background(), dir)
	if err != nil || !ok {
		return info // 目录不在缓存：全部为 0
	}
	for _, e := range entries {
		if e.IsDir {
			info.dirs++
			sub := statCloudDir(st, e.Path)
			info.dirs += sub.dirs
			info.files += sub.files
			info.size += sub.size
			info.counted = info.counted && sub.counted
		} else {
			info.files++
			info.size += e.Size
		}
	}
	info.counted = true
	return info
}

// previewStep 预览打开时按上下键：切换预览同目录的上/下一个条目
// （QuickLook 习惯）。纯键盘，不改表格选中。
func (a *App) previewStep(delta int) {
	a.enterKbNav()
	p, _, ok := a.previewTarget()
	if !ok || len(p.entries) == 0 {
		return
	}
	cur := p.selected
	if cur < 0 {
		cur = 0
	}
	next := cur + delta
	if next < 0 || next >= len(p.entries) {
		return
	}
	p.selected = next
	p.selPath = p.entries[next].Path
	a.lastPane = p.side
	// 同步表格的视觉选中：Table 有 Selection（多选集合）时行高亮只看它
	// （chosen() 优先查 Selection，Selected 只是键盘光标），所以要把
	// chosen 清空并设成目标行的 key；Choose 让列表按行号跟随并滚到可见
	if p.tableState != nil {
		p.chosen.Clear()
		p.chosen.Add(p.entries[next].Path)
		p.tableState.Choose(next)
		p.tableState.ScrollIntoView(next)
	}
	e := p.entries[next]

	// 原地换预览内容（保持 open，重置加载态）
	a.previewSeq++
	kind, isMD := previewClassification(e.Name)
	a.preview.side = p.side
	a.preview.path = e.Path
	a.preview.name = e.Name
	a.preview.kind = kind
	a.preview.isMarkdown = isMD
	a.preview.img = nil
	a.preview.text = ""
	a.preview.trunc = false
	a.preview.err = ""
	a.preview.dirInfo = nil
	if e.IsDir {
		a.preview.kind = previewUnknown
		a.previewLoadingDir(e)
	} else {
		limit := a.previewTextLimitBytes()
		switch {
		case kind == previewUnknown:
		case kind == previewText && e.Size > limit:
			a.preview.err = fmt.Sprintf("文件 %s，超过预览上限 %d MB", a.fmtSize(e.Size), limit>>20)
		case e.Size > previewDownloadLimit:
			a.preview.kind = previewUnknown
			a.preview.err = fmt.Sprintf("文件过大（%s），不支持预览", a.fmtSize(e.Size))
		case p.side == "cloud":
			key := filecache.Key(e)
			if filecache.Has(key, filepath.Ext(e.Name)) {
				filecache.Touch(key, filepath.Ext(e.Name))
				a.previewLoadLocal(filecache.Path(key, filepath.Ext(e.Name)))
			} else {
				a.preview.loading = true
				a.previewAsyncDownload(e, key)
			}
		default:
			a.previewLoadLocal(localPath(e.Path))
		}
	}
	a.win.Invalidate()
}

// previewLoadLocal 读本地文件填充预览。读文件与解码在后台 goroutine，
// 结果经 win.Update 回主线程（避免大文件卡 UI）。
func (a *App) previewLoadLocal(path string) {
	seq := a.previewSeq
	kind := a.preview.kind
	limit := a.previewTextLimitBytes()
	win := a.win
	a.Safego("previewLoad2", func() {
		switch kind {
		case previewImage:
			data, err := os.ReadFile(path)
			var bm *ui.Bitmap
			var derr string
			if err == nil {
				src, derr2 := ui.DecodeImage(data)
				if derr2 != nil {
					derr = "无法解码图片: " + derr2.Error()
				} else {
					bm, _ = src.(*ui.Bitmap)
					if bm == nil {
						derr = "该格式无法预览"
					}
				}
			} else {
				derr = "读取失败: " + err.Error()
			}
			win.Update(func() {
				if seq != a.previewSeq || !a.preview.open {
					return
				}
				if derr != "" {
					a.preview.err = derr
					a.preview.kind = previewUnknown
				} else {
					a.preview.img = bm
				}
				win.Invalidate()
			})
		case previewText:
			data, err := os.ReadFile(path)
			var text string
			var trunc bool
			var rerr string
			if err != nil {
				rerr = "读取失败: " + err.Error()
			} else {
				if int64(len(data)) > limit {
					data = data[:limit]
					trunc = true
				}
				text = string(data)
			}
			win.Update(func() {
				if seq != a.previewSeq || !a.preview.open {
					return
				}
				if rerr != "" {
					a.preview.err = rerr
				} else {
					a.preview.text, a.preview.trunc = text, trunc
				}
				win.Invalidate()
			})
		default:
			// unknown：预览卡片只显示信息，无需读文件
		}
	})
}

// previewAsyncDownload 云端文件：经传输队列下到临时目录，入内容缓存后
// 读。复用打开云端文件的下载路径（限流、重试、进度一致）。
func (a *App) previewAsyncDownload(e vfs.Info, key string) {
	win := a.win
	seq := a.previewSeq
	ext := filepath.Ext(e.Name)
	a.Safego("previewLoad3", func() {
		start := time.Now()
		local, err := temp.Prepare(e.Size)
		if err != nil {
			logf("[预览] 下载失败 %s: 临时空间 %v", e.Path, err)
			win.Update(func() {
				if seq == a.previewSeq && a.preview.open {
					a.preview.loading = false
					a.preview.err = "无法准备临时空间: " + err.Error()
				}
			})
			return
		}
		t := a.tq.EnqueueDownload(e.Path, local, e.Size)
		tk, ok := <-a.tq.Done(t.ID)
		if !ok || tk.State != transfer.StateDone {
			// 连 .part 一起清：预览临时副本不值得续传（下次预览重新
			// 下载），残件会占盘直到按天清理
			os.Remove(local)
			os.Remove(local + ".part")
			logf("[预览] 下载失败 %s state=%v", e.Path, tk.State)
			win.Update(func() {
				if seq == a.previewSeq && a.preview.open {
					a.preview.loading = false
					a.preview.err = "下载失败: " + e.Name
				}
			})
			return
		}
		logf("[预览] 下载完成 %s size=%d 耗时=%s", e.Path, e.Size, time.Since(start).Round(time.Millisecond))
		// 入内容缓存（改名/复制），后续预览与打开命中
		cached, ferr := filecache.Finalize(key, ext, local)
		if ferr != nil {
			cached = local // 入缓存失败不阻塞本次预览
		}
		win.Update(func() {
			if seq != a.previewSeq || !a.preview.open {
				return // 预览已切走：丢弃
			}
			a.preview.loading = false
			a.previewLoadLocal(cached)
			win.Invalidate()
		})
	})
}

// previewView 空格预览的模态卡片：文件名行 + 内容区 + 底部提示。
func (a *App) previewView(c *ui.Context) {
	t := c.Theme()
	pv := &a.preview
	ui.Modal(c, &pv.open, func() {
		// Modal 打开时 view 层的 Context.Shortcut 一律返回 false（mygo 把
		// 对话框外的按键屏蔽了），"再按空格关闭"只能在 Modal 内检查
		if c.Shortcut(0, ui.KeySpace) {
			a.closePreview()
		}
		// 上下键切换预览同目录的上/下一个条目
		if c.Shortcut(0, ui.KeyUp) {
			a.previewStep(-1)
		}
		if c.Shortcut(0, ui.KeyDown) {
			a.previewStep(1)
		}
		// 卡片约为窗口的 70%，封顶 960×640
		w, h := c.Size()
		w = min(w*0.7, 960)
		h = min(h*0.7, 640)
		ui.Column(c).Width(w).Height(h).Children(func() {
			// 标题行
			ui.Row(c).Gap(8).AlignItems(ui.Center).Padding(0, 0, 10, 0).Children(func() {
				ui.Icon(c, icons.FileIcon(pv.name)).Size(16, 16)
				ui.Text(c, pv.name).Bold().Grow(1).SingleLine()
			})

			// 内容区
			ui.Column(c).Grow(1).Fill().Justify(ui.Center).AlignItems(ui.Center).Children(func() {
				switch {
				case pv.loading:
					ui.Spinner(c)
					ui.Text(c, "正在下载…").TextColor(t.TextMuted)
				case pv.err != "":
					ui.Icon(c, icons.X).Size(28, 28).TextColor(t.Danger)
					ui.Text(c, pv.err).TextColor(t.TextMuted)
				case pv.dirInfo != nil:
					// 文件夹详情卡片
					di := pv.dirInfo
					ui.Icon(c, icons.Folder).Size(48, 48).TextColor(t.Accent)
					ui.Column(c).Gap(4).Padding(8, 0).Children(func() {
						a.infoRow(c, "包含子文件夹", fmt.Sprintf("%d 个", di.dirs))
						a.infoRow(c, "包含文件", fmt.Sprintf("%d 个", di.files))
						a.infoRow(c, "总大小", a.fmtSize(di.size))
						if !di.counted {
							a.infoRow(c, "说明", "部分子目录不在缓存，大小可能不完整")
						}
					})
				case pv.kind == previewImage && pv.img != nil:
					ui.Image(c, pv.img).Grow(1).Fill()
				case pv.kind == previewText && pv.isMarkdown && pv.text != "":
					ui.Scroll(c).Grow(1).Fill().Children(func() {
						mdView(c, pv.text)
					})
					if pv.trunc {
						ui.Textf(c, "文件过大，仅显示前 %d MB", a.cfg.TextPreviewMB).
							FontSize(11).TextColor(t.TextMuted)
					}
				case pv.kind == previewText && pv.text != "":
					ui.Scroll(c).Grow(1).Fill().Children(func() {
						ui.Text(c, pv.text).Font("Menlo").FontSize(12).Wrap()
					})
					if pv.trunc {
						ui.Textf(c, "文件过大，仅显示前 %d MB", a.cfg.TextPreviewMB).
							FontSize(11).TextColor(t.TextMuted)
					}
				default:
					// 不支持的类型：图标 + 基本信息
					ui.Icon(c, icons.FileIcon(pv.name)).Size(48, 48)
					ui.Text(c, "此文件类型不支持预览").TextColor(t.TextMuted)
				}
			})

			// 底部提示
			ui.Text(c, "空格或 Esc 关闭 · ↑↓ 切换").FontSize(11).TextColor(t.TextMuted)
		})
	})
}
