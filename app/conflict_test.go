// 同名冲突三选：collectPlan 检测撞名、enqueueUploadPlan 策略映射、
// 对话框点击后按选择入队（headless）。
package app

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/wangs/cloudFile/cache"
	"github.com/wangs/cloudFile/transfer"
	"github.com/wangs/cloudFile/vfs"
)

// conflictFS 记录 Put 的冲突策略，Stat 对指定路径报告已存在。
type conflictFS struct {
	existing map[string]vfs.Info
	mu       chan struct{} // 容量 1 的信号量当锁用不需要，直接用 chan 通知
	puts     chan vfs.Conflict
	locals   chan string
}

func (f *conflictFS) Stat(_ context.Context, path string) (*vfs.Info, error) {
	if st, ok := f.existing[path]; ok {
		st2 := st
		return &st2, nil
	}
	return nil, vfs.ErrNotExist
}
func (f *conflictFS) Put(_ context.Context, p string, _ io.Reader, _ int64, c vfs.Conflict) (*vfs.Info, error) {
	f.puts <- c
	f.locals <- p
	return &vfs.Info{Path: p, Name: filepath.Base(p)}, nil
}
func (f *conflictFS) MkdirAll(_ context.Context, _ string) error   { return nil }
func (f *conflictFS) List(_ context.Context, _ string) ([]vfs.Info, error) {
	return nil, nil
}
func (f *conflictFS) Walk(_ context.Context, _ string, _ func(vfs.Info) error) error {
	return nil
}
func (f *conflictFS) Open(_ context.Context, _ string) (io.ReadCloser, error) {
	return nil, vfs.ErrNotExist
}
func (f *conflictFS) Rename(_ context.Context, _, _ string) error { return nil }
func (f *conflictFS) Delete(_ context.Context, _ string) error    { return nil }

func newConflictApp(t *testing.T, fs *conflictFS) (*App, *ui.Tester) {
	t.Helper()
	store, err := cache.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	a := &App{fs: fs, store: store, tq: transfer.NewQueue(), panelHeight: 190, cloudName: "t"}
	a.local = &pane{side: "local", cwd: "tmp"}
	a.cloud = &pane{side: "cloud", cwd: "."}
	a.tq.SetFS(fs)
	tt := ui.NewTester(a.view, 1280, 720)
	return a, tt
}

func TestCollectPlanDetectsConflict(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "a.txt")
	if err := os.WriteFile(p, []byte("local"), 0o600); err != nil {
		t.Fatal(err)
	}
	fs := &conflictFS{
		existing: map[string]vfs.Info{"a.txt": {Path: "a.txt", Name: "a.txt", Size: 5}},
		puts:     make(chan vfs.Conflict, 16), locals: make(chan string, 16),
	}
	a, _ := newConflictApp(t, fs)
	pu, conflicts := a.collectPlan([]string{p}, ".", 0, false)
	if len(conflicts) != 1 {
		t.Fatalf("应检出 1 个冲突, got %d", len(conflicts))
	}
	if conflicts[0].remote != "a.txt" || conflicts[0].localSize != 5 || conflicts[0].cloudSize != 5 {
		t.Fatalf("冲突字段不对: %+v", conflicts[0])
	}
	if len(pu.files) != 1 || pu.files[0].conflict == nil {
		t.Fatalf("清单应含冲突标记: %+v", pu.files)
	}
}

func TestCollectPlanNoConflict(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "b.txt")
	if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	fs := &conflictFS{puts: make(chan vfs.Conflict, 16), locals: make(chan string, 16)}
	a, _ := newConflictApp(t, fs)
	pu, conflicts := a.collectPlan([]string{p}, ".", 0, false)
	if len(conflicts) != 0 || len(pu.files) != 1 {
		t.Fatalf("无冲突: conflicts=%d files=%d", len(conflicts), len(pu.files))
	}
	if pu.files[0].conflict != nil {
		t.Fatal("不该有冲突标记")
	}
}

