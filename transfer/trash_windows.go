//go:build windows

package transfer

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"unsafe"
)

// trash 把文件移入回收站（FOF_ALLOWUNDO 即回收站语义而非永久删除，符合
// 项目约定"删除本地副本必须走废纸篓"）。
func trash(path string) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	if _, err := os.Stat(abs); err != nil {
		return err
	}
	// pFrom 双 NUL 结尾。syscall.UTF16FromString 自带一个终止 NUL 且拒绝
	// 含 NUL 的输入（EINVAL），所以先转换再手动追加第二个 NUL。
	pFrom, err := syscall.UTF16FromString(abs)
	if err != nil {
		return err
	}
	pFrom = append(pFrom, 0)

	const (
		foDelete     = 3
		fofAllowUndo = 0x40
		fofNoConfirm = 0x10
		fofSilent    = 0x4
		fofNoErrorUI = 0x400
	)

	// SHFILEOPSTRUCTW，按 MS 文档布局（指针对齐）：
	//   hwnd         uintptr
	//   wFunc        uint32 (+4 padding)
	//   pFrom        *uint16
	//   pTo          *uint16
	//   fFlags       uint16 (+6 padding)
	//   fAnyOperationsAborted int32 (+4 padding)
	//   hNameMappings         uintptr
	//   lpszProgressTitle     uintptr
	type shFileOpStructW struct {
		hwnd                  uintptr
		wFunc                 uint32
		_                     uint32
		pFrom                 *uint16
		pTo                   *uint16
		fFlags                uint16
		_                     [3]uint16
		fAnyOperationsAborted int32
		_                     int32
		hNameMappings         uintptr
		lpszProgressTitle     uintptr
	}
	op := shFileOpStructW{
		wFunc:  foDelete,
		pFrom:  &pFrom[0],
		pTo:    nil,
		fFlags: fofAllowUndo | fofNoConfirm | fofSilent | fofNoErrorUI,
	}
	shell32 := syscall.NewLazyDLL("shell32.dll")
	ret, _, _ := shell32.NewProc("SHFileOperationW").Call(uintptr(unsafe.Pointer(&op)))
	if ret != 0 {
		return fmt.Errorf("SHFileOperationW 失败: code=%d", ret)
	}
	if op.fAnyOperationsAborted != 0 {
		return fmt.Errorf("回收站操作被用户取消")
	}
	return nil
}
