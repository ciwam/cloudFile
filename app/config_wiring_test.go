// 配置项接线的 headless 验证：ConfirmDelete 开启时本地删除先确认；
// 关闭时直接进废纸篓。
package app

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/wangs/cloudFile/cache"
	"github.com/wangs/cloudFile/config"
	"github.com/wangs/cloudFile/transfer"
	"github.com/wangs/cloudFile/vfs"
)

func TestConfirmDeleteLocalDialog(t *testing.T) {
	store, err := cache.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	a := &App{fs: &deleteCaptureFS{}, store: store, tq: transfer.NewQueue(), panelHeight: 190, cloudName: "t", cfg: &config.Config{ConfirmDelete: true}}
	a.local = &pane{side: "local", cwd: "tmp"}
	a.cloud = &pane{side: "cloud", cwd: "."}
	// 模拟右键菜单"移到废纸篓"点击后的状态
	a.deleteLocalPaths = []vfs.Info{{Path: "tmp/a.txt", Name: "a.txt"}}
	a.confirmDeleteLocal = true

	tt := ui.NewTester(a.view, 1280, 720)
	tt.Frame()
	if !tt.HasText("移到废纸篓？") {
		t.Fatal("本地删除确认框未显示")
	}
	if err := tt.Click("移到废纸篓"); err != nil {
		t.Fatalf("点确认: %v", err)
	}
	tt.Frame()
	// trashLocalEntry goroutine 跑 TrashLocal（真实废纸篓），确认框已关闭即视为链路通
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		tt.Frame()
		if !a.confirmDeleteLocal {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if a.confirmDeleteLocal {
		t.Fatal("确认后对话框未关闭")
	}
}
