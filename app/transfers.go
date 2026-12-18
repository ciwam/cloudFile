// 文件操作与传输编排：打开/创建/重命名落库、拖放上传下载、
// 目录树传输、回迁（下载后删云端）。
package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/egoist/mygo"
	"github.com/wangs/cloudFile/filecache"
	"github.com/wangs/cloudFile/temp"
	"github.com/wangs/cloudFile/transfer"
	"github.com/wangs/cloudFile/vfs"
)

func (a *App) uploadLocalPaths(paths []string) {
	logf("[拖放] 上传 %d 项 → %s", len(paths), a.cloud.cwd)
	base := a.cloud.cwd
	// 两阶段：先收集清单并检测同名冲突（有冲突弹三选对话框），后入队。
	// 配置 DeleteAfterUpload 开启时普通上传也走"上传后删本地"批次语义。
	batch := 0
	if a.cfg.DeleteAfterUpload {
		batch = a.tq.NextBatchID()
	}
	a.planUpload(paths, base, batch, a.cfg.DeleteAfterUpload)
}

// uploadAndDeleteAwait 确认框路径的复用：登记批次回调后逐个入队。

// downloadToPane 把云端路径下载到本地栏当前目录。
func (a *App) downloadToPane(remotePaths []string) {
	destBase := localPath(a.local.cwd)
	logf("[拖放] 下载 %d 项 → %s", len(remotePaths), destBase)
	// 磁盘空间预检：目标卷剩余空间必须容得下全部选中项（10% 余量）
	var total int64
	for _, remote := range remotePaths {
		for i := range a.cloud.entries {
			if a.cloud.entries[i].Path == remote {
				total += a.cloud.entries[i].Size
				break
			}
		}
	}
	if err := temp.EnsureFree(destBase, total); err != nil {
		logf("[下载] 空间预检失败 %s: %v（共 %d 项）", destBase, err, len(remotePaths))
		a.win.Update(func() { a.local.loadErr = "无法下载: " + err.Error() })
		return
	}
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
				// 遍历是网络操作，不放 win.Update 里同步跑（会阻塞主线程）；
				// 入队动作本身需要主线程，递归完成后统一投递
				ids := a.downloadTree(remote, filepath.Join(destBase, filepath.Base(remote)))
				a.win.Update(func() {
					if len(ids) > 0 {
						a.showTrans = true
					}
				})
			}(remote)
			continue
		}
		a.tq.EnqueueDownloadETag(remote, dest, info.Size, info.ETag)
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
	a.Safego("openRemoteFile", func() {
		start := time.Now()
		if filecache.Has(key, ext) {
			filecache.Touch(key, ext)
			logf("[打开] 云端 %s size=%d 缓存命中", e.Path, e.Size)
			a.openLocalPath(filecache.Path(key, ext))
			return
		}
		local, err := temp.Prepare(e.Size)
		if err != nil {
			logf("[打开] 云端 %s 失败: 临时空间 %v", e.Path, err)
			win.Update(func() { a.cloud.loadErr = "无法打开: " + err.Error() })
			return
		}
		t := a.tq.EnqueueDownloadETag(e.Path, local, e.Size, e.ETag)
		tk, ok := <-a.tq.Done(t.ID)
		if !ok || tk.State != transfer.StateDone {
			// 连 .part 一起清（临时副本不值得续传，残件占盘）
			os.Remove(local)
			os.Remove(local + ".part")
			logf("[打开] 云端 %s 失败: 下载未完成", e.Path)
			win.Update(func() { a.cloud.loadErr = "下载失败: " + e.Name })
			return
		}
		logf("[打开] 云端 %s size=%d 经下载 耗时=%s", e.Path, e.Size, time.Since(start).Round(time.Millisecond))
		// 入内容缓存（改名/复制），打开与预览共用；失败则直接开临时文件
		path, ferr := filecache.Finalize(key, ext, local)
		if ferr != nil {
			path = local
		}
		a.openLocalPath(path)
	})
}

// openLocalPath 用系统默认应用打开本地文件。
func (a *App) openLocalPath(path string) {
	logf("[打开] 本地 %s", path)
	mygo.Shell.OpenPath(path)
}

func (a *App) openLocalFile(vpath string) {
	a.openLocalPath(localPath(vpath))
}

