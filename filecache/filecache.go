// Package filecache 云端文件的内容缓存：以 ETag（或路径+大小+修改时间）
// 为键落盘，预览与"用系统应用打开"共用。LRU 上限内重复访问零下载。
package filecache

import (
	"crypto/sha1"
	"encoding/hex"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/wangs/cloudFile/vfs"
)

// mu 串行化 Finalize/evict：多个传输任务同时完成会并发进缓存目录，
// 无锁时 evict 的 ReadDir+Remove 可能删掉另一个 goroutine 刚 Finalize
// 正要返回给调用方打开的文件。Has/Touch/Path 只碰固定键的单文件，
// 语义天然安全（Touch 读不到不算错误），不进锁。
var mu sync.Mutex

// maxBytes 缓存总大小上限；超出按最旧访问时间淘汰。
var maxBytes int64 = 500 << 20

// setMax 仅供测试调整上限。
func setMax(n int64) { maxBytes = n }

// Key 文件的缓存键：ETag 优先（云端内容变更即变），无 ETag 退回
// 路径+大小+修改时间。
func Key(e vfs.Info) string {
	if e.ETag != "" {
		return "etag:" + e.ETag
	}
	return "stat:" + e.Path + "|" + itoa64(e.Size) + "|" + itoa64(e.ModTime.Unix())
}

func itoa64(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}

// dir 缓存根目录（应用缓存目录下，与 temp 的 open 目录分开）。
func dir() string {
	base, err := os.UserCacheDir()
	if err != nil {
		base = os.TempDir()
	}
	p := filepath.Join(base, "cloudFile", "filecache")
	_ = os.MkdirAll(p, 0o700)
	return p
}

// Path 键对应的缓存文件路径（含扩展名）。存在与否不代表命中——用 Has。
func Path(key, ext string) string {
	sum := sha1.Sum([]byte(key))
	name := hex.EncodeToString(sum[:])
	ext = strings.TrimPrefix(ext, ".")
	if ext != "" {
		name += "." + ext
	}
	return filepath.Join(dir(), name)
}

// Has 报告键是否有缓存。
func Has(key, ext string) bool {
	_, err := os.Stat(Path(key, ext))
	return err == nil
}

// Touch 命中后更新访问时间（LRU 依据）。读不到不算错误（并发清理）。
func Touch(key, ext string) {
	p := Path(key, ext)
	now := time.Now()
	_ = os.Chtimes(p, now, now)
}

// Finalize 下载完成后入缓存：从临时位置挪进缓存目录并做 LRU 清理。
// src 与目标同盘时是改名（零拷贝）。清理失败不影响结果。
// 文件大于缓存上限时不入缓存（进了也会被 evict 自删，调用方直接用临时
// 路径），原样返回 src。
func Finalize(key, ext, src string) (string, error) {
	if st, err := os.Stat(src); err == nil && st.Size() > maxBytes {
		return src, nil
	}
	dst := Path(key, ext)
	mu.Lock()
	defer mu.Unlock()
	if err := os.Rename(src, dst); err != nil {
		// 跨盘或目标被占：退回复制
		data, rerr := os.ReadFile(src)
		if rerr != nil {
			return "", rerr
		}
		if werr := os.WriteFile(dst, data, 0o600); werr != nil {
			return "", werr
		}
		os.Remove(src)
	}
	evict()
	return dst, nil
}

// evict 超过上限时按访问时间从旧到新删除，直到回到上限以内。
// 调用方必须持有 mu。
func evict() {
	entries, err := os.ReadDir(dir())
	if err != nil {
		return
	}
	type item struct {
		path  string
		size  int64
		atime time.Time
	}
	var items []item
	var total int64
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		atime := info.ModTime()
		if st, err := os.Stat(filepath.Join(dir(), e.Name())); err == nil {
			atime = atimeOf(st)
		}
		items = append(items, item{filepath.Join(dir(), e.Name()), info.Size(), atime})
		total += info.Size()
	}
	if total <= maxBytes {
		return
	}
	sort.Slice(items, func(i, j int) bool { return items[i].atime.Before(items[j].atime) })
	for _, it := range items {
		if total <= maxBytes {
			break
		}
		if os.Remove(it.path) == nil {
			total -= it.size
		}
	}
}
