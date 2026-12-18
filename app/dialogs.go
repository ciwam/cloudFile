// 对话框：新建文件夹、重命名、详细信息、上传/下载确认、设置。
package app

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/wangs/cloudFile/config"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"github.com/wangs/cloudFile/app/icons"
	"github.com/wangs/cloudFile/webdav"
)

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

func (a *App) dialogs(c *ui.Context) {
	// 新建文件夹（云端）
	ui.Modal(c, &a.newDir, func() {
		a.dialogTitle(c, "新建文件夹")
		if ui.TextInput(c, &a.newDirName).Width(360).Placeholder("文件夹名称").AutoFocus().Submitted() {
			a.createDir()
		}
		a.dialogActions(c, "创建", a.createDir, func() { a.newDir = false })
	})
	// 重命名（本地/云端共用；标题避开按钮文字，headless 测试按文本点击才不歧义）
	ui.Modal(c, &a.renameMode, func() {
		a.dialogTitle(c, "重命名项目")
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
	// 上传同名冲突三选：批次暂停，用户选覆盖/跳过/自动改名后入队
	ui.Modal(c, &a.showConflict, func() {
		t := c.Theme()
		a.dialogTitle(c, "同名冲突")
		ui.Textf(c, "%d 个文件在云端已存在同名文件，选择处理方式：", len(a.pendingConflicts)).Wrap()
		ui.Column(c).Gap(4).Padding(8).Radius(8).Background(t.Surface).FillWidth().Children(func() {
			for _, cf := range a.pendingConflicts {
				ui.Text(c, conflictSummary(cf)).SingleLine().FontSize(12).TextColor(t.TextMuted)
			}
		})
		choice := func(label, value string) {
			ui.Radio(c, &a.conflictChoice, value, label)
		}
		choice("覆盖云端文件", "overwrite")
		choice("跳过（保留云端）", "skip")
		choice("自动改名（xxx(1).ext）", "rename")
		ui.Checkbox(c, &a.conflictApplyAll, "本次上传全部应用此选择")
		ui.Text(c, "覆盖后云端原文件不可恢复。").Wrap().FontSize(12).TextColor(t.Danger)
		a.dialogActions(c, "继续上传", a.confirmConflict, a.cancelConflict)
	})
	// 下载（文件或整个文件夹回本地；可选下载后删云端副本——腾空间）。
	// 目标默认左侧当前目录，回车即确认；可改自选位置（选择…或手输路径）
	ui.Modal(c, &a.confirmMigrate, func() {
		t := c.Theme()
		a.dialogTitle(c, "下载到本地")
		if len(a.migratePaths) == 1 {
			ui.Textf(c, "将把 %s 下载到所选位置。", a.migratePaths[0]).Wrap()
		} else {
			ui.Textf(c, "将把 %d 项下载到所选位置。", len(a.migratePaths)).Wrap()
		}
		ui.Text(c, "文件夹会递归下载整个目录树。").Wrap().TextColor(t.TextMuted)
		// 目标位置：单选 左侧当前目录 / 自选
		ui.Radio(c, &a.migrateCustom, false, "下载到左侧当前目录（"+localPath(a.local.cwd)+"）")
		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Radio(c, &a.migrateCustom, true, "其他位置")
			if a.migrateCustom {
				if ui.TextInput(c, &a.migrateCustomDir).Grow(1).Placeholder(mustHome()).Submitted() {
					a.confirmMigrate = false
					a.startMigrateCustom(false)
				}
				if ui.Button(c.Key("migrate-pick"), "选择…").Clicked() {
					a.pickDownloadDir()
				}
			}
		})
		ui.Text(c, "「下载并删云端副本」只在全部下载校验成功后删除，云端删除不可恢复。").Wrap().TextColor(t.Danger)
		ui.Row(c).Gap(8).Justify(ui.End).Padding(10, 0, 0, 0).Children(func() {
			if ui.Button(c, "取消").Clicked() {
				a.confirmMigrate = false
			}
			if ui.Button(c, "下载并删云端副本").Clicked() {
				a.confirmMigrate = false
				logf("[下载] 用户选择下载后删云端（%d 项）", len(a.migratePaths))
				a.startMigrateFromDialog(true)
			}
			if ui.PrimaryButton(c, "下载").Clicked() {
				a.confirmMigrate = false
				a.startMigrateFromDialog(false)
			}
		})
	})
	// 云端删除确认：WebDAV 删除即永久丢失，无最近删除兜底
	ui.Modal(c, &a.confirmDeleteCloud, func() {
		t := c.Theme()
		a.dialogTitle(c, "删除云端文件？")
		n := len(a.deleteCloudPaths)
		if n == 1 {
			ui.Textf(c, "将永久删除 %s。", a.deleteCloudPaths[0].Path).Wrap()
		} else {
			var total int64
			for _, e := range a.deleteCloudPaths {
				total += e.Size
			}
			ui.Textf(c, "将永久删除选中的 %d 项（共 %s）。", n, a.fmtSize(total)).Wrap()
		}
		ui.Text(c, "云端删除不可恢复（123 网盘无最近删除）。").Wrap().TextColor(t.Danger)
		a.dialogActions(c, "永久删除", func() {
			a.confirmDeleteCloud = false
			for _, e := range a.deleteCloudPaths {
				a.deleteCloudEntry(e)
			}
			a.deleteCloudPaths = nil
			logf("[menu] 确认删除云端 %d 项", n)
		}, func() {
			a.confirmDeleteCloud = false
			a.deleteCloudPaths = nil
		})
	})
	// 本地删除确认（配置 ConfirmDelete；进废纸篓可恢复，语气比云端轻）
	ui.Modal(c, &a.confirmDeleteLocal, func() {
		a.dialogTitle(c, "移到废纸篓？")
		n := len(a.deleteLocalPaths)
		if n == 1 {
			ui.Textf(c, "将把 %s 移到废纸篓。", a.deleteLocalPaths[0].Path).Wrap()
		} else {
			ui.Textf(c, "将把选中的 %d 项移到废纸篓。", n).Wrap()
		}
		a.dialogActions(c, "移到废纸篓", func() {
			a.confirmDeleteLocal = false
			paths := a.deleteLocalPaths
			a.deleteLocalPaths = nil
			logf("[menu] 确认移到废纸篓 %d 项", n)
			a.trashLocalEntries(paths)
		}, func() {
			a.confirmDeleteLocal = false
			a.deleteLocalPaths = nil
		})
	})
	// 传输中退出确认：OnBeforeQuit 拦下后弹；"仍要退出"置标志再 Quit
	ui.Modal(c, &a.confirmQuit, func() {
		t := c.Theme()
		a.dialogTitle(c, "还有传输任务在进行")
		ui.Textf(c, "有 %d 个传输任务未完成，退出后任务将中断（云端可能留下不完整文件）。", a.quitPendingCount).Wrap()
		ui.Text(c, "确定要退出吗？").Wrap().TextColor(t.Danger)
		a.dialogActions(c, "仍要退出", func() {
			a.confirmQuit = false
			a.quitConfirmed = true // Quit() 再触发 OnBeforeQuit 时放行
			logf("[退出] 用户确认带任务退出（%d 个进行中）", a.quitPendingCount)
			mygo.App.Quit()
		}, func() {
			a.confirmQuit = false
			a.quitConfirmed = false
			logf("[退出] 用户取消退出（%d 个任务进行中）", a.quitPendingCount)
		})
	})
	// 重新连接：改服务器/账号/密码/显示名，保存后换 FS 立即生效
	ui.Modal(c, &a.showReconnect, func() {
		a.dialogTitle(c, "重新连接云端")
		ui.Column(c).Gap(8).Children(func() {
			ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, "服务器").Width(60)
				ui.TextInput(c, &a.reconnectServer).Grow(1).Placeholder("https://webdav.123pan.cn/webdav")
			})
			ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, "账号").Width(60)
				ui.TextInput(c, &a.reconnectUser).Grow(1)
			})
			ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, "密码").Width(60)
				ui.TextInput(c, &a.reconPwd).Grow(1).Password()
			})
			ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, "显示名").Width(60)
				ui.TextInput(c, &a.reconnectName).Grow(1).Placeholder("右侧云端栏标题，留空用默认")
			})
		})
		a.dialogActions(c, "重连", a.applyReconnect, func() { a.showReconnect = false })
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
			// 隐藏滚动条：设置项不多，条本身抢眼（用户反馈）；滚轮/
			// 触控板/键盘滚动不受影响
			ui.Scroll(c).MaxHeight(460).Scrollbars(false).Children(func() {
				ui.Column(c).Fill().Gap(2).Children(func() {
					a.settingsSection(c, "云端账号")
					a.settingsRow(c, "连接的网盘", "改服务器/账号/密码后重新连接；密码密文存本地，密钥在系统钥匙串。", func() {
						if ui.Button(c, "重新连接…").Clicked() {
							a.openReconnect()
						}
					})
					a.settingsSection(c, "通用")
					a.settingsRow(c, "软件更新", "当前版本 "+versionLabel()+"。有新版时打开下载页获取安装包（国内加速检查，手动安装）。", func() {
						a.updateControls(c)
					})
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
						label := map[string]string{"three": "根目录起三层", "tree": "整树增量校验"}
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
					a.settingsSection(c, "删除与副本")
					a.settingsRow(c, "删除本地文件前确认", "关闭后点「移到废纸篓」直接删（仍可从废纸篓恢复）。云端删除始终确认。", func() {
						ui.Switch(c, &a.cfg.ConfirmDelete)
					})
					a.settingsRow(c, "上传后删除本地副本", "开启后，普通上传（拖放/菜单）也走批次语义：全部成功才把本地副本移入废纸篓，任一失败全保留。", func() {
						ui.Switch(c, &a.cfg.DeleteAfterUpload)
					})
					a.settingsRow(c, "临时文件保留天数", "打开/预览云端文件的临时副本保留天数，超期定期清理。", func() {
						ui.TextInput(c, &a.tempDaysText).Width(80)
					})
					a.settingsSection(c, "传输")
					a.settingsRow(c, "同时上传数", "并发上传任务上限。123 盘并发过高会触发服务端限流，建议 2-4。", func() {
						ui.TextInput(c, &a.uploadConcText).Width(80)
					})
					a.settingsRow(c, "同时下载数", "并发下载任务上限。建议 2-4。", func() {
						ui.TextInput(c, &a.downloadConcText).Width(80)
					})
					a.settingsSection(c, "扩展 · AI")
					a.settingsRow(c, "通过 MCP 连接的代理", "开启后，AI 代理可以通过本地 MCP 接口浏览和传输文件。", func() {
						ui.Switch(c, &a.cfg.MCPEnabled)
					})
					if a.cfg.MCPEnabled {
						a.settingsRow(c, "端口", "MCP 服务监听的本地端口（仅 127.0.0.1）。", func() {
							ui.TextInput(c, &a.mcpPortText).Width(120)
						})
						a.settingsRow(c, "连接令牌", "客户端配置一次即可，重启应用不失效。泄露时重新生成（旧令牌立即失效，客户端需更新）。", func() {
							ui.Text(c, a.mcpTokenDisplay()).FontSize(11).TextColor(t.TextMuted).SingleLine()
							if ui.Button(c.Key("mcp-copy"), "复制").Clicked() {
								c.WriteClipboard(a.mcpSrv.Token())
							}
							if ui.Button(c.Key("mcp-rotate"), "重新生成").Clicked() {
								if tok, err := a.rotateMCPToken(); err == nil {
									c.WriteClipboard(tok)
								}
							}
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
	// 更新包下载完成：现在安装（退出并覆盖）还是稍后手动点。注册在设置
	// 弹窗之后——overlay 后构建的在上层，否则会被设置弹窗挡住看不见
	//（"点安装更新没反应"的根因）
	ui.Modal(c, &a.confirmUpdateInstall, func() {
		t := c.Theme()
		ui.Row(c).Gap(8).AlignItems(ui.Center).Padding(0, 0, 10, 0).Children(func() {
			ui.Icon(c, icons.Cloud).Size(18, 18).TextColor(t.Accent)
			ui.Textf(c, "新版本 %s 已下载", a.upd.newVer).Bold().FontSize(15).Grow(1)
		})
		ui.Text(c, "是否立即安装？应用将退出并完成覆盖，然后自动重新打开。").
			TextColor(t.TextMuted).Wrap()
		ui.Row(c).Gap(8).Justify(ui.End).Padding(10, 0, 0, 0).Children(func() {
			if ui.Button(c, "稍后再说").Clicked() {
				a.confirmUpdateInstall = false
			}
			if ui.PrimaryButton(c, "现在安装").Clicked() {
				a.confirmUpdateInstall = false
				a.installDownloaded()
			}
		})
	})
}

// updateControls 软件更新行的右侧控件：按检查/下载/待安装状态切换显示。
// 发现新版 → "下载更新"后台下载（带进度）→ 完成弹窗问"现在安装/稍后"；
// 稍后的可随时点"安装更新"继续。
func (a *App) updateControls(c *ui.Context) {
	t := c.Theme()
	switch {
	case a.upd.installing:
		ui.Spinner(c)
		ui.Text(c, "正在安装…").TextColor(t.TextMuted)
	case a.upd.downloaded != "":
		ui.Textf(c, "新版本 %s 已就绪", a.upd.newVer).TextColor(t.Success)
		if ui.PrimaryButton(c.Key("update-install"), "安装更新").Clicked() {
			a.confirmUpdateInstall = true
		}
	case a.upd.downloading:
		if a.upd.progress > 0 {
			ui.Textf(c, "下载中 %.0f%%", a.upd.progress*100).TextColor(t.TextMuted)
		} else {
			ui.Text(c, "连接中…").TextColor(t.TextMuted)
		}
	case a.upd.newVer != "":
		ui.Textf(c, "新版本 %s", a.upd.newVer).TextColor(t.Accent)
		if ui.PrimaryButton(c.Key("update-download"), "下载更新").Clicked() {
			a.upd.err = ""
			a.startDownload()
		}
		if ui.Button(c.Key("update-page"), "打开下载页").Clicked() {
			a.openReleasePage()
		}
	case a.upd.checking:
		ui.Spinner(c)
	default:
		if ui.Button(c.Key("update-check"), "检查更新").Clicked() {
			a.upd.checking = true
			a.upd.err = ""
			a.upd.newVer = ""
			a.upd.downloaded = ""
			a.checkForUpdate()
		}
	}
	if a.upd.err != "" {
		ui.Text(c, a.upd.err).FontSize(11).TextColor(t.Danger).Wrap().Shrink(1)
	}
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

// openReconnect 打开重新连接对话框，草稿预填当前凭据。
func (a *App) openReconnect() {
	if a.creds == nil {
		return
	}
	c, err := a.creds.Load()
	if err != nil {
		logf("[重连] 读凭据失败: %v", err)
		return
	}
	a.reconnectServer, a.reconnectUser = c.Server, c.Username
	if a.reconnectServer == "" {
		a.reconnectServer = config.DefaultServer // 首次配置预填默认地址
	}
	a.reconPwd, a.reconnectName = c.Password, c.Name
	// 设置页与重连弹窗都是 Modal：同时开会让设置页盖住重连弹窗（用户
	// 看不到），先关设置页
	a.showMCPSet = false
	a.showReconnect = true
}

// applyReconnect 保存凭据并重建 WebDAV 后端立即生效：换 FS（传输队列
// 同步换）、云端栏回根刷新、显示名更新。失败（校验不通过）保留对话框。
func (a *App) applyReconnect() {
	server := strings.TrimSpace(a.reconnectServer)
	user := strings.TrimSpace(a.reconnectUser)
	if server == "" || user == "" || a.reconPwd == "" {
		a.cloud.loadErr = "服务器、账号、密码都不能为空"
		return
	}
	// 索引运行中重连：ResetForAccount 清库与运行中的写入交错会让缓存
	// 混入两账号的数据。stopIndexJob 只投递取消信号，其收尾在 win.Update
	// 队列里——主线程在本帧内 sleep 等不到它（run loop 被本帧阻塞）。
	// 做法：保存重连参数并标记"待执行"，索引收尾的 win.Update 回调接力
	// （见 idxJobDone 的 pendingReconnect 检查）。
	if a.idxRunning {
		a.stopIndexJob()
		a.pendingReconnect = true
		a.cloud.loadErr = "正在停止索引，完成后自动重连…"
		return
	}
	// 连通性校验（fs.List 最长 15s）放 goroutine：主线程同步跑会冻结
	// 窗口（Round 4 I2a）。弹窗保持打开显示"连接中…"，完成后接管。
	// 重连参数此刻在主线程捕获成局部值。
	pwd := a.reconPwd
	a.showReconnect = true
	a.cloud.loadErr = "正在连接…"
	go func() {
		if err := a.verifyAndApplyReconnect(server, user, pwd, strings.TrimSpace(a.reconnectName)); err != nil {
			a.win.Update(func() {
				a.cloud.loadErr = "重连失败: " + err.Error()
			})
			return
		}
	}()
}

// verifyAndApplyReconnect 重连的网络校验与切换（goroutine 里跑；状态
// 写回走 win.Update）。成功时弹窗关闭、云端栏刷新。
func (a *App) verifyAndApplyReconnect(server, user, pwd, name string) error {
	fs := webdav.New(webdav.Config{BaseURL: server, Username: user, Password: pwd})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := fs.List(ctx, "."); err != nil {
		logf("[重连] 校验失败 %s: %v", server, err)
		return fmt.Errorf("连接失败: %w", err)
	}
	a.win.Update(func() { a.showReconnect = false })
	if err := a.creds.Save(server, user, pwd, name); err != nil {
		logf("[重连] 凭据保存失败（本次会话仍用新值）: %v", err)
	}
	// 账号指纹：不同账号/密码的云端可读路径不同，旧索引对新视角无效。
	// 指纹变化即清缓存，索引状态归零，启动流程会自动全量重建。
	if reset, err := a.store.ResetForAccount(context.Background(), a.accountFingerprint(server, user, pwd)); err != nil {
		logf("[重连] 缓存重置失败（继续，用旧缓存）: %v", err)
	} else if reset {
		logf("[重连] 账号已变化，本地索引已清除，将重新全量索引")
	}
	// 状态写回主线程（本函数在 goroutine 里跑，Round 4 I2）
	a.win.Update(func() {
		a.fs = fs
		a.tq.SetFS(fs)
		a.cloudName = cmp.Or(name, "云端")
		logf("[重连] 已切换到 %s 账号=%s 显示名=%s", server, user, a.cloudName)
		a.navigatePane(a.cloud, ".")
	})
	return nil
}

// accountFingerprint 账号指纹：服务器+用户名+密码（不同应用密码的可读
// 路径可能不同）。不存明文，sha256 取前 8 字节 hex。
func (a *App) accountFingerprint(server, user, password string) string {
	sum := sha256.Sum256([]byte(server + "|" + user + "|" + password))
	return hex.EncodeToString(sum[:8])
}
