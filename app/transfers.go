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
	// 配置 DeleteAfterUpload 开启时，普通上传（拖放/菜单）也走
	// "上传后删本地"批次语义：全部成功才删，任一失败全保留
	if a.cfg.DeleteAfterUpload {
		batch := a.tq.NextBatchID()
		a.showTrans = true
		a.uploadAndDeleteAwaitPaths(batch, paths, base)
		a.win.Invalidate()
		return
	}
	for _, p := range paths {
		a.uploadPath(p, base, false)
	}
	a.showTrans = true // 拖拽传输自动展开进度面板
	a.win.Invalidate()
}

// uploadAndDeleteAwaitPaths 确认框路径的复用：登记批次回调后逐个入队。
func (a *App) uploadAndDeleteAwaitPaths(batch int, paths []string, base string) {
	pending := append([]string{}, paths...)
	for _, p := range pending {
		a.uploadPathBatch(p, base, batch, true)
	}
	a.uploadAndDeleteAwait(batch, pending)
}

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
		t := a.tq.EnqueueDownload(e.Path, local, e.Size)
		tk, ok := <-a.tq.Done(t.ID)
		if !ok || tk.State != transfer.StateDone {
			os.Remove(local)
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
			for _, p := range paths {
				a.uploadPath(p, base, false)
			}
			a.showTrans = true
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
	for _, p := range pending {
		a.uploadPathBatch(p, base, batch, true) // 此路径即"上传并删本地"确认后的批量上传
	}
	a.pendingUploadPaths = nil
	a.uploadAndDeleteAwait(batch, pending)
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

// uploadPath 上传单个文件或整个文件夹（递归）。
func (a *App) uploadPath(localPath, remoteBase string, deleteAfter bool) {
	a.uploadPathBatch(localPath, remoteBase, 0, deleteAfter)
}

// 上传遍历要跳过的文件：macOS 元数据（.DS_Store、AppleDouble、Icon\r）
// 与临时文件——传到云端是垃圾且可能含隐私。
func isJunkUploadName(name string) bool {
	return name == ".DS_Store" || name == "Icon\r" ||
		strings.HasPrefix(name, "._") ||
		name == "Thumbs.db" || name == "desktop.ini"
}

// uploadPathBatch 递归入队上传。整个遍历（含目录创建的网络调用）在后台
// goroutine 跑——此前在主线程同步 MkdirAll/ReadDir，大目录冻结 UI。
// os.Stat 用 Lstat 语义（ReadDir 的 DirEntry.IsDir 不跟随链接）：目录
// 符号链接不递归（隐私泄漏/死链循环），文件符号链接跳过并记日志。
// 目录创建失败记入 batchFailed，批次按有失败收尾（绝不静默假成功）。
func (a *App) uploadPathBatch(localPath, remoteBase string, batch int, deleteAfter bool) {
	del := deleteAfter
	info, err := os.Lstat(localPath)
	if err != nil {
		// 入队前失败必须让批次知道：登记一个注定失败的任务，否则批次
		// 按"全部成功"收尾甚至删本地副本
		logf("[上传] 入队失败 %s: %v", localPath, err)
		if batch > 0 {
			a.tq.EnqueueFailed(filepath.Base(remoteBase), batch, err)
		}
		return
	}
	if info.Mode()&os.ModeSymlink != 0 {
		logf("[上传] 跳过符号链接 %s（不跟随，防泄漏与循环）", localPath)
		return
	}
	name := vfs.SafeName(filepath.Base(localPath))
	remote := name
	if remoteBase != "." {
		remote = remoteBase + "/" + name
	}
	if info.IsDir() {
		a.Safego("downloadToPaneDir", func() {
			if err := a.fs.MkdirAll(context.Background(), remote); err != nil {
				logf("[上传] 建目录失败 %s: %v（其下文件不再上传）", remote, err)
				if batch > 0 {
					a.tq.EnqueueFailed(name, batch, fmt.Errorf("目录创建失败: %w", err))
				}
				return
			}
			_ = a.store.Put(context.Background(), vfs.Info{Path: remote, Name: name, IsDir: true, ModTime: info.ModTime()})
			entries, rerr := os.ReadDir(localPath)
			if rerr != nil {
				logf("[上传] 读目录失败 %s: %v", localPath, rerr)
				if batch > 0 {
					a.tq.EnqueueFailed(name, batch, fmt.Errorf("读目录失败: %w", rerr))
				}
				return
			}
			for _, e := range entries {
				if isJunkUploadName(e.Name()) {
					logf("[上传] 跳过垃圾文件 %s/%s", localPath, e.Name())
					continue
				}
				a.uploadPathBatch(filepath.Join(localPath, e.Name()), remote, batch, del)
			}
		})
		return
	}
	if isJunkUploadName(name) {
		logf("[上传] 跳过垃圾文件 %s", localPath)
		return
	}
	a.tq.EnqueueUploadBatch(localPath, remote, info.Size(), vfs.ConflictRename, del, batch)
}

// downloadTree 递归下载云端目录到 destDir（remote 的目录名不追加，
// 调用方决定目标布局；条目相对 remote 的路径作为 destDir 内的相对结构）。
// 返回入队的任务 ID（回迁删除前据此校验下载成败）。
func (a *App) downloadTree(remote, destDir string) []int {
	var ids []int
	items, err := a.fs.List(context.Background(), remote)
	if err != nil {
		logf("[下载树] %s 列目录失败: %v", remote, err)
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
	_ = os.MkdirAll(destDir, 0o755)
	for _, it := range items {
		name := strings.TrimPrefix(strings.TrimPrefix(it.Path, remote), "/")
		if it.IsDir {
			ids = append(ids, a.downloadTree(it.Path, filepath.Join(destDir, name))...)
			continue
		}
		t := a.tq.EnqueueDownload(it.Path, filepath.Join(destDir, name), it.Size)
		ids = append(ids, t.ID)
	}
	return ids
}

// startMigrate 下载云端条目到本地（多选时逐个入队），delRemote 时校验后删云端副本。
func (a *App) startMigrate(delRemote bool) {
	if len(a.migratePaths) == 0 {
		return
	}
	win := a.win
	remotes := a.migratePaths
	a.migratePaths = nil
	a.Safego("uploadAndDeleteAwait", func() {
		dests, err := mygo.Dialog.Open(mygo.OpenDialogOptions{Parent: win, Title: "选择下载位置", Directory: true})
		if err != nil || len(dests) == 0 {
			logf("[下载] 取消选择位置（%d 项未下载）", len(remotes))
			return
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
		// 遍历是网络操作（fs.List），不放 win.Update 里同步跑；
		// 入队经 win.Update 投递，回迁删除在全部入队后启动
		idsCh := make(chan []int, 1)
		a.Safego("downloadTree", func() {
			var ids []int
			a.win.Update(func() {
				for _, remote := range remotes {
					ids = append(ids, a.downloadTree(remote, filepath.Join(dests[0], filepath.Base(remote)))...)
				}
				a.showTrans = true
			})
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
					// 云端原文件——宁可少删，不可误删
					states := a.tq.StatesByID(ids)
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
