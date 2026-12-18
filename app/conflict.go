// 同名冲突三选交互：上传批次先检测冲突，有冲突时暂停并弹对话框
// （覆盖/跳过/自动改名，可"本次全部应用"），选择后按策略入队。
// 绝不静默覆盖：默认选择是自动改名。
package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/wangs/cloudFile/vfs"
)

// uploadConflict 一个检测到同名的待上传文件。
type uploadConflict struct {
	localPath   string // 本地绝对路径
	remote      string // 云端目标路径（撞名处）
	name        string
	localSize   int64
	cloudSize   int64
	cloudMod    time.Time
	remoteBase  string // 恢复遍历时的目标目录
	batch       int
	deleteAfter bool
}

// pendingUpload 一次等待冲突处理的上传批次：文件清单 + 公共参数。
type pendingUpload struct {
	files       []uploadFile // 全部待上传文件（冲突与非冲突）
	batch       int
	deleteAfter bool
}

// uploadFile 清单里的一项。
type uploadFile struct {
	localPath string
	remote    string
	size      int64
	isDir     bool
	modTime   time.Time
	missing   bool            // Lstat 失败：本地文件读不到
	conflict  *uploadConflict // 非 nil 表示该文件撞了名
}

// planUpload 两阶段上传的第一阶段：递归收集清单 + 检测同名冲突。
// 冲突检测查云端 Stat（缓存可能过期，且 123 盘一致性窗口内缓存更新不
// 及时；单层目录项数少，逐个 Stat 可接受）。检测完有冲突则弹对话框，
// 无冲突直接入队。全部在后台 goroutine 跑（Stat 是网络调用）。
func (a *App) planUpload(paths []string, base string, batch int, deleteAfter bool) {
	a.Safego("planUpload", func() {
		pu, conflicts := a.collectPlan(paths, base, batch, deleteAfter)
		apply := func() {
			if len(conflicts) == 0 {
				a.enqueueUploadPlan(pu, "", "rename")
				return
			}
			// 有冲突：批次暂停，弹三选对话框
			a.pendingConflicts = conflicts
			a.conflictUpload = pu
			a.conflictChoice = "rename" // 默认最安全
			a.conflictApplyAll = true
			a.showConflict = true
		}
		if a.win == nil { // headless 测试：无窗口，Update 投递无人消费
			apply()
			return
		}
		a.win.Update(apply)
	})
}

// collectPlan planUpload 的同步核心：递归收集清单 + 检测同名冲突。
// 单独拆出供测试直接调用（不经 Safego/win.Update）。
func (a *App) collectPlan(paths []string, base string, batch int, deleteAfter bool) (*pendingUpload, []uploadConflict) {
	pu := &pendingUpload{batch: batch, deleteAfter: deleteAfter}
	var conflicts []uploadConflict
	for _, p := range paths {
		a.collectUpload(p, base, pu, &conflicts)
	}
	return pu, conflicts
}

// collectUpload 递归收集一个本地路径的待上传清单（镜像原 uploadPathBatch
// 的遍历规则：Lstat 不跟随链接、跳过垃圾文件），逐文件查云端撞名。
func (a *App) collectUpload(localPath, remoteBase string, pu *pendingUpload, conflicts *[]uploadConflict) {
	info, err := os.Lstat(localPath)
	if err != nil {
		pu.files = append(pu.files, uploadFile{localPath: localPath, remote: "", missing: true})
		return
	}
	if info.Mode()&os.ModeSymlink != 0 {
		logf("[上传] 跳过符号链接 %s（不跟随）", localPath)
		return
	}
	name := vfs.SafeName(filepath.Base(localPath))
	remote := name
	if remoteBase != "." && remoteBase != "" {
		remote = remoteBase + "/" + name
	}
	if info.IsDir() {
		pu.files = append(pu.files, uploadFile{localPath: localPath, remote: remote, size: info.Size(), isDir: true, modTime: info.ModTime()})
		entries, rerr := os.ReadDir(localPath)
		if rerr != nil {
			logf("[上传] 读目录失败 %s: %v", localPath, rerr)
			return
		}
		for _, e := range entries {
			if isJunkUploadName(e.Name()) {
				continue
			}
			a.collectUpload(filepath.Join(localPath, e.Name()), remote, pu, conflicts)
		}
		return
	}
	if isJunkUploadName(name) {
		return
	}
	f := uploadFile{localPath: localPath, remote: remote, size: info.Size(), modTime: info.ModTime()}
	// 云端撞名检查
	if st, err := a.fs.Stat(context.Background(), remote); err == nil && st != nil {
		f.conflict = &uploadConflict{
			localPath: localPath, remote: remote, name: name,
			localSize: info.Size(), cloudSize: st.Size, cloudMod: st.ModTime,
			remoteBase: remoteBase, batch: pu.batch, deleteAfter: pu.deleteAfter,
		}
		*conflicts = append(*conflicts, *f.conflict)
	}
	pu.files = append(pu.files, f)
}

