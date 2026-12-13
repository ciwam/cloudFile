// MCP 工具实现（复用 vfs + cache，供 AI 代理调用）。
package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/wangs/cloudFile/transfer"
	"github.com/wangs/cloudFile/vfs"
)

// ---------- MCP 工具实现（复用 vfs + cache，供 AI 代理调用） ----------
//
// [mcp] 前缀日志与 UI 操作区分：这些是外部 AI 触发的数据操作，留痕
// 以便分析使用情况与排查外部改动。

func (a *App) mcpListDir(path string) (any, error) {
	ctx := context.Background()
	start := time.Now()
	entries, ok, err := a.store.List(ctx, path)
	if err != nil {
		logf("[mcp] list_dir %s 失败: %v", path, err)
		return nil, err
	}
	source := "缓存"
	if !ok { // 缓存未命中，回源云端
		source = "云端"
		entries, err = a.fs.List(ctx, path)
		if err != nil {
			logf("[mcp] list_dir %s 失败: %v", path, err)
			return nil, err
		}
		for _, e := range entries {
			_ = a.store.Put(ctx, e)
		}
	}
	logf("[mcp] list_dir %s %d 项 来源=%s 耗时=%s", path, len(entries), source, time.Since(start).Round(time.Millisecond))
	return entries, nil
}

func (a *App) mcpGetInfo(path string) (any, error) {
	info, err := a.fs.Stat(context.Background(), path)
	if err != nil {
		logf("[mcp] get_file_info %s 失败: %v", path, err)
		return nil, err
	}
	logf("[mcp] get_file_info %s", path)
	return info, nil
}

func (a *App) mcpUpload(remotePath, localPath string) (any, error) {
	f, err := os.Open(localPath)
	if err != nil {
		logf("[mcp] upload %s ← %s 失败: %v", remotePath, localPath, err)
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	info, err := a.fs.Put(context.Background(), remotePath, f, st.Size(), vfs.ConflictOverwrite)
	if err != nil {
		logf("[mcp] upload %s ← %s 失败: %v", remotePath, localPath, err)
		return nil, err
	}
	logf("[mcp] upload %s ← %s size=%d", remotePath, localPath, st.Size())
	name := filepath.Base(remotePath)
	if info == nil {
		info = &vfs.Info{Path: remotePath, Name: name, Size: st.Size(), ModTime: time.Now()}
	}
	_ = a.store.Put(context.Background(), *info)
	a.win.Update(func() {
		a.showTrans = true // MCP 触发的传输也展示进度面板
		a.refreshPane(a.cloud)
	})
	return info, nil
}

func (a *App) mcpDownload(remotePath, destPath string) (any, error) {
	st, err := a.fs.Stat(context.Background(), remotePath)
	if err != nil {
		logf("[mcp] download %s → %s 失败: %v", remotePath, destPath, err)
		return nil, err
	}
	if st.IsDir {
		logf("[mcp] download %s 失败: 是目录", remotePath)
		return nil, fmt.Errorf("%s 是目录，仅支持下载文件", remotePath)
	}
	// 复用传输队列：走 CDN 截断重试 + 完成回调（自动同步本地栏）
	done := make(chan error, 1)
	start := time.Now()
	a.win.Update(func() {
		a.showTrans = true // MCP 触发的传输也展示进度面板
		tk := a.tq.EnqueueDownload(remotePath, destPath, st.Size)
		a.Safego("mcpHandler", func() {
			for range 600 { // 最多等 5 分钟
				time.Sleep(500 * time.Millisecond)
				for _, t := range a.tq.Tasks() {
					if t.ID == tk.ID {
						switch t.State {
						case transfer.StateDone:
							done <- nil
							return
						case transfer.StateFailed, transfer.StateCanceled:
							if t.Err != "" {
								done <- fmt.Errorf("%s", t.Err)
							} else {
								done <- fmt.Errorf("下载失败")
							}
							return
						}
					}
				}
			}
			done <- fmt.Errorf("下载超时")
		})
	})
	if err := <-done; err != nil {
		logf("[mcp] download %s → %s 失败: %v", remotePath, destPath, err)
		return nil, err
	}
	logf("[mcp] download %s → %s size=%d 耗时=%s", remotePath, destPath, st.Size, time.Since(start).Round(time.Millisecond))
	return map[string]any{"local_path": destPath, "size": st.Size}, nil
}

func (a *App) mcpDelete(path string) (any, error) {
	if err := a.fs.Delete(context.Background(), path); err != nil {
		logf("[mcp] delete %s 失败: %v", path, err)
		return nil, err
	}
	logf("[mcp] delete %s", path)
	_ = a.store.Delete(context.Background(), path)
	a.win.Update(func() { a.refreshPane(a.cloud) })
	return map[string]any{"deleted": path}, nil
}

func (a *App) mcpMkdir(path string) (any, error) {
	if err := a.fs.MkdirAll(context.Background(), path); err != nil {
		logf("[mcp] make_dir %s 失败: %v", path, err)
		return nil, err
	}
	logf("[mcp] make_dir %s", path)
	_ = a.store.Put(context.Background(), vfs.Info{Path: path, Name: filepath.Base(path), IsDir: true, ModTime: time.Now()})
	a.win.Update(func() { a.refreshPane(a.cloud) })
	return map[string]any{"created": path}, nil
}

func (a *App) mcpSearch(query string) (any, error) {
	hits, err := a.store.Search(context.Background(), query)
	if err != nil {
		logf("[mcp] search %q 失败: %v", query, err)
		return nil, err
	}
	logf("[mcp] search %q 命中 %d 项", query, len(hits))
	return hits, nil
}

// saveMCPSettings 应用设置对话框的全部设置：MCP 即时开关/换端口生效，
// 本地启动目录即时切换本地栏，并持久化配置。
