// 任务状态落盘与恢复的单元测试：SavePersisted/LoadPersisted 往返、
// Restore 状态语义（中断可重试、终态不恢复、批次失效）。
package transfer

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/wangs/cloudFile/vfs"
)

func TestPersistRoundTrip(t *testing.T) {
	dir := t.TempDir()
	s := NewStore(dir)

	active := []Task{
		{ID: 1, Kind: "upload", Remote: "a.txt", Local: "/tmp/a.txt", Size: 100, State: StateRunning, StartedAt: time.Now()},
		{ID: 2, Kind: "download", Remote: "b.txt", Local: "/tmp/b.txt", Size: 5, State: StatePending},
	}
	history := []Task{
		{ID: 3, Kind: "upload", Remote: "c.txt", Local: "/tmp/c.txt", Size: 7, State: StateDone, Err: ""},
		{ID: 4, Kind: "upload", Remote: "d.txt", Local: "/tmp/d.txt", Size: 8, State: StateFailed, Err: "boom"},
	}
	s.SavePersisted(active, history)

	gotActive, gotHistory := s.LoadPersisted()
	if len(gotActive) != 2 || len(gotHistory) != 2 {
		t.Fatalf("往返数量不对: active=%d history=%d", len(gotActive), len(gotHistory))
	}
	if gotActive[0].Remote != "a.txt" || gotActive[0].State != StateRunning || gotActive[0].Size != 100 {
		t.Fatalf("活跃任务字段丢失: %+v", gotActive[0])
	}
	if gotHistory[1].Err != "boom" || gotHistory[1].State != StateFailed {
		t.Fatalf("历史任务字段丢失: %+v", gotHistory[1])
	}

	// 覆盖写：新快照替换旧内容
	s.SavePersisted(nil, history[:1])
	gotActive, gotHistory = s.LoadPersisted()
	if len(gotActive) != 0 || len(gotHistory) != 1 {
		t.Fatalf("覆盖写不生效: active=%d history=%d", len(gotActive), len(gotHistory))
	}
}

func TestLoadPersistedNoFile(t *testing.T) {
	s := NewStore(filepath.Join(t.TempDir(), "subdir-not-created"))
	active, history := s.LoadPersisted()
	if active != nil || history != nil {
		t.Fatalf("无文件应返回空: %+v %+v", active, history)
	}
}

func TestLoadPersistedCorruptFile(t *testing.T) {
	dir := t.TempDir()
	s := NewStore(dir)
	os.WriteFile(filepath.Join(dir, "transfers.json"), []byte("not json{"), 0o600)
	active, history := s.LoadPersisted()
	if active != nil || history != nil {
		t.Fatalf("损坏文件应返回空不崩溃: %+v %+v", active, history)
	}
}

func TestStoreClear(t *testing.T) {
	dir := t.TempDir()
	s := NewStore(dir)
	s.SavePersisted([]Task{{ID: 1, Kind: "upload", Remote: "a", State: StatePending}}, nil)
	if _, ok := os.Stat(filepath.Join(dir, "transfers.json")); ok != nil {
		t.Fatal("保存后文件应存在")
	}
	s.Clear()
	if _, err := os.Stat(filepath.Join(dir, "transfers.json")); !os.IsNotExist(err) {
		t.Fatal("Clear 后文件应删除")
	}
}

func TestRestoreInterruptedTasks(t *testing.T) {
	q := NewQueue()
	fs := &persistFS{}
	q.SetFS(fs)
	saved := []Task{
		{ID: 1, Kind: "upload", Remote: "a.txt", Local: "/tmp/a.txt", Size: 10, State: StateRunning},
		{ID: 2, Kind: "download", Remote: "b.txt", Local: "/tmp/b.txt", Size: 20, State: StatePending},
		{ID: 3, Kind: "upload", Remote: "c.txt", Local: "/tmp/c.txt", Size: 30, State: StateDone},     // 终态：不恢复
		{ID: 4, Kind: "upload", Remote: "d.txt", Local: "/tmp/d.txt", Size: 40, State: StateCanceled}, // 终态：不恢复
		{ID: 5, Kind: "weird", Remote: "e.txt", Local: "/tmp/e.txt", Size: 50, State: StatePending},   // 未知类型：不恢复
	}
	q.Restore(saved)

	tasks := q.Tasks()
	if len(tasks) != 2 {
		t.Fatalf("应恢复 2 个未完成任务, got %d: %+v", len(tasks), tasks)
	}
	for _, tk := range tasks {
		if tk.State != StateInterrupted {
			t.Fatalf("恢复任务应为中断态: %+v", tk)
		}
		if tk.Batch != 0 {
			t.Fatalf("恢复任务批次应失效: %+v", tk)
		}
	}
	// 恢复任务不自动执行（fs 无调用）
	if len(fs.puts) != 0 || len(fs.opens) != 0 {
		t.Fatalf("恢复不应自动执行: puts=%v opens=%v", fs.puts, fs.opens)
	}
	// 中断任务可重试：新 ID 入队
	nt := q.Retry(tasks[0].ID)
	if nt == nil {
		t.Fatal("中断任务应可重试")
	}
	if nt.ID == tasks[0].ID {
		t.Fatal("重试应分配新 ID")
	}
	// 不可重试的任务返回 nil
	if q.Retry(9999) != nil {
		t.Fatal("不存在的任务重试应返回 nil")
	}
}

func TestActiveSnapshotExcludesFinished(t *testing.T) {
	q := NewQueue()
	fs := &persistFS{}
	q.SetFS(fs)
	q.EnqueueDownload("x.txt", "/tmp/x.txt", 1)
	// 等任务跑完（persistFS Open 返回错误 → 重试 3 次（间隔 1s/2s）后失败）
	deadline := time.Now().Add(8 * time.Second)
	for len(q.ActiveSnapshot()) > 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if snap := q.ActiveSnapshot(); len(snap) != 0 {
		t.Fatalf("终态任务不应在活跃快照里: %+v", snap)
	}
}

// persistFS 记录调用且全部失败（任务快速到终态）。
type persistFS struct {
	puts  []string
	opens []string
}

func (f *persistFS) Put(_ context.Context, p string, _ io.Reader, _ int64, _ vfs.Conflict) (*vfs.Info, error) {
	f.puts = append(f.puts, p)
	return nil, vfs.ErrNotExist
}
func (f *persistFS) Open(_ context.Context, p string) (io.ReadCloser, error) {
	f.opens = append(f.opens, p)
	return nil, vfs.ErrNotExist
}
func (f *persistFS) Stat(_ context.Context, _ string) (*vfs.Info, error)            { return nil, vfs.ErrNotExist }
func (f *persistFS) List(_ context.Context, _ string) ([]vfs.Info, error)           { return nil, nil }
func (f *persistFS) Walk(_ context.Context, _ string, _ func(vfs.Info) error) error { return nil }
func (f *persistFS) MkdirAll(_ context.Context, _ string) error                     { return nil }
func (f *persistFS) Rename(_ context.Context, _, _ string) error                    { return nil }
func (f *persistFS) Delete(_ context.Context, _ string) error                       { return nil }
