// Package app 的 goroutine 兜底：后台任务 panic 记日志而不是崩整个进程。
package app

import (
	"fmt"
	"os"
	"runtime/debug"
)

// Safego 跑 fn，panic 时记录堆栈到日志（stderr+面板+文件）并继续运行
// ——UI 应用里一个后台任务的 nil 解引用不该带走整个进程。主线程构建
// （view 回调）不经此包装：构建 panic 由框架处理。
func (a *App) Safego(name string, fn func()) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				logf("[崩溃] %s goroutine panic: %v\n%s", name, r, debug.Stack())
				fmt.Fprintf(os.Stderr, "[cloudFile] panic in %s: %v\n%s\n", name, r, debug.Stack())
			}
		}()
		fn()
	}()
}
