//go:build linux

package filecache

import (
	"syscall"
	"time"
)

// atimeOf 取文件的访问时间（Linux：Atim[0]）。
func atimeOf(fi interface{ Sys() any }) time.Time {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return time.Unix(st.Atim.Sec, st.Atim.Nsec)
	}
	return time.Now()
}
