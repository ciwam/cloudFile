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

func (a *App) mcpListDir(path string) (any, error) {
	ctx := context.Background()
	entries, ok, err := a.store.List(ctx, path)
	if err != nil {
		return nil, err
	}
	if !ok { // 缓存未命中，回源云端
		entries, err = a.fs.List(ctx, path)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			_ = a.store.Put(ctx, e)
		}
	}
	return entries, nil
}

func (a *App) mcpGetInfo(path string) (any, error) {
	return a.fs.Stat(context.Background(), path)
}

func (a *App) mcpUpload(remotePath, localPath string) (any, error) {
	f, err := os.Open(localPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	info, err := a.fs.Put(context.Background(), remotePath, f, st.Size(), vfs.ConflictOverwrite)
	if err != nil {
		return nil, err
	}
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
		return nil, err
	}
	if st.IsDir {
		return nil, fmt.Errorf("%s 是目录，仅支持下载文件", remotePath)
	}
	// 复用传输队列：走 CDN 截断重试 + 完成回调（自动同步本地栏）
	done := make(chan error, 1)
	a.win.Update(func() {
		a.showTrans = true // MCP 触发的传输也展示进度面板
		tk := a.tq.EnqueueDownload(remotePath, destPath, st.Size)
		go func() {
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
		}()
	})
	if err := <-done; err != nil {
		return nil, err
	}
	return map[string]any{"local_path": destPath, "size": st.Size}, nil
}

func (a *App) mcpDelete(path string) (any, error) {
	if err := a.fs.Delete(context.Background(), path); err != nil {
		return nil, err
	}
	_ = a.store.Delete(context.Background(), path)
	a.win.Update(func() { a.refreshPane(a.cloud) })
	return map[string]any{"deleted": path}, nil
}

func (a *App) mcpMkdir(path string) (any, error) {
	if err := a.fs.MkdirAll(context.Background(), path); err != nil {
		return nil, err
	}
	_ = a.store.Put(context.Background(), vfs.Info{Path: path, Name: filepath.Base(path), IsDir: true, ModTime: time.Now()})
	a.win.Update(func() { a.refreshPane(a.cloud) })
	return map[string]any{"created": path}, nil
}

func (a *App) mcpSearch(query string) (any, error) {
	return a.store.Search(context.Background(), query)
}

// saveMCPSettings 应用设置对话框的全部设置：MCP 即时开关/换端口生效，
// 本地启动目录即时切换本地栏，并持久化配置。
