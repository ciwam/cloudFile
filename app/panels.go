// 底部面板：传输进度、传输记录、索引任务。
package app

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/wangs/cloudFile/app/icons"
	"github.com/wangs/cloudFile/transfer"
)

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
		// 标题：状态摘要 + 总进度/总速度 + 关闭（进度/记录已拆为两个独立面板）
		ui.Row(c).Padding(8, 14).Gap(10).AlignItems(ui.Center).Children(func() {
			if active > 0 {
				ui.Spinner(c)
				var totalSize, totalDone int64
				var speedBps float64
				for _, tk := range sorted {
					switch tk.State {
					case transfer.StateRunning, transfer.StateVerifying:
						if tk.Size > 0 {
							totalSize += tk.Size
							totalDone += tk.Done
							speedBps += float64(tk.Speed) // 瞬时速度（滑动窗口）
						}
					case transfer.StatePending:
						totalSize += tk.Size
					}
				}
				ui.Textf(c, "传输 %d 个进行中", active).TextColor(t.TextMuted)
				if totalSize > 0 {
					ui.Textf(c, "总计 %s / %s", a.fmtSize(totalDone), a.fmtSize(totalSize)).FontSize(11).SingleLine()
					ui.Progress(c, float64(totalDone)/float64(totalSize)).Width(120).Height(4)
					if speedBps > 0 {
						ui.Textf(c, "%s/s", a.fmtSize(int64(speedBps))).FontSize(11).TextColor(t.TextMuted).SingleLine()
					}
				}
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
			ui.Row(c).Padding(0, 14, 8, 8).Gap(8).Justify(ui.End).Children(func() {
				// 全部取消：按批次归并，Running 的逐个取消、Pending 的直接停
				batches := map[int]bool{}
				hasLoose := false
				for _, tk := range sorted {
					switch tk.State {
					case transfer.StateRunning, transfer.StatePending, transfer.StateVerifying:
						if tk.Batch > 0 {
							batches[tk.Batch] = true
						} else {
							hasLoose = true
						}
					}
				}
				if len(batches) > 0 || hasLoose {
					if ui.Button(c.Key("cancel-all"), "全部取消").Clicked() {
						loose := 0
						for _, tk := range sorted {
							if tk.Batch == 0 {
								switch tk.State {
								case transfer.StateRunning, transfer.StatePending, transfer.StateVerifying:
									loose++
								}
							}
						}
						logf("[队列] 用户取消全部传输（%d 批 %d 个散任务）", len(batches), loose)
						for b := range batches {
							a.tq.CancelBatch(b)
						}
						for _, tk := range sorted {
							if tk.Batch == 0 {
								switch tk.State {
								case transfer.StateRunning, transfer.StatePending, transfer.StateVerifying:
									a.tq.Cancel(tk.ID)
								}
							}
						}
					}
				}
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
		case tk.State == transfer.StateInterrupted:
			ic, iconColor = icons.Dash, t.Warning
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
		case transfer.StateFailed, transfer.StateInterrupted:
			if tk.Err != "" {
				ui.Text(c, tk.Err).FontSize(11).TextColor(t.Danger).Grow(2).SingleLine()
			}
		}
		ui.Text(c, stateText).TextColor(stateColor).FontSize(11).SingleLine()
		if tk.State == transfer.StateRunning || tk.State == transfer.StatePending {
			if ui.Button(c.Key(fmt.Sprintf("cancel-%d", tk.ID)), "取消").Clicked() {
				logf("[队列] 用户取消 #%d %s", tk.ID, tk.Remote)
				a.tq.Cancel(tk.ID)
			}
		}
		if tk.State == transfer.StateFailed || tk.State == transfer.StateInterrupted {
			if ui.Button(c.Key(fmt.Sprintf("retry-%d", tk.ID)), "重试").Clicked() {
				a.tq.Retry(tk.ID)
			}
		}
	})
}

// transState 任务状态文案与颜色。Done 但带 Err（如上传成功删本地失败）
// 的任务不算纯成功：文案换警示，让用户知道有残留问题。
func (a *App) transState(tk transfer.Task, t *ui.Theme) (string, ui.Color) {
	switch tk.State {
	case transfer.StateDone:
		if tk.Err != "" {
			return "成功（有警告）", t.Warning
		}
		return "完成", t.Success
	case transfer.StateFailed:
		return "失败", t.Danger
	case transfer.StateCanceled:
		return "已取消", t.TextMuted
	case transfer.StateInterrupted:
		return "中断（上次退出）", t.Warning
	case transfer.StatePending:
		return "等待中", t.TextMuted
	case transfer.StateVerifying:
		return "校验中", t.TextMuted
	default:
		return "", t.TextMuted
	}
}

// transSpeed 任务进行中的传输速度：用队列上报的瞬时速度（滑动窗口 2s），
// 比全程平均更真实；尚未有速度样本（刚开始 250ms 内）退回百分比显示。
func (a *App) transSpeed(tk transfer.Task) string {
	if tk.Speed > 0 {
		pct := 0.0
		if tk.Size > 0 {
			pct = float64(tk.Done) / float64(tk.Size) * 100
		}
		return fmt.Sprintf("%s/s · %.0f%%", a.fmtSize(tk.Speed), pct)
	}
	if tk.StartedAt.IsZero() || tk.Done <= 0 || tk.Size <= 0 {
		return ""
	}
	secs := time.Since(tk.StartedAt).Seconds()
	if secs < 1 {
		return ""
	}
	return fmt.Sprintf("%.0f%%", float64(tk.Done)/float64(tk.Size)*100)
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
				a.saveTransState() // 落盘同步：不留着已清掉的历史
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
		} else if tk.State == transfer.StateDone && tk.Err != "" {
			ui.Text(c, tk.Err).FontSize(11).TextColor(t.Warning).Grow(2).SingleLine()
		} else if tk.Size > 0 {
			ui.Text(c, a.fmtSize(tk.Size)).FontSize(11).TextColor(t.TextMuted)
		}
		dir := "→ 云端"
		if tk.Kind == "download" {
			dir = "→ 本地"
		}
		ui.Text(c, dir).FontSize(11).TextColor(t.TextMuted).SingleLine()
		ui.Textf(c, "%s %s", stateText, when.Format("15:04")).FontSize(11).TextColor(stateColor).SingleLine()
		if tk.State == transfer.StateFailed || tk.State == transfer.StateInterrupted {
			// 历史记录里的任务快照带原 ID，直接可重试（中断任务来自落盘恢复）
			if ui.Button(c.Key(fmt.Sprintf("history-retry-%d", tk.ID)), "重试").Clicked() {
				a.tq.Retry(tk.ID)
			}
		}
	})
}

