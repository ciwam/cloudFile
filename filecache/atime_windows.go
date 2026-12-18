//go:build windows

package filecache

import (
	"syscall"
	"time"
)

// atimeOf 取文件的访问时间。Windows 的 os.Stat 返回的 Sys() 是
// *syscall.Win32FileAttributeData，含 LastAccessTime（NTFS 维护）。
// FAT 卷不维护访问时间，此时为零值——回退用修改时间。
func atimeOf(fi interface{ Sys() any }) time.Time {
	if st, ok := fi.Sys().(*syscall.Win32FileAttributeData); ok {
		t := time.Unix(0, st.LastAccessTime.Nanoseconds())
		if t.IsZero() {
			return time.Unix(0, st.LastWriteTime.Nanoseconds())
		}
		return t
	}
	return time.Now()
}
