package transfer

import (
	"os"
	"path/filepath"
	"testing"
)

func TestUniqueLocalPath(t *testing.T) {
	dir := t.TempDir()
	orig := filepath.Join(dir, "a.txt")
	os.WriteFile(orig, []byte("x"), 0o600) // uniqueLocalPath 只在已存在时被调用（调用方保证）
	got := uniqueLocalPath(orig)
	if got != filepath.Join(dir, "a(1).txt") {
		t.Fatalf("首个改名 = %s, want a(1).txt", got)
	}
	os.WriteFile(got, []byte("x"), 0o600)
	if got2 := uniqueLocalPath(orig); got2 != filepath.Join(dir, "a(2).txt") {
		t.Fatalf("第二个改名 = %s, want a(2).txt", got2)
	}
	// 无扩展名
	os.WriteFile(filepath.Join(dir, "b"), []byte("x"), 0o600)
	if got := uniqueLocalPath(filepath.Join(dir, "b")); got != filepath.Join(dir, "b(1)") {
		t.Fatalf("无扩展名改名 = %s", got)
	}
	// 隐藏文件（.bashrc 整体是名字）
	os.WriteFile(filepath.Join(dir, ".bashrc"), []byte("x"), 0o600)
	if got := uniqueLocalPath(filepath.Join(dir, ".bashrc")); got != filepath.Join(dir, ".bashrc(1)") {
		t.Fatalf("隐藏文件改名 = %s", got)
	}
}
