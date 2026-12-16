// 本地栏重命名/新建文件夹的 headless 验证：对话框输入后应执行本地
// os.Rename/os.MkdirAll，且不影响云端路径的既有行为。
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
	"github.com/wangs/cloudFile/vfs"
)

func TestLocalRenameDialog(t *testing.T) {
	root := t.TempDir()
	// 本地栏 vpath 去掉前导 "/"：/var/... → var/...
	cwd := strings.TrimPrefix(root, "/")
	src := filepath.Join(root, "old.txt")
	if err := os.WriteFile(src, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := cache.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	a := &App{fs: &deleteCaptureFS{}, store: store, tq: transfer.NewQueue(), panelHeight: 190}
	a.local = &pane{side: "local", cwd: cwd, entries: []vfs.Info{{Path: cwd + "/old.txt", Name: "old.txt"}}, selPath: cwd + "/old.txt", selected: 0}
	a.cloud = &pane{side: "cloud", cwd: "."}
	// 模拟右键菜单点"重命名…"后的状态
	a.renameMode, a.renameSide, a.renameName = true, "local", "old.txt"

	tt := ui.NewTester(a.view, 1280, 720)
	// 输入框预填原名（菜单点击时的行为）；模拟用户改名为 new.txt 后点确认
	a.renameName = "new.txt"
	tt.Frame()
	if err := tt.Click("重命名"); err != nil {
		t.Fatalf("点重命名: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(root, "new.txt")); err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
		tt.Frame()
	}
	if _, err := os.Stat(src); err == nil {
		t.Fatal("old.txt 仍在，重命名未执行")
	}
	if _, err := os.Stat(filepath.Join(root, "new.txt")); err != nil {
		t.Fatalf("new.txt 不存在: %v", err)
	}
}

func TestLocalNewDirDialog(t *testing.T) {
	root := t.TempDir()
	cwd := strings.TrimPrefix(root, "/")
	store, err := cache.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	a := &App{fs: &deleteCaptureFS{}, store: store, tq: transfer.NewQueue(), panelHeight: 190}
	a.local = &pane{side: "local", cwd: cwd}
	a.cloud = &pane{side: "cloud", cwd: "."}
	a.newDir, a.newDirSide, a.newDirName = true, "local", "新目录"

	tt := ui.NewTester(a.view, 1280, 720)
	if err := tt.Click("创建"); err != nil {
		t.Fatalf("点创建: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if fi, err := os.Stat(filepath.Join(root, "新目录")); err == nil && fi.IsDir() {
			return
		}
		time.Sleep(50 * time.Millisecond)
		tt.Frame()
	}
	t.Fatal("新目录未创建")
}

// TestNewPanesNoSelection 回归：pane 初始 selected 必须是 -1（无选中）。
// 曾是零值 0——"未选中"与"选中第 0 行"混淆，云端栏首行（dev）在用户
// 未点击任何文件时也带蓝色选中背景（空格预览的键盘切换又把它写进
// 多选集合，关闭预览后残留）。
func TestNewPanesNoSelection(t *testing.T) {
	a := New(nil, nil) // New 只装配字段，不触碰 fs
	if a.local.selected != -1 || a.cloud.selected != -1 {
		t.Fatalf("初始 selected 应为 -1（无选中），local=%d cloud=%d",
			a.local.selected, a.cloud.selected)
	}
}

// TestBlankClickClearsSelection 回归：点击表格空白区（最后一行下方）
// 应取消该栏全部选中（Finder 习惯）——此前空白点击不做事，残留的
// 选中背景一直在。
func TestBlankClickClearsSelection(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"a.txt", "b.txt"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	store, err := cache.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	a := &App{fs: nil, store: store, tq: transfer.NewQueue(), panelHeight: 190} // 本地栏走 os.ReadDir，不经 fs
	cwd := strings.TrimPrefix(root, "/")
	a.local = &pane{side: "local", cwd: cwd, selected: -1}
	a.cloud = &pane{side: "cloud", cwd: ".", selected: -1}

	tt := ui.NewTester(a.view, 1280, 720)
	// 本地栏条目直接同步填入：refreshPane 的回填走 win.Update（测试无
	// window，Safego 里的 panic 被 recover 吞掉），headless 只能绕开。
	entries, err := a.loadLocal(a.local.cwd)
	if err != nil {
		t.Fatal(err)
	}
	a.local.entries = entries
	a.local.loading = false
	tt.Frame()

	// 选中一行（模拟点击 b.txt）
	if err := tt.Click("b.txt"); err != nil {
		t.Fatalf("点击 b.txt: %v; 可见文本: %v", err, tt.Texts())
	}
	tt.Frame()
	if a.local.selected < 0 {
		t.Fatalf("点击行后应有选中, selected=%d", a.local.selected)
	}

	// 点击表格空白处：窗口底部（表格 Grow 占满整栏，最后只有两行，
	// 底部大片空白）。坐标取窗口内表格区域的下方空白。
	tt.ClickAt(300, 640)
	tt.Frame()

	if a.local.selected != -1 {
		t.Fatalf("空白点击应取消选中, selected=%d", a.local.selected)
	}
	if a.local.chosen.Len() != 0 {
		t.Fatalf("空白点击应清空多选, chosen=%d", a.local.chosen.Len())
	}
}