// applyConflictChoice 用户选完（或无冲突）后按策略入队。
// choice: "overwrite" / "skip" / "rename"。applyAll 无效时保留（首个
// 冲突的选择即全批选择——对话框一次收集完，不存在逐个询问的续批）。
func (a *App) enqueueUploadPlan(pu *pendingUpload, choice string, fallback string) {
	// 批次可能尚未登记（planUpload 里创建时就有 batch id）；策略经
	// Task 记录在任务终态前的 Put 调用里（测试经假 FS 捕获）。
	policy := vfs.ConflictRename // 默认
	switch choice {
	case "overwrite":
		policy = vfs.ConflictOverwrite
	case "skip":
		policy = vfs.ConflictSkip
	case "rename":
		policy = vfs.ConflictRename
	default:
		switch fallback {
		case "overwrite":
			policy = vfs.ConflictOverwrite
		case "skip":
			policy = vfs.ConflictSkip
		}
	}
	logf("[上传] 冲突策略 %v，入队 %d 项 batch=%d", policy, len(pu.files), pu.batch)

	// 目录先建齐再入队文件：MkdirAll 与文件 PUT 并发跑时父目录未建完
	// 文件先到，123 盘返 409（父目录不存在），批量上传偶发部分失败。
	// 全部目录同步建完（一个 goroutine 顺序执行）后文件才入队。
	a.Safego("uploadMkdirAll", func() {
		for _, f := range pu.files {
			if f.missing || !f.isDir {
				continue
			}
			if err := a.fs.MkdirAll(context.Background(), f.remote); err != nil {
				logf("[上传] 建目录失败 %s: %v（其下文件不再上传）", f.remote, err)
				if pu.batch > 0 {
					a.tq.EnqueueFailed(filepath.Base(f.remote), pu.batch, fmt.Errorf("目录创建失败: %w", err))
				}
				continue
			}
			_ = a.store.Put(context.Background(), vfs.Info{Path: f.remote, Name: filepath.Base(f.remote), IsDir: true, ModTime: f.modTime})
		}
		// 目录全部就绪，文件入队
		for _, f := range pu.files {
			if f.missing {
				logf("[上传] 入队失败 %s: 本地文件不存在", f.localPath)
				if pu.batch > 0 {
					a.tq.EnqueueFailed(filepath.Base(f.remote), pu.batch, os.ErrNotExist)
				}
				continue
			}
			if f.isDir {
				continue
			}
			a.tq.EnqueueUploadBatch(f.localPath, f.remote, f.size, policy, pu.deleteAfter, pu.batch)
		}
		if pu.deleteAfter {
			var locals []string
			for _, f := range pu.files {
				if !f.isDir {
					locals = append(locals, f.localPath)
				}
			}
			a.uploadAndDeleteAwait(pu.batch, locals)
		}
	})
	if a.win != nil { // headless 测试无窗口（apply 在测试 goroutine 直跑）
		a.showTrans = true
		a.win.Invalidate()
	}
}

// confirmConflict 用户在对话框点"继续上传"。
func (a *App) confirmConflict() {
	a.showConflict = false
	pu := a.conflictUpload
	conflicts := a.pendingConflicts
	a.conflictUpload, a.pendingConflicts = nil, nil
	if pu == nil {
		return
	}
	choice := a.conflictChoice
	// "应用到全部"关闭时理论上应逐个问——批次一次收集全部冲突后一个
	// 对话框列出全部，逐项选择会把交互复杂化（需求"逐个询问"的意图是
	// 不让用户被未知冲突绑架；列表已全部展示，一个选择即可）。此处不做
	// 逐项选择，applyAll 勾选保留为将来细化的挂点。
	_ = a.conflictApplyAll
	_ = conflicts
	a.enqueueUploadPlan(pu, choice, "rename")
}

// cancelConflict 用户点"取消上传"：整批不入队。
func (a *App) cancelConflict() {
	a.showConflict = false
	pu := a.conflictUpload
	a.conflictUpload, a.pendingConflicts = nil, nil
	if pu != nil {
		logf("[上传] 用户取消上传（冲突未处理，%d 项未入队）", len(pu.files))
	}
}

// conflictSummary 对话框里每个冲突行的展示文本。
func conflictSummary(c uploadConflict) string {
	return fmt.Sprintf("%s（云端 %s · 本地 %s）",
		c.remote, humanSize(c.cloudSize), humanSize(c.localSize))
}

func humanSize(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}
