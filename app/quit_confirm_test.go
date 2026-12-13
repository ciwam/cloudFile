// 传输中退出确认的 headless 验证：confirmQuit 置位时弹确认框，
// "仍要退出"与"取消"按钮渲染并可点。
package app

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/wangs/cloudFile/cache"
	"github.com/wangs/cloudFile/transfer"
)

func TestQuitConfirmDialog(t *testing.T) {
	store, err := cache.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	a := &App{fs: &deleteCaptureFS{deleted: make(chan string, 4)}, store: store, tq: transfer.NewQueue(), panelHeight: 190, cloudName: "测试盘"}
	a.local = &pane{side: "local", cwd: "tmp"}
	a.cloud = &pane{side: "cloud", cwd: "."}

	tt := ui.NewTester(a.view, 1280, 720)

	// 1. 模拟 OnBeforeQuit 拦截后的状态：有任务 + confirmQuit 置位
	// （headless 无真实 Window，直接置状态——真实路径 win.Update 同帧生效）
	a.quitPendingCount = 3
	a.confirmQuit = true
	tt.Frame()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		tt.Frame()
		if tt.HasText("还有传输任务在进行") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !tt.HasText("还有传输任务在进行") {
		t.Fatal("退出确认框未显示")
	}
	if !tt.HasText("有 3 个传输任务未完成") {
		t.Fatal("确认框未显示任务数")
	}
	if !tt.HasText("仍要退出") {
		t.Fatal("确认框缺主操作按钮")
	}

	// 2. 点"取消"——框关闭，不退出
	if err := tt.Click("取消"); err != nil {
		t.Fatalf("点取消: %v", err)
	}
	tt.Frame()
	if a.confirmQuit {
		t.Fatal("取消后确认框应关闭")
	}

	// 3. 再弹框点"仍要退出"——quitConfirmed 置位（OnBeforeQuit 靠它放行
	// Quit() 的二次触发；此前用 confirmQuit 判断，对话框关闭先复位该字段，
	// 二次触发再次拦截，应用闪一下退不出去）
	a.confirmQuit = true
	tt.Frame()
	if err := tt.Click("仍要退出"); err != nil {
		t.Fatalf("点仍要退出: %v", err)
	}
	tt.Frame()
	if a.confirmQuit {
		t.Fatal("确认退出后对话框应关闭")
	}
	if !a.quitConfirmed {
		t.Fatal("确认退出后 quitConfirmed 应置位（否则 OnBeforeQuit 二次拦截，退出失败）")
	}
}