// createDir 新建文件夹（newDirSide 指定目标栏：本地 os.MkdirAll，云端
// MkdirAll 并写穿缓存）。
func (a *App) createDir() {
	name := strings.TrimSpace(a.newDirName)
	side := a.newDirSide
	a.newDir = false
	if name == "" {
		return
	}
	name = vfs.SafeName(name)
	if side == "local" {
		dir := a.local.cwd
		target := filepath.Join(localPath(dir), name)
		a.Safego("createDirLocal", func() {
			err := os.MkdirAll(target, 0o755)
			a.win.Update(func() {
				if err == nil {
					logf("[新建文件夹] 本地 %s", target)
					a.refreshPane(a.local)
				} else {
					logf("[新建文件夹] 本地 %s 失败: %v", target, err)
					a.local.loadErr = "创建失败: " + err.Error()
				}
			})
		})
		return
	}
	dir := a.cloud.cwd
	target := name
	if dir != "." {
		target = dir + "/" + name
	}
	a.Safego("pickAndUpload", func() {
		err := a.fs.MkdirAll(context.Background(), target)
		a.win.Update(func() {
			if err == nil {
				logf("[新建文件夹] %s", target)
				// 写穿缓存
				_ = a.store.Put(context.Background(), vfs.Info{Path: target, Name: name, IsDir: true, ModTime: time.Now()})
				a.refreshPane(a.cloud)
			} else {
				logf("[新建文件夹] %s 失败: %v", target, err)
				a.cloud.loadErr = "创建失败: " + err.Error()
			}
		})
	})
}

// pickAndUpload 弹文件/文件夹选择框，加入上传队列。
// dir=true 上传文件夹；deleteAfter 时上传校验通过后删除本地副本（进废纸篓），
// 批量语义：文件夹内全部文件成功才删，任一失败本地全保留。
func (a *App) pickAndUpload(dir bool, deleteAfter bool) {
	win := a.win
	a.Safego("uploadDeleteConfirm", func() {
		paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
			Parent:    win,
			Title:     "选择要上传的文件",
			Directory: dir,
			Multiple:  !dir,
		})
		if err != nil || len(paths) == 0 {
			logf("[选择上传] 取消（模式 dir=%v）", dir)
			return
		}
		logf("[选择上传] 选中 %d 项 dir=%v 删本地=%v", len(paths), dir, deleteAfter)
		win.Update(func() {
			base := a.cloud.cwd
			if deleteAfter {
				// 确认框：说明删除语义
				a.confirmDeleteAfter = true
				a.pendingUploadPaths = paths
				a.showTrans = true
				return
			}
			a.planUpload(paths, base, 0, false)
		})
	})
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
	pending := append([]string{}, a.pendingUploadPaths...)
	logf("[上传并删本地] 确认 batch=%d %d 项 → %s", batch, len(pending), base)
	a.pendingUploadPaths = nil
	a.planUpload(pending, base, batch, true)
}

// uploadAndDeleteAwait 登记批次完成回调：失败提示并保留本地；成功则刷新
// 云端栏，并等本地副本（队列异步移入废纸篓）从磁盘消失后刷新本地栏——
// 否则刷新时文件还在，界面显示旧状态。确认对话框与行菜单两条路径共用。
func (a *App) uploadAndDeleteAwait(batch int, localPaths []string) {
	start := time.Now()
	a.tq.SetBatchCompletion(batch, func(failed int) {
		if failed > 0 {
			logf("[上传并删本地] batch=%d 有 %d 个失败，本地已全部保留 耗时=%s", batch, failed, time.Since(start).Round(time.Millisecond))
			a.win.Update(func() {
				a.cloud.loadErr = fmt.Sprintf("上传批次有 %d 个失败，本地文件已全部保留", failed)
			})
			return
		}
		logf("[上传并删本地] batch=%d 全部成功，等待本地副本入废纸篓 耗时=%s", batch, time.Since(start).Round(time.Millisecond))
		a.win.Update(func() { a.refreshPane(a.cloud) })
		win := a.win
		a.Safego("uploadPathBatchDir", func() {
			deadline := time.Now().Add(time.Minute)
			for time.Now().Before(deadline) {
				gone := true
				for _, p := range localPaths {
					if _, err := os.Stat(p); err == nil {
						gone = false
						break
					}
				}
				if gone {
					win.Update(func() { a.refreshPane(a.local) })
					return
				}
				time.Sleep(500 * time.Millisecond)
			}
			win.Update(func() { a.refreshPane(a.local) }) // 超时也刷新兜底
		})
	})
}

// 上传遍历要跳过的文件：macOS 元数据（.DS_Store、AppleDouble、Icon\r）
// 与临时文件——传到云端是垃圾且可能含隐私。
func isJunkUploadName(name string) bool {
	return name == ".DS_Store" || name == "Icon\r" ||
		strings.HasPrefix(name, "._") ||
		name == "Thumbs.db" || name == "desktop.ini"
}

