// 回归：搜索框的触发必须是边沿（Changed），否则 view 每帧都重搜同一
// 关键词——搜索完成后 searching 复位，"query != 空 && !searching" 永远
// 为真，无限重搜刷日志。
package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/wangs/cloudFile/cache"
	"github.com/wangs/cloudFile/transfer"
)

func TestSearchDoesNotLoop(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"2022-report.txt", "other.txt"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	store, err := cache.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	a := &App{fs: nil, store: store, tq: transfer.NewQueue(), panelHeight: 190}
	cwd := strings.TrimPrefix(root, "/")
	a.local = &pane{side: "local", cwd: cwd, selected: -1}
	a.cloud = &pane{side: "cloud", cwd: ".", selected: -1}

	activeApp.Store(a) // logf 写 logLines 需要 activeApp（Run 才注册）
	tt := ui.NewTester(a.view, 1280, 720)
	entries, err := a.loadLocal(a.local.cwd)
	if err != nil {
		t.Fatal(err)
	}
	a.local.entries = entries
	a.local.loading = false
	tt.Frame()

	// 聚焦搜索框并输入关键词（Changed 边沿应触发一次搜索）
	tt.ClickAt(300, 90) // 点击左栏搜索框聚焦（placeholder 文本不能作为点击目标）
	tt.Type("2022")
	tt.Frame()
	tt.Frame()

	// 等待异步搜索跑完（logf 出现即 searchPane 已执行；headless 无 window，
	// searching 复位依赖的 win.Update 不工作，手动模拟完成态）
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		tt.Advance(50 * time.Millisecond)
		time.Sleep(20 * time.Millisecond)
		if a.logCount() > 0 {
			break
		}
	}
	if a.logCount() == 0 {
		t.Fatal("搜索未发起")
	}
	a.local.searching = false // win.Update 的复位，手动做

	// 模拟搜索完成：searching 复位（真机上 win.Update 做的事）。旧触发
	// 逻辑（持续条件）下，下一帧 view 又会重搜同一关键词；边沿触发不会。
	a.local.searching = false
	before := a.logCount()
	tt.Frame()
	time.Sleep(300 * time.Millisecond) // goroutine 真实调度
	tt.Frame()
	time.Sleep(30 * time.Millisecond)
	after := a.logCount()
	a.mu.Lock()
	q, sFlag := a.local.query, a.local.searching
	a.mu.Unlock()
	t.Logf("复位后探针: query=%q searching=%v before=%d after=%d", q, sFlag, before, after)
	if after > before {
		t.Fatalf("搜索完成后不应继续重搜：日志新增 %d 条", after-before)
	}
}

// logCount 测试用：当前日志条数。
func (a *App) logCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.logLines)
}
