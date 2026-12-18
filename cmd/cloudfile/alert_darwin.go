//go:build darwin

package main

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// alertFatal 主窗口未起时的致命错误提示（osascript，图形界面兜底——
// 打包版用户看不到 stderr）。
func alertFatal(title, msg string) {
	fmt.Fprintf(os.Stderr, "%s: %s\n", title, msg)
	script := fmt.Sprintf(`display dialog %q with title %q buttons {"好"} default button "好" with icon stop`, msg, title)
	_ = exec.Command("osascript", "-e", script).Run()
}

// alertChoice 两按钮选择弹窗，返回被点的按钮文本。
func alertChoice(title, msg, cancel, ok string) string {
	script := fmt.Sprintf(`display dialog %q with title %q buttons {%q, %q} default button %q with icon caution`,
		msg, title, cancel, ok, ok)
	out, err := exec.Command("osascript", "-e", script).Output()
	if err != nil {
		return cancel // 无图形环境视为放弃
	}
	if strings.Contains(string(out), ok) {
		return ok
	}
	return cancel
}
