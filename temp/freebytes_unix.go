//go:build unix

package temp

import "syscall"

// freeBytes 用 statfs 查目录所在卷的剩余空间（macOS/Unix）。
func freeBytes(dir string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize), nil
}
