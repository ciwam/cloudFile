// 重新连接对话框的 headless 验证：设置里点"重新连接…"弹出对话框
// （预填当前凭据），校验通过后换 FS 并更新显示名。
package app

import (
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/wangs/cloudFile/cache"
	"github.com/wangs/cloudFile/transfer"
)


func TestReconnectDialog(t *testing.T) {
	store, err := cache.Open(t.TempDir()+"/test.db")
	if err != nil {
		t.Fatal(err)
	}
	a := &App{fs: &deleteCaptureFS{}, store: store, tq: transfer.NewQueue(), panelHeight: 190, cloudName: "旧名"}
	initialFS := a.fs
	a.local = &pane{side: "local", cwd: "tmp"}
	a.cloud = &pane{side: "cloud", cwd: "."}
	// 模拟 openReconnect 预填（真凭据存取在 credentials 包测过）
	a.reconnectServer, a.reconnectUser, a.reconPwd, a.reconnectName = "https://new.example/webdav", "user2", "pwd2", "新盘名"
	a.showReconnect = true

	tt := ui.NewTester(a.view, 1280, 720)
	tt.Frame()
	if !tt.HasText("重新连接云端") {
		t.Fatal("重连对话框未显示")
	}
	if err := tt.Click("重连"); err != nil {
		t.Fatalf("点重连: %v", err)
	}
	tt.Frame()
	// List 校验走真网络（假服务器解析失败），等失败结果返回：
	// 对话框保留 + 状态行提示，旧凭据不被换掉——这是失败路径的契约
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		a.mu.Lock()
		errShown := a.cloud.loadErr
		a.mu.Unlock()
		if errShown != "" {
			break
		}
		time.Sleep(100 * time.Millisecond)
		tt.Frame()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.cloud.loadErr == "" {
		t.Fatal("校验失败未提示")
	}
	if !a.showReconnect {
		t.Fatal("校验失败时对话框应保留（旧凭据继续用）")
	}
	if a.fs != initialFS {
		t.Fatal("校验失败时不应换 FS")
	}
}

