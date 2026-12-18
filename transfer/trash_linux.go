//go:build linux

package transfer

import (
	"errors"
	"os/exec"
)

// trash 把文件移入废纸篓。Linux 无统一废纸篓，优先 gio trash（GNOME，
// freedesktop 规范）；gio 不可用时报错——项目约定删除必须走废纸篓，
// 不做永久删除的回退。
func trash(path string) error {
	if p, err := exec.LookPath("gio"); err == nil {
		if err := exec.Command(p, "trash", "--", path).Run(); err == nil {
			return nil
		} else {
			return err
		}
	}
	return errors.New("未找到 gio 命令，无法移入废纸篓（Linux 需安装 GVfs）")
}
