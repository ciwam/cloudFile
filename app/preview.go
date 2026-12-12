package app

// 空格预览（QuickLook 风格）：文件列表选中项按空格弹出预览，再按空格或
// Esc 关闭。本地文件直接读，云端文件先经传输队列下到临时目录。支持常见
// 图片与文本；其余类型显示文件信息卡片。

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/wangs/cloudFile/app/icons"
	"github.com/wangs/cloudFile/temp"
	"github.com/wangs/cloudFile/transfer"
	"github.com/wangs/cloudFile/vfs"
)

// 预览文本的大小上限：超过只读前面一段，显示"已截断"。
const previewTextLimit = 2 << 20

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
}

// previewClassification 按扩展名决定预览种类。
func previewClassification(name string) previewKind {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp":
		return previewImage
	case ".txt", ".md", ".go", ".json", ".xml", ".yml", ".yaml", ".sh",
		".py", ".js", ".ts", ".html", ".css", ".log", ".csv", ".sql",
		".toml", ".ini", ".conf", ".c", ".h", ".cpp", ".rs", ".java",
		".swift", ".kt", ".rb", ".php", ".bat", ".ps1", ".makefile", ".gitignore":
		return previewText
	default:
		return previewUnknown
	}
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
	if !ok || e.IsDir {
		return
	}
	a.preview = previewState{
		open: true,
		side: p.side,
		path: e.Path,
		name: e.Name,
		kind: previewClassification(e.Name),
	}
	if e.Size > previewDownloadLimit {
		a.preview.kind = previewUnknown
		a.preview.err = fmt.Sprintf("文件过大（%s），不支持预览", a.fmtSize(e.Size))
	} else if p.side == "cloud" {
		a.preview.loading = true
		a.previewAsyncDownload(e)
	} else {
		a.previewLoadLocal(localPath(e.Path))
	}
	a.win.Invalidate()
}

// closePreview 关闭并释放预览状态。
func (a *App) closePreview() {
	a.preview.open = false
	a.preview.img = nil
	a.preview.text = ""
	a.preview.err = ""
	a.preview.loading = false
	a.previewSeq++
	a.previewClosedAt = time.Now()
}

// previewLoadLocal 读本地文件填充预览。读文件与解码在后台 goroutine，
// 结果经 win.Update 回主线程（避免大文件卡 UI）。
func (a *App) previewLoadLocal(path string) {
	seq := a.previewSeq
	kind := a.preview.kind
	win := a.win
	go func() {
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
				if len(data) > previewTextLimit {
					data = data[:previewTextLimit]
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
	}()
}

// previewAsyncDownload 云端文件：经传输队列下到临时目录，完成后按本地
// 读。复用打开云端文件的下载路径（限流、重试、进度一致）。
func (a *App) previewAsyncDownload(e vfs.Info) {
	win := a.win
	seq := a.previewSeq
	go func() {
		local, err := temp.Prepare(e.Size)
		if err != nil {
			win.Update(func() {
				if seq == a.previewSeq && a.preview.open {
					a.preview.loading = false
					a.preview.err = "无法准备临时空间: " + err.Error()
				}
			})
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
		done := false
		for _, tk := range a.tq.Tasks() {
			if tk.ID == t.ID && tk.State == transfer.StateDone {
				done = true
			}
		}
		if !done {
			os.Remove(local)
			win.Update(func() {
				if seq == a.previewSeq && a.preview.open {
					a.preview.loading = false
					a.preview.err = "下载失败: " + e.Name
				}
			})
			return
		}
		win.Update(func() {
			if seq != a.previewSeq || !a.preview.open {
				return // 预览已切走：丢弃
			}
			a.preview.loading = false
			a.previewLoadLocal(local)
			win.Invalidate()
		})
	}()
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
				case pv.kind == previewImage && pv.img != nil:
					ui.Image(c, pv.img).Grow(1).Fill()
				case pv.kind == previewText && pv.text != "":
					ui.Scroll(c).Grow(1).Fill().Children(func() {
						ui.Text(c, pv.text).Font("Menlo").FontSize(12).Wrap()
					})
					if pv.trunc {
						ui.Text(c, "文件过大，仅显示前 2 MB").FontSize(11).TextColor(t.TextMuted)
					}
				default:
					// 不支持的类型：图标 + 基本信息
					ui.Icon(c, icons.FileIcon(pv.name)).Size(48, 48)
					ui.Text(c, "此文件类型不支持预览").TextColor(t.TextMuted)
				}
			})

			// 底部提示
			ui.Text(c, "空格或 Esc 关闭").FontSize(11).TextColor(t.TextMuted)
		})
	})
}
