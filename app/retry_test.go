// 失败任务重试按钮的 headless 验证：失败任务行点"重试"应重新入队。
package app

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/wangs/cloudFile/cache"
	"github.com/wangs/cloudFile/transfer"
	"github.com/wangs/cloudFile/vfs"
)

// failOnceFS 第一次 Put 失败，之后成功——验证"失败→重试→成功"链路。
type failOnceFS struct {
	putCalls int
}

func (f *failOnceFS) Put(_ context.Context, p string, r io.Reader, size int64, _ vfs.Conflict) (*vfs.Info, error) {
	f.putCalls++
	io.Copy(io.Discard, r)
	if f.putCalls == 1 {
		return nil, errors.New("模拟网络错误")
	}
	return &vfs.Info{Path: p, Name: filepath.Base(p), Size: size}, nil
}
func (f *failOnceFS) Stat(_ context.Context, _ string) (*vfs.Info, error) {
	return nil, vfs.ErrNotExist
}
func (f *failOnceFS) List(_ context.Context, _ string) ([]vfs.Info, error) { return nil, nil }
func (f *failOnceFS) Walk(_ context.Context, _ string, _ func(vfs.Info) error) error {
	return nil
}
func (f *failOnceFS) Open(_ context.Context, _ string) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("")), nil
}
func (f *failOnceFS) MkdirAll(_ context.Context, _ string) error   { return nil }
func (f *failOnceFS) Rename(_ context.Context, _, _ string) error  { return nil }
func (f *failOnceFS) Delete(_ context.Context, _ string) error     { return nil }

func TestRetryFailedTask(t *testing.T) {
	store, err := cache.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	fs := &failOnceFS{}
	a := &App{fs: fs, store: store, tq: transfer.NewQueue(), panelHeight: 190, cloudName: "测试盘"}
	a.tq.SetFS(fs)
	a.local = &pane{side: "local", cwd: "tmp"}
	a.cloud = &pane{side: "cloud", cwd: "."}

	// 入队一个会上传失败的任务（源文件放临时目录，测试自含）
	src := filepath.Join(t.TempDir(), "retry-src.txt")
	if err := os.WriteFile(src, []byte("test"), 0o600); err != nil {
		t.Fatal(err)
	}
	a.tq.EnqueueUploadBatch(src, "retry.txt", 5, vfs.ConflictRename, false, 0)
	tt := ui.NewTester(a.view, 1280, 720)

	// 打开进度面板，等到失败态出现"重试"按钮
	a.showTrans = true
	a.panelKind = 0
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		tt.Frame()
		if _, ok := tt.Find("重试"); ok {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if _, ok := tt.Find("重试"); !ok {
		t.Fatal("失败后进度面板应出现重试按钮")
	}
	// 点重试：新任务入队并成功
	if err := tt.Click("重试"); err != nil {
		t.Fatalf("点重试: %v", err)
	}
	deadline = time.Now().Add(3 * time.Second)
	for fs.putCalls < 2 && time.Now().Before(deadline) {
		tt.Frame()
		time.Sleep(30 * time.Millisecond)
	}
	if fs.putCalls < 2 {
		t.Fatal("重试应重新发起上传")
	}
	// 等重试产生的新任务（ID 更大的 done）
	maxID := 0
	for _, tk := range a.tq.Tasks() {
		if tk.ID > maxID {
			maxID = tk.ID
		}
	}
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		tt.Frame()
		for _, tk := range a.tq.Tasks() {
			if tk.ID == maxID && tk.State == transfer.StateDone {
				return // 通过：重试任务成功
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	for _, tk := range a.tq.Tasks() {
		t.Logf("task #%d %s %s %s", tk.ID, tk.Remote, tk.State, tk.Err)
	}
	t.Fatal("重试后任务应成功")
}
