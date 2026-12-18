//go:build windows

package main

import (
	"fmt"
	"os"
	"syscall"
	"unsafe"
)

// alertFatal 主窗口未起时的致命错误提示（Windows: MessageBoxW）。
func alertFatal(title, msg string) {
	fmt.Fprintf(os.Stderr, "%s: %s\n", title, msg)
	user32 := syscall.NewLazyDLL("user32.dll")
	mb := user32.NewProc("MessageBoxW")
	titlePtr, _ := syscall.UTF16FromString(title)
	msgPtr, _ := syscall.UTF16FromString(msg)
	// MB_OK = 0, MB_ICONERROR = 0x10, MB_SETFOREGROUND = 0x10000
	mb.Call(0, uintptr(unsafe.Pointer(&msgPtr[0])), uintptr(unsafe.Pointer(&titlePtr[0])), 0x10|0x10000)
}

// alertChoice 两按钮选择弹窗（MB_YESNO），返回被点的按钮文本。
func alertChoice(title, msg, cancel, ok string) string {
	user32 := syscall.NewLazyDLL("user32.dll")
	mb := user32.NewProc("MessageBoxW")
	titlePtr, _ := syscall.UTF16FromString(title)
	msgPtr, _ := syscall.UTF16FromString(msg)
	// MB_YESNO=4, MB_ICONWARNING=0x30, MB_SETFOREGROUND=0x10000；IDYES=6
	ret, _, _ := mb.Call(0, uintptr(unsafe.Pointer(&msgPtr[0])), uintptr(unsafe.Pointer(&titlePtr[0])), 4|0x30|0x10000)
	if ret == 6 {
		return ok
	}
	return cancel
}
