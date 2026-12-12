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
	pending := append([]string{}, a.pendingUploadPaths...)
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
	a.tq.SetBatchCompletion(batch, func(failed int) {
		if failed > 0 {
			a.win.Update(func() {
				a.cloud.loadErr = fmt.Sprintf("上传批次有 %d 个失败，本地文件已全部保留", failed)
			})
			return
		}
		a.win.Update(func() { a.refreshPane(a.cloud) })
		win := a.win
		go func() {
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
		}()
	})
}

// uploadPath 上传单个文件或整个文件夹（递归）。
func (a *App) uploadPath(localPath, remoteBase string, deleteAfter bool) {
	a.uploadPathBatch(localPath, remoteBase, 0, deleteAfter)
}

func (a *App) uploadPathBatch(localPath, remoteBase string, batch int, deleteAfter bool) {
	del := deleteAfter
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
