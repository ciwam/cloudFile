// Package temp 管理云端文件打开时的临时下载目录：空间预检、权限收紧、
// 定期清理（退出清空 + 超 N 天自动清理 + 崩溃残留下次启动清理）。
package temp

import (
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// Dir 临时下载目录（应用专属缓存目录，非 /tmp）。
func Dir() string {
	base, err := os.UserCacheDir()
	if err != nil {
		base = os.TempDir()
	}
	p := filepath.Join(base, "cloudFile", "open")
	_ = os.MkdirAll(p, 0o700)
	return p
}

// Prepare 为要下载的 size 字节文件准备目标路径：检查所在卷剩余空间，
// 不足时返回错误（用户磁盘本来就紧张，不能写满）。
func Prepare(size int64) (string, error) {
	dir := Dir()
	// 剩余空间检查：需要 size + 10% 余量
	free, err := freeBytes(dir)
	if err == nil && free < size+size/10 {
		return "", fmt.Errorf("磁盘剩余空间不足: 需要 %d MB, 仅剩 %d MB", size>>20, free>>20)
	}
	name := fmt.Sprintf("open-%d%s", time.Now().UnixNano(), filepath.Ext(tempNameHint()))
	p := filepath.Join(dir, name)
	f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) // 仅当前用户可读
	if err != nil {
		return "", err
	}
	f.Close()
	return p, nil
}

// EnsureFree 检查 dir 所在卷的剩余空间是否够写 size 字节（含 10% 余量）。
// dir 不存在时向上找最近的已存在祖先目录来查卷（不创建 dir——调用方
// 可能传的是"将要成为文件"的路径，在这里建目录会顶掉目标文件名）。
// 查不到剩余空间（卷类型不支持）时放行——预检失败不拦正常传输。
func EnsureFree(dir string, size int64) error {
	if size <= 0 {
		return nil
	}
	probe := dir
	for {
		if _, err := os.Stat(probe); err == nil {
			break
		}
		parent := filepath.Dir(probe)
		if parent == probe {
			break // 到根了，用根查
		}
		probe = parent
	}
	free, err := freeBytes(probe)
	if err != nil {
		return nil
	}
	if free < size+size/10 {
		return fmt.Errorf("磁盘剩余空间不足: 需要 %d MB, 仅剩 %d MB", size>>20, free>>20)
	}
	return nil
}

func tempNameHint() string { return ".bin" }

// Cleanup 清理临时目录：删除超过 days 天的文件。
func Cleanup(days int) {
	entries, err := os.ReadDir(Dir())
	if err != nil {
		return
	}
	cutoff := time.Now().AddDate(0, 0, -days)
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			continue
		}
		if info.ModTime().Before(cutoff) {
			_ = os.RemoveAll(filepath.Join(Dir(), e.Name()))
		}
	}
}

// CleanupAll 清空临时目录（退出时调用）。
func CleanupAll() {
	_ = os.RemoveAll(Dir())
}
