// 下载确认框的 headless 验证：默认目标左侧当前目录，勾"其他位置"出输入框
// 与"选择…"，主按钮/回车按所选目标启动下载。
package app

import (
	"context"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/wangs/cloudFile/cache"
	"github.com/wangs/cloudFile/transfer"
	"github.com/wangs/cloudFile/vfs"
)

// dlCaptureFS 捕获下载入队（Open 被调用即记路径）。
type dlCaptureFS struct {
	deleteCaptureFS
	opened chan string
	// statMissing 为 true 时 Stat 返回 ErrNotExist（上传用例：云端无同名，
	// 无冲突直接入队）；默认返回恒存在的 Info（下载用例需要目标存在）。
	statMissing bool
}

func (f *dlCaptureFS) Open(_ context.Context, path string) (io.ReadCloser, error) {
	f.opened <- path
	return io.NopCloser(strings.NewReader("x")), nil
}
func (f *dlCaptureFS) Stat(_ context.Context, _ string) (*vfs.Info, error) {
	if f.statMissing {
		return nil, vfs.ErrNotExist
	}
	return &vfs.Info{Path: "a.txt", Name: "a.txt", Size: 1}, nil
}
func (f *dlCaptureFS) List(_ context.Context, path string) ([]vfs.Info, error) {
	// 文件自身被 downloadTree 当作单项目录列出（真实后端 List 只列目录，
	// 但 downloadTree 对文件路径也如此调用；返回自身即可）
	return []vfs.Info{{Path: path, Name: filepath.Base(path), Size: 1}}, nil
}

func TestDownloadDialogDefaultDest(t *testing.T) {
	opened := make(chan string, 4)
	store, err := cache.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	a := &App{fs: &dlCaptureFS{opened: opened}, store: store, tq: transfer.NewQueue(), panelHeight: 190, cloudName: "测试盘"}
	a.tq.SetFS(a.fs)
	a.local = &pane{side: "local", cwd: strings.TrimPrefix(t.TempDir(), "/")}
	a.cloud = &pane{side: "cloud", cwd: "."}

	tt := ui.NewTester(a.view, 1280, 720)

	// 模拟右键菜单"下载"后的状态
	a.migratePaths = []string{"a.txt"}
	a.confirmMigrate = true
	tt.Frame()

	// 1. 对话框显示默认目标（左侧当前目录）与单选项
	if !tt.HasText("下载到本地") {
		t.Fatal("对话框未显示")
	}
	if !tt.HasText("下载到左侧当前目录") {
		t.Fatal("默认目标选项未显示")
	}
	if !tt.HasText("其他位置") {
		t.Fatal("自选位置选项未显示")
	}

	// 2. 默认（左侧目录）点"下载"——入队下载，本地落点在左侧 cwd 下
	if err := tt.Click("下载"); err != nil {
		t.Fatalf("点下载: %v", err)
	}
	tt.Frame()
	select {
	case <-opened:
	case <-time.After(2 * time.Second):
		t.Fatal("默认目标未入队下载")
	}
	if a.confirmMigrate {
		t.Fatal("下载后对话框应关闭")
	}
	tasks := a.tq.Tasks()
	if len(tasks) != 1 {
		t.Fatalf("应入队 1 个任务, got %d", len(tasks))
	}
	// localPath(cwd) = "/" + cwd = 本测试的临时目录
	want := "/" + a.local.cwd + "/a.txt"
	if tasks[0].Local != want {
		t.Fatalf("落点 = %s, want %s", tasks[0].Local, want)
	}
}

func TestDownloadDialogCustomDest(t *testing.T) {
	opened := make(chan string, 4)
	store, err := cache.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	a := &App{fs: &dlCaptureFS{opened: opened}, store: store, tq: transfer.NewQueue(), panelHeight: 190, cloudName: "测试盘"}
	a.tq.SetFS(a.fs)
	a.local = &pane{side: "local", cwd: strings.TrimPrefix(t.TempDir(), "/")}
	a.cloud = &pane{side: "cloud", cwd: "."}

	tt := ui.NewTester(a.view, 1280, 720)

	a.migratePaths = []string{"a.txt"}
	a.confirmMigrate = true
	tt.Frame()

	// 1. 点"其他位置"单选——出现路径输入框与"选择…"按钮
	if err := tt.Click("其他位置"); err != nil {
		t.Fatalf("点其他位置: %v", err)
	}
	tt.Frame()
	if !tt.HasText("选择…") {
		t.Fatal("自选模式下未显示选择按钮")
	}

	// 2. 填自定义路径，点"下载"——按该路径入队（回车 Submitted 走同一
	// startMigrateFromDialog 路径，headless 无焦点键盘事件，以按钮验证）
	target := filepath.Join(t.TempDir(), "dl-target")
	a.migrateCustomDir = target
	tt.Frame()
	if err := tt.Click("下载"); err != nil {
		t.Fatalf("点下载: %v", err)
	}
	tt.Frame()
	select {
	case <-opened:
	case <-time.After(2 * time.Second):
		t.Fatal("自选路径未入队下载")
	}
	tasks := a.tq.Tasks()
	// 落点在自选目录下（若残留同名文件会自动加 (1) 后缀，只校验前缀）
	if len(tasks) != 1 || !strings.HasPrefix(tasks[0].Local, target+string(filepath.Separator)) {
		t.Fatalf("落点应为自选路径下: %+v", tasks)
	}
}

// TestDownloadTreeSingleFile 单文件路径走 downloadTree 必须入队（此前
// List 对文件返回空列表，下载无声无息什么都不做）。
func TestDownloadTreeSingleFile(t *testing.T) {
	opened := make(chan string, 4)
	store, err := cache.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	fs := &dlCaptureFS{opened: opened}
	a := &App{fs: fs, store: store, tq: transfer.NewQueue(), panelHeight: 190, cloudName: "t"}
	a.tq.SetFS(fs)

	dest := filepath.Join(t.TempDir(), "out", "f.dmg")
	ids := a.downloadTree("Filestash.dmg", dest)
	if len(ids) != 1 {
		t.Fatalf("单文件应入队 1 个任务, got %d", len(ids))
	}
	// 等任务到终态再返回：队列 goroutine 仍握着 dest 目录里的文件时
	// TempDir 清理会随机失败（目录非空）
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		ts := a.tq.Tasks()
		if len(ts) == 1 {
			switch ts[0].State {
			case transfer.StateDone, transfer.StateFailed, transfer.StateCanceled:
			}
			if ts[0].State == transfer.StateDone || ts[0].State == transfer.StateFailed {
				break
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	tasks := a.tq.Tasks()
	if len(tasks) != 1 || tasks[0].Remote != "Filestash.dmg" || tasks[0].Local != dest {
		t.Fatalf("任务参数不对: %+v", tasks)
	}
}
