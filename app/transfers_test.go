// downloadTree 递归下载布局的单元测试：假 FS + 真队列，断言每个云端
// 路径对应的本地落点。合并 downloadTreeAt 时的 dest 拼接回归。
package app

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"testing"

	"github.com/wangs/cloudFile/transfer"
	"github.com/wangs/cloudFile/vfs"
)

// fakeFS 最小 List 实现：固定目录树。
type fakeFS struct {
	dirs  map[string][]vfs.Info
	files map[string]int64
}

func (f *fakeFS) List(_ context.Context, path string) ([]vfs.Info, error) {
	items, ok := f.dirs[path]
	if !ok {
		return nil, fmt.Errorf("no such dir: %s", path)
	}
	return items, nil
}

func (f *fakeFS) Stat(_ context.Context, path string) (*vfs.Info, error) {
	if sz, ok := f.files[path]; ok {
		return &vfs.Info{Path: path, Name: filepath.Base(path), Size: sz}, nil
	}
	return nil, fmt.Errorf("no such file: %s", path)
}

func (f *fakeFS) Walk(_ context.Context, _ string, _ func(vfs.Info) error) error {
	return nil
}
func (f *fakeFS) Open(_ context.Context, _ string) (io.ReadCloser, error) {
	return nil, fmt.Errorf("not implemented")
}
func (f *fakeFS) Put(_ context.Context, _ string, _ io.Reader, _ int64, _ vfs.Conflict) (*vfs.Info, error) {
	return nil, fmt.Errorf("not implemented")
}
func (f *fakeFS) MkdirAll(_ context.Context, _ string) error  { return nil }
func (f *fakeFS) Rename(_ context.Context, _, _ string) error { return nil }
func (f *fakeFS) Delete(_ context.Context, _ string) error    { return nil }

func TestDownloadTreeLayout(t *testing.T) {
	fs := &fakeFS{
		dirs: map[string][]vfs.Info{
			".": {
				{Path: "pics", Name: "pics", IsDir: true},
			},
			"pics": {
				{Path: "pics/a.png", Name: "a.png", Size: 3},
				{Path: "pics/sub", Name: "sub", IsDir: true},
			},
			"pics/sub": {
				{Path: "pics/sub/b.png", Name: "b.png", Size: 5},
			},
		},
		files: map[string]int64{"pics/a.png": 3, "pics/sub/b.png": 5},
	}
	a := &App{fs: fs, tq: transfer.NewQueue()}
	a.tq.SetFS(fs) // 不接 win 回调：本测试只断言入队布局，任务实际执行会失败但无观察者

	const destBase = "/tmp/cf-dltest"
	// 调用点语义：目录落在 destBase/目录名/ 下（与单文件 dest 布局一致）
	a.downloadTree("pics", filepath.Join(destBase, "pics"))

	want := map[string]string{
		"pics/a.png":     "/tmp/cf-dltest/pics/a.png",
		"pics/sub/b.png": "/tmp/cf-dltest/pics/sub/b.png",
	}
	tasks := a.tq.Tasks()
	if len(tasks) != 2 {
		t.Fatalf("入队 %d 个下载任务，want 2: %+v", len(tasks), tasks)
	}
	for _, tk := range tasks {
		if want[tk.Remote] != tk.Local {
			t.Errorf("%s 落点 = %s, want %s", tk.Remote, tk.Local, want[tk.Remote])
		}
	}
}