// TestEnqueueUploadPlanPolicies 三种 choice 映射到正确的 Conflict 策略。
func TestEnqueueUploadPlanPolicies(t *testing.T) {
	cases := map[string]vfs.Conflict{
		"overwrite": vfs.ConflictOverwrite,
		"skip":      vfs.ConflictSkip,
		"rename":    vfs.ConflictRename,
	}
	for choice, want := range cases {
		root := t.TempDir()
		p := filepath.Join(root, "f.txt")
		if err := os.WriteFile(p, []byte("v"), 0o600); err != nil {
			t.Fatal(err)
		}
		fs := &conflictFS{puts: make(chan vfs.Conflict, 16), locals: make(chan string, 16)}
		a, _ := newConflictApp(t, fs)
		pu, _ := a.collectPlan([]string{p}, ".", 0, false)
		a.enqueueUploadPlan(pu, choice, "")
		select {
		case got := <-fs.puts:
			if got != want {
				t.Errorf("choice=%q 策略 = %v, want %v", choice, got, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("choice=%q 未入队上传任务", choice)
		}
	}
}

// TestConflictDialogFlow headless：弹对话框 → 点"继续上传"按选择入队；
// 点"取消上传"不入队。
func TestConflictDialogFlow(t *testing.T) {
	root := t.TempDir()
	p1 := filepath.Join(root, "a.txt")
	if err := os.WriteFile(p1, []byte("v"), 0o600); err != nil {
		t.Fatal(err)
	}
	fs := &conflictFS{
		existing: map[string]vfs.Info{"a.txt": {Path: "a.txt", Name: "a.txt", Size: 5}},
		puts:     make(chan vfs.Conflict, 16), locals: make(chan string, 16),
	}
	a, tt := newConflictApp(t, fs)
	pu, conflicts := a.collectPlan([]string{p1}, ".", 0, false)
	a.pendingConflicts = conflicts
	a.conflictUpload = pu
	a.conflictChoice = "rename"
	a.showConflict = true

	// 1. 对话框渲染：标题、冲突行、三选、警示
	tt.Frame()
	if !tt.HasText("同名冲突") {
		t.Fatal("对话框未弹出")
	}
	if !tt.HasText("自动改名（xxx(1).ext）") || !tt.HasText("覆盖云端文件") || !tt.HasText("跳过（保留云端）") {
		t.Fatal("三个选项未显示")
	}
	if !tt.HasText("a.txt") || !tt.HasText("云端 5 B") {
		t.Fatalf("冲突摘要行未显示: %q", tt.Texts())
	}

	// 2. 选"跳过"后点"继续上传"——按 skip 策略入队
	// 点击 Radio 的标签文本（Radio 自带 label）
	if err := tt.Click("跳过（保留云端）"); err != nil {
		t.Fatalf("点跳过: %v", err)
	}
	tt.Frame()
	if a.conflictChoice != "skip" {
		t.Fatalf("选择应为 skip, got %q", a.conflictChoice)
	}
	if err := tt.Click("继续上传"); err != nil {
		t.Fatalf("点继续上传: %v", err)
	}
	tt.Frame()
	select {
	case got := <-fs.puts:
		if got != vfs.ConflictSkip {
			t.Fatalf("继续上传后策略 = %v, want skip", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("继续上传后未入队")
	}
	if a.showConflict {
		t.Fatal("继续上传后对话框应关闭")
	}

	// 3. 再弹一次，点"取消上传"——不入队
	a.conflictUpload = pu
	a.pendingConflicts = conflicts
	a.showConflict = true
	tt.Frame()
	if err := tt.Click("取消"); err != nil {
		t.Fatalf("点取消上传: %v", err)
	}
	tt.Frame()
	select {
	case got := <-fs.puts:
		t.Fatalf("取消后不应入队, got %v", got)
	default:
	}
	if a.conflictUpload != nil {
		t.Fatal("取消后应清空批次")
	}
}