// downloadTree 递归下载云端路径到 destDir（remote 的目录名不追加，
// 调用方决定目标布局；条目相对 remote 的路径作为 destDir 内的相对结构）。
// remote 是文件时直接按单文件入队（List 对文件路径返回空——PROPFIND
// 的响应只有自身、被目录语义剔除，此前单文件下载会无声无息不入队）。
// 返回入队的任务 ID（回迁删除前据此校验下载成败）。
func (a *App) downloadTree(remote, destDir string) []int {
	var ids []int
	items, err := a.fs.List(context.Background(), remote)
	if err != nil {
		// 不是目录（或暂时列不了）：Stat 是文件则单文件入队，否则报错
		if st, serr := a.fs.Stat(context.Background(), remote); serr == nil && st != nil && !st.IsDir {
			t := a.tq.EnqueueDownloadETag(st.Path, destDir, st.Size, st.ETag)
			return []int{t.ID}
		}
		logf("[下载树] %s 列目录失败: %v", remote, err)
		return nil
	}
	if len(items) == 0 {
		// List 成功但为空：文件路径（PROPFIND Depth:1 只返回自身被剔除）
		// 或真空目录——Stat 区分，文件入队，目录无事可做
		if st, serr := a.fs.Stat(context.Background(), remote); serr == nil && st != nil && !st.IsDir {
			t := a.tq.EnqueueDownloadETag(st.Path, destDir, st.Size, st.ETag)
			return []int{t.ID}
		}
		logf("[下载树] %s 是空目录，无内容可下载", remote)
		return nil
	}
	// 空间预检：按已列出的单层内容合计（递归子目录各自再查，目录越大越准）
	var total int64
	for _, it := range items {
		if !it.IsDir {
			total += it.Size
		}
	}
	if err := temp.EnsureFree(destDir, total); err != nil {
		logf("[下载树] %s 空间预检失败: %v", destDir, err)
		a.win.Update(func() { a.local.loadErr = "无法下载: " + err.Error() })
		return nil
	}
	// 目录结构由 downloadOnce 逐文件 MkdirAll(Dir(local)) 创建——这里
	// 不预建 destDir：单文件下载时 destDir 就是目标文件路径，预建会在
	// 文件路径上造出同名目录，文件只能落成 a(1).txt
	for _, it := range items {
		name := strings.TrimPrefix(strings.TrimPrefix(it.Path, remote), "/")
		if it.IsDir {
			ids = append(ids, a.downloadTree(it.Path, filepath.Join(destDir, name))...)
			continue
		}
		t := a.tq.EnqueueDownloadETag(it.Path, filepath.Join(destDir, name), it.Size, it.ETag)
		ids = append(ids, t.ID)
	}
	return ids
}

// startMigrateFromDialog 按确认框里的目标选择启动下载：默认左侧当前目录
// （回车/主按钮直达），勾了"其他位置"用草稿路径（手输）；"选择…"按钮
// 选完系统目录立即开始（pickDownloadDir），不经过此函数。
func (a *App) startMigrateFromDialog(delRemote bool) {
	if len(a.migratePaths) == 0 {
		return
	}
	if !a.migrateCustom {
		a.startMigrate(localPath(a.local.cwd), delRemote)
		return
	}
	dir := strings.TrimSpace(a.migrateCustomDir)
	if dir == "" {
		// 没填路径：退回系统选择框（老交互）
		a.startMigrate("", delRemote)
		return
	}
	if !filepath.IsAbs(dir) {
		a.win.Update(func() { a.local.loadErr = "下载位置必须是绝对路径（/ 开头）" })
		return
	}
	a.startMigrate(dir, delRemote)
}

// startMigrateCustom 手输路径回车直达（不经过"下载"主按钮）。
func (a *App) startMigrateCustom(delRemote bool) {
	if len(a.migratePaths) == 0 {
		return
	}
	dir := strings.TrimSpace(a.migrateCustomDir)
	if dir == "" || !filepath.IsAbs(dir) {
		return
	}
	a.confirmMigrate = false
	a.startMigrate(dir, delRemote)
}

// pickDownloadDir 系统目录选择框，选完立即开始下载（少一步确认）。
func (a *App) pickDownloadDir() {
	if len(a.migratePaths) == 0 {
		return
	}
	win := a.win
	a.Safego("pickDownloadDir", func() {
		dirs, err := mygo.Dialog.Open(mygo.OpenDialogOptions{Parent: win, Title: "选择下载位置", Directory: true})
		if err != nil || len(dirs) == 0 {
			logf("[下载] 取消选择位置")
			return
		}
		win.Update(func() {
			a.migrateCustomDir = dirs[0]
			a.confirmMigrate = false
			a.startMigrate(dirs[0], false)
		})
	})
}

