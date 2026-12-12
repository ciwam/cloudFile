// 云端删除确认框的 headless 验证：右键菜单点"删除"应弹确认框，
// 点"永久删除"才执行删除，点"取消"不删。
package app

import (
	"context"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"io"
	"path/filepath"

	"github.com/wangs/cloudFile/cache"
	"github.com/wangs/cloudFile/transfer"
	"github.com/wangs/cloudFile/vfs"
)

func TestCloudDeleteConfirmDialog(t *testing.T) {
	deleted := make(chan string, 4)
	store, err := cache.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	a := &App{fs: &deleteCaptureFS{deleted: deleted}, store: store, tq: transfer.NewQueue(), panelHeight: 190}
	a.local = &pane{side: "local", cwd: "tmp"}
	a.cloud = &pane{side: "cloud", cwd: "."}
	a.cloudName = "测试盘"
	// 预置待删除条目 + 打开确认框（模拟菜单"删除"点击后的状态）
	a.deleteCloudPaths = []vfs.Info{
		{Path: "test1.txt", Name: "test1.txt", Size: 100},
		{Path: "test2.txt", Name: "test2.txt", Size: 200},
	}
	a.confirmDeleteCloud = true

	deletedFn := func() []string {
		var out []string
		for {
			select {
			case p := <-deleted:
				out = append(out, p)
			default:
				return out
			}
		}
	}

	tt := ui.NewTester(a.view, 1280, 720)

	// 1. 确认框应显示条数与总大小
	if !tt.HasText("将永久删除选中的 2 项") {
		t.Fatal("确认框未显示条数摘要")
	}
	if !tt.HasText("云端删除不可恢复") {
		t.Fatal("确认框未显示不可恢复警示")
	}

	// 2. 点"取消"——不删除
	if err := tt.Click("取消"); err != nil {
		t.Fatalf("点取消: %v", err)
	}
	tt.Frame()
	time.Sleep(100 * time.Millisecond)
	if got := deletedFn(); len(got) != 0 {
		t.Fatalf("取消后不应删除, got %v", got)
	}
	if a.confirmDeleteCloud {
		t.Fatal("取消后确认框应关闭")
	}

	// 3. 重新打开，点"永久删除"——执行删除
	a.deleteCloudPaths = []vfs.Info{{Path: "test3.txt", Name: "test3.txt", Size: 1}}
	a.confirmDeleteCloud = true
	tt.Frame()
	if err := tt.Click("永久删除"); err != nil {
		t.Fatalf("点永久删除: %v", err)
	}
	tt.Frame()
	// Delete 在 goroutine 里跑，等 channel（select 读出不丢）
	var got []string
	deadline := time.Now().Add(2 * time.Second)
	for len(got) == 0 && time.Now().Before(deadline) {
		select {
		case p := <-deleted:
			got = append(got, p)
		default:
			time.Sleep(50 * time.Millisecond)
			tt.Frame()
		}
	}
	if len(got) != 1 || got[0] != "test3.txt" {
		t.Fatalf("确认后应删除 test3.txt, got %v", got)
	}
}

// deleteCaptureFS 捕获 Delete 调用的假 FS。
type deleteCaptureFS struct {
	deleted chan string
}

func (f *deleteCaptureFS) Delete(_ context.Context, path string) error {
	f.deleted <- path
	return nil
}
func (f *deleteCaptureFS) Stat(_ context.Context, _ string) (*vfs.Info, error) {
	return nil, vfs.ErrNotExist
}
func (f *deleteCaptureFS) List(_ context.Context, _ string) ([]vfs.Info, error) {
	return nil, nil
}
func (f *deleteCaptureFS) Walk(_ context.Context, _ string, _ func(vfs.Info) error) error {
	return nil
}
func (f *deleteCaptureFS) Open(_ context.Context, _ string) (io.ReadCloser, error) {
	return nil, vfs.ErrNotExist
}
func (f *deleteCaptureFS) Put(_ context.Context, _ string, _ io.Reader, _ int64, _ vfs.Conflict) (*vfs.Info, error) {
	return nil, vfs.ErrExist
}
func (f *deleteCaptureFS) MkdirAll(_ context.Context, _ string) error { return nil }
func (f *deleteCaptureFS) Rename(_ context.Context, _, _ string) error { return vfs.ErrNotExist }
