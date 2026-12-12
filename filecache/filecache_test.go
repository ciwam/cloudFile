package filecache

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wangs/cloudFile/vfs"
)

func TestKey(t *testing.T) {
	e := vfs.Info{Path: "a/b.txt", Size: 12, ModTime: time.Unix(100, 0)}
	if k := Key(e); !strings.HasPrefix(k, "stat:") {
		t.Fatalf("无 ETag 应退回 stat 键, got %q", k)
	}
	e.ETag = "abc123"
	if k := Key(e); k != "etag:abc123" {
		t.Fatalf("ETag 键错误: %q", k)
	}
}

func TestHasAndFinalize(t *testing.T) {
	e := vfs.Info{Path: "x.png", ETag: "e1-" + time.Now().Format("150405.000000000")}
	key := Key(e)

	src := filepath.Join(t.TempDir(), "src.png")
	if err := os.WriteFile(src, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	if Has(key, ".png") {
		t.Fatal("入缓存前不应命中")
	}
	p, err := Finalize(key, ".png", src)
	if err != nil {
		t.Fatal(err)
	}
	if !Has(key, ".png") {
		t.Fatal("入缓存后应命中")
	}
	data, _ := os.ReadFile(p)
	if string(data) != "hello" {
		t.Fatalf("内容不符: %q", data)
	}
	Touch(key, ".png")
}

func TestEvict(t *testing.T) {
	// 临时调小上限验证淘汰
	old := maxBytes
	defer func() { setMax(old) }()
	setMax(1 << 20) // 1MB

	keys := []string{"k1", "k2", "k3"}
	for i, k := range keys {
		src := filepath.Join(t.TempDir(), "f")
		os.WriteFile(src, make([]byte, 300<<10), 0o600)
		if _, err := Finalize(k, ".bin", src); err != nil {
			t.Fatal(err)
		}
		// 错开访问时间
		past := time.Now().Add(-time.Duration(3-i) * time.Minute)
		os.Chtimes(Path(k, ".bin"), past, past)
	}
	// 总 900KB > 1MB? 不超。再放 400KB 触发
	src := filepath.Join(t.TempDir(), "f")
	os.WriteFile(src, make([]byte, 400<<10), 0o600)
	Finalize("k4", ".bin", src)
	// 现在 1300KB > 1MB → 最旧的 k1 应被淘汰
	if Has("k1", ".bin") {
		t.Fatal("最旧的 k1 应已被 LRU 淘汰")
	}
	if !Has("k4", ".bin") {
		t.Fatal("最新的 k4 应保留")
	}
	// 清理测试残留（测试用的真实缓存目录）
	for _, k := range keys {
		os.Remove(Path(k, ".bin"))
	}
	os.Remove(Path("k4", ".bin"))
}

func TestFinalizeOversizeKeptInTemp(t *testing.T) {
	// 大于上限的文件不入缓存（否则 evict 自删导致打开失败），原样返回临时路径
	old := maxBytes
	defer func() { setMax(old) }()
	setMax(1 << 20) // 1MB

	src := filepath.Join(t.TempDir(), "big.bin")
	os.WriteFile(src, make([]byte, 2<<20), 0o600) // 2MB

	p, err := Finalize("big-key", ".bin", src)
	if err != nil {
		t.Fatal(err)
	}
	if p != src {
		t.Fatalf("超限文件应原样返回 src, got %s", p)
	}
	if _, err := os.Stat(src); err != nil {
		t.Fatalf("src 应保留: %v", err)
	}
	if Has("big-key", ".bin") {
		t.Fatal("超限文件不应入缓存")
	}
}