// startMigrate 下载云端条目到 dest（多选时逐个入队），delRemote 时校验后
// 删云端副本。dest 为空时弹系统目录选择框（老交互，拖拽等入口仍可用）。
func (a *App) startMigrate(dest string, delRemote bool) {
	if len(a.migratePaths) == 0 {
		return
	}
	win := a.win
	remotes := a.migratePaths
	a.migratePaths = nil
	a.Safego("uploadAndDeleteAwait", func() {
		dests := []string{dest}
		if dest == "" {
			var err error
			dests, err = mygo.Dialog.Open(mygo.OpenDialogOptions{Parent: win, Title: "选择下载位置", Directory: true})
			if err != nil || len(dests) == 0 {
				logf("[下载] 取消选择位置（%d 项未下载）", len(remotes))
				return
			}
		}
		logf("[下载] 开始 %d 项 → %s 删云端=%v", len(remotes), dests[0], delRemote)
		// 删云端场景：先记下待删路径的云端 ETag 快照。下载期间条目被其他
		// 端修改的话，本地副本就是旧内容——删除前逐项比对 ETag，变了不删
		etagBefore := map[string]string{}
		if delRemote {
			for _, remote := range remotes {
				if st, err := a.fs.Stat(context.Background(), remote); err == nil && st != nil {
					etagBefore[remote] = st.ETag
				}
			}
		}
		// 遍历是网络操作（fs.List）。入队直接在此 goroutine 做（队列自带
		// 锁）；showTrans 经 win.Update 投递，回迁删除在全部入队后启动
		idsCh := make(chan []int, 1)
		a.Safego("downloadTree", func() {
			var ids []int
			for _, remote := range remotes {
				ids = append(ids, a.downloadTree(remote, filepath.Join(dests[0], filepath.Base(remote)))...)
			}
			a.win.Update(func() { a.showTrans = true })
			idsCh <- ids
		})
		ids := <-idsCh
		if delRemote {
			a.Safego("startMigrate", func() {
				deadline := time.Now().Add(2 * time.Hour)
				for time.Now().Before(deadline) {
					if a.tq.ActiveCount() != 0 {
						time.Sleep(time.Second)
						continue
					}
					// 数据安全：任何下载任务未成功（失败/取消/丢记录）就不删
					// 云端原文件——宁可少删，不可误删。特别地，"清除已完成"
					// 会把 Done 记录从队列删掉：StatesByID 少返回任何一个 id
					// 都说明校验不完整，必须保留云端副本。
					states := a.tq.StatesByID(ids)
					if len(states) != len(ids) {
						logf("[回迁] 记录不完整（%d/%d），云端副本保留", len(states), len(ids))
						win.Update(func() {
							a.cloud.loadErr = "下载记录已不完整（可能被清除），云端副本已保留，请手动核对"
						})
						return
					}
					var failed []string
					for _, tk := range states {
						if tk.State != transfer.StateDone {
							failed = append(failed, tk.Remote)
						}
					}
					if len(failed) > 0 {
						logf("[回迁] %d 个下载未成功，云端副本保留（不删除）", len(failed))
						win.Update(func() {
							a.cloud.loadErr = fmt.Sprintf("有 %d 个文件下载未成功，云端副本已保留", len(failed))
						})
						return
					}
					// 内容校验加强：逐项核对 (1) 本地文件存在且大小与任务
					// 声明一致（队列已校验字节数，这里对落地文件再确认）
					// (2) 云端 ETag 与下载前快照一致——下载期间被其他端
					// 修改说明本地是旧内容，绝不删除云端新内容
					var unsafe []string
					for _, tk := range states {
						fi, err := os.Stat(tk.Local)
						if err != nil || fi.Size() != tk.Size {
							unsafe = append(unsafe, tk.Remote+"（本地文件缺失或大小不符）")
							continue
						}
						if before, ok := etagBefore[tk.Remote]; ok && before != "" {
							st, serr := a.fs.Stat(context.Background(), tk.Remote)
							if serr != nil || st.ETag != before {
								unsafe = append(unsafe, tk.Remote+"（云端在下载期间被修改）")
							}
						}
					}
					if len(unsafe) > 0 {
						logf("[回迁] 内容校验未通过 %d 项，云端副本保留: %v", len(unsafe), unsafe)
						win.Update(func() {
							a.cloud.loadErr = fmt.Sprintf("有 %d 个文件校验未通过，云端副本已保留", len(unsafe))
						})
						return
					}
					for _, remote := range remotes {
						if derr := a.fs.Delete(context.Background(), remote); derr != nil {
							logf("[回迁] 删云端失败 %s: %v", remote, derr)
						}
						_ = a.store.Delete(context.Background(), remote)
					}
					logf("[回迁] 已删除 %d 个云端副本", len(remotes))
					win.Update(func() {
						a.refreshPane(a.cloud)
					})
					return
				}
				logf("[回迁] 等待下载完成超时（2 小时），云端副本保留")
			})
		}
	})
}
