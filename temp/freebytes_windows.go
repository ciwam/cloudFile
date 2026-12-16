//go:build windows

package temp

import (
	"golang.org/x/sys/windows"
)

// freeBytes 用 GetDiskFreeSpaceEx 查目录所在卷的剩余空间（可用空间，
// 供"下载前空间预检"用）。
func freeBytes(dir string) (int64, error) {
	var free uint64
	pathPtr, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return 0, err
	}
	if err := windows.GetDiskFreeSpaceEx(pathPtr, &free, nil, nil); err != nil {
		return 0, err
	}
	return int64(free), nil
}
