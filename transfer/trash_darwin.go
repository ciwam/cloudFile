//go:build darwin

package transfer

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// trashDarwin 把文件移入用户废纸篓。优先直接 rename（快、无 Finder 依赖），
// 跨卷或同名冲突时回退 osascript 让 Finder 处理。
func trash(path string) error {
	if err := renameToTrash(path); err == nil {
		return nil
	}
	return trashFinder(path)
}

// renameToTrash 同卷移动到 ~/.Trash。用户主目录与文件通常同卷；
// /var/folders 与 ~ 同在系统卷。
func renameToTrash(path string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	trash := filepath.Join(home, ".Trash")
	if err := os.MkdirAll(trash, 0o700); err != nil {
		return err
	}
	name := filepath.Base(path)
	dst := filepath.Join(trash, name)
	if _, err := os.Stat(dst); err == nil {
		// 同名：加时间戳
		dst = filepath.Join(trash, fmt.Sprintf("%s (%d)%s", strings.TrimSuffix(name, filepath.Ext(name)), time.Now().UnixNano(), filepath.Ext(name)))
	}
	if err := os.Rename(path, dst); err != nil {
		return err
	}
	return nil
}

// trashFinder 用 Finder 删除（跨卷、或挂载点的正确回收）。osascript 返回成功
// 只代表 AppleEvent 已提交，Finder 实际移动是异步的。
func trashFinder(path string) error {
	script := `tell application "Finder" to delete POSIX file ` + quote(path)
	return exec.Command("osascript", "-e", script).Run()
}

func quote(s string) string {
	out := `"`
	for _, r := range s {
		switch r {
		case '"', '\\':
			out += `\` + string(r)
		default:
			out += string(r)
		}
	}
	return out + `"`
}