// dialogTitle 对话框统一标题：15 号加粗，与内容留出间距。

func searchPlaceholder(side string) string {
	if side == "cloud" {
		return "搜索云端文件"
	}
	return "搜索本地文件"
}

func (a *App) indexPanel(c *ui.Context) {
	t := c.Theme()
	last := a.store.LastIndexed(context.Background())
	ui.Column(c).Grow(1).Fill().Border(1, t.Border).Background(t.Background).Children(func() {
		ui.Row(c).Padding(8, 14).Gap(10).AlignItems(ui.Center).Children(func() {
			if a.idxRunning {
				ui.Spinner(c)
				if a.idxDone > 0 {
					ui.Textf(c, "正在索引云端文件…已检索 %d 个", a.idxDone).TextColor(t.TextMuted)
				} else {
					ui.Text(c, "正在索引云端文件…").TextColor(t.TextMuted)
				}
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
				logf("[索引] 用户手动重建索引")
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

// logPanel 底部日志面板：logf 写入的运行日志（环形缓冲，最新在底部，
// 自动滚到末尾）。用于排查问题时不依赖终端。
func (a *App) logPanel(c *ui.Context) {
	t := c.Theme()
	a.mu.Lock()
	lines := make([]string, len(a.logLines))
	copy(lines, a.logLines)
	full := a.logFull
	a.mu.Unlock()

	ui.Column(c).Grow(1).Fill().Border(1, t.Border).Background(t.Background).Children(func() {
		ui.Row(c).Padding(8, 14).Gap(10).AlignItems(ui.Center).Children(func() {
			ui.Text(c, "日志").Bold()
			if full {
				ui.Textf(c, "最近 %d 条", logMaxLines).TextColor(t.TextMuted)
			} else {
				ui.Textf(c, "%d 条", len(lines)).TextColor(t.TextMuted)
			}
			ui.Spacer(c)
			if len(lines) > 0 && ui.Button(c.Key("log-copy"), "复制全部").Clicked() {
				c.WriteClipboard(strings.Join(lines, "\n"))
			}
			if len(lines) > 0 && ui.Button(c.Key("log-clear"), "清空").Clicked() {
				a.mu.Lock()
				a.logLines = nil
				a.logFull = false
				a.mu.Unlock()
			}
			if ui.Button(c.Key("log-close"), "×").Clicked() {
				a.showTrans = false
			}
		})
		if len(lines) == 0 {
			ui.Column(c).Grow(1).Fill().Justify(ui.Center).AlignItems(ui.Center).Children(func() {
				ui.Text(c, "暂无日志").TextColor(t.TextMuted)
			})
			return
		}
		ui.Scroll(c).Grow(1).Fill().Padding(0, 8, 8, 8).Children(func() {
			ui.Column(c).Fill().Children(func() {
				for _, line := range lines {
					ui.Text(c, line).FontSize(11).SingleLine()
				}
			})
		})
	})
}

// setupDrop 让整栏接收对侧拖出的值。云端栏还接收 Finder 拖入的文件。
