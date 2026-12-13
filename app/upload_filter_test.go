// 上传遍历过滤的单元测试：垃圾文件与符号链接必须被跳过。
package app

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wangs/cloudFile/cache"
	"github.com/wangs/cloudFile/transfer"
	"github.com/wangs/cloudFile/vfs"
)

// countingFS 记录 Put 调用的路径。
type countingFS struct {
	mu     sync.Mutex
	puts   []string
	mkdirs []string
}

func (f *countingFS) Put(_ context.Context, p string, _ io.Reader, _ int64, _ vfs.Conflict) (*vfs.Info, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.puts = append(f.puts, p)
	return &vfs.Info{Path: p, Name: filepath.Base(p)}, nil
}
func (f *countingFS) MkdirAll(_ context.Context, p string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mkdirs = append(f.mkdirs, p)
	return nil
}
func (f *countingFS) Stat(_ context.Context, _ string) (*vfs.Info, error) { return nil, vfs.ErrNotExist }
func (f *countingFS) List(_ context.Context, _ string) ([]vfs.Info, error) { return nil, nil }
func (f *countingFS) Walk(_ context.Context, _ string, _ func(vfs.Info) error) error { return nil }
func (f *countingFS) Open(_ context.Context, _ string) (io.ReadCloser, error) { return nil, vfs.ErrNotExist }
func (f *countingFS) Rename(_ context.Context, _, _ string) error { return nil }
func (f *countingFS) Delete(_ context.Context, _ string) error    { return nil }

func TestUploadPathFiltersJunkAndSymlinks(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(rel, content string) {
		if err := os.WriteFile(filepath.Join(src, rel), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("real.txt", "ok")
	write(".DS_Store", "junk")
	write("._meta.plist", "junk")
	if err := os.MkdirAll(filepath.Join(src, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	write("sub/inner.txt", "ok")
	// 目录符号链接指向真实目录（若被递归会把它拷上去）
	if err := os.Symlink(root, filepath.Join(src, "dir-link")); err != nil {
		t.Fatal(err)
	}
	// 文件符号链接
	if err := os.Symlink("/etc/hosts", filepath.Join(src, "file-link")); err != nil {
		t.Fatal(err)
	}

	store, err := cache.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	fs := &countingFS{}
	a := &App{fs: fs, store: store, tq: transfer.NewQueue(), panelHeight: 190, cloudName: "t"}
	a.tq.SetFS(fs)

	pu, _ := a.collectPlan([]string{src}, ".", 0, false)
	a.enqueueUploadPlan(pu, "", "rename")
	// 目录创建在后台 goroutine 跑（enqueueUploadPlan 的 uploadMkdir）
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		fs.mu.Lock()
		done := len(fs.puts) >= 2 && len(fs.mkdirs) >= 2 // real.txt + sub/inner.txt; src + sub
		fs.mu.Unlock()
		if done {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	for _, p := range fs.puts {
		name := filepath.Base(p)
		if name == ".DS_Store" || strings.HasPrefix(name, "._") || name == "file-link" {
			t.Errorf("垃圾/符号链接文件被上传: %s", p)
		}
	}
	for _, m := range fs.mkdirs {
		if strings.Contains(m, "dir-link") {
			t.Errorf("目录符号链接被递归: %s", m)
		}
	}
	// 正向：真实文件与子目录都应入队
	if len(fs.puts) != 2 {
		t.Errorf("应恰好上传 2 个真实文件, got %v", fs.puts)
	}
}

func TestIsJunkUploadName(t *testing.T) {
	junk := []string{".DS_Store", "._foo", "Icon\r", "Thumbs.db", "desktop.ini"}
	for _, n := range junk {
		if !isJunkUploadName(n) {
			t.Errorf("%s 应被识别为垃圾文件", n)
		}
	}
	keep := []string{"readme.md", ".gitignore", "file._x"}
	for _, n := range keep {
		if isJunkUploadName(n) {
			t.Errorf("%s 不应被过滤", n)
		}
	}
}
