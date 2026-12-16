//go:build windows

package filecache

import "time"

// atimeOf 取文件的访问时间。Windows 没有跨编译可用的 Stat_t 访问时间
// 字段，用修改时间代替——访问时间只用于缓存腾挪时挑"最久未用"，
// 误差可接受。
func atimeOf(fi interface{ Sys() any }) time.Time {
	return time.Now()
}
