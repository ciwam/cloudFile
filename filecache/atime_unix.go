//go:build unix

package filecache

import (
	"syscall"
	"time"
)

// atimeOf 取文件的访问时间（Unix/macOS：Atimespec）。
func atimeOf(fi interface{ Sys() any }) time.Time {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return time.Unix(st.Atimespec.Sec, st.Atimespec.Nsec)
	}
	return time.Now()
}
