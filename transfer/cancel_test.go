// Pending 任务取消与整批取消的单元测试。
package transfer

import (
	"context"
	"io"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/wangs/cloudFile/vfs"
)

// blockedFS 的 Put/Open 一直阻塞直到释放，便于控制任务停在 Running/Pending。
type blockedFS struct {
	mu     sync.Mutex
	puts   []string
	opened []string
}

func (f *blockedFS) Put(ctx context.Context, p string, r io.Reader, size int64, _ vfs.Conflict) (*vfs.Info, error) {
	f.mu.Lock()
	f.puts = append(f.puts, p)
	f.mu.Unlock()
	<-ctx.Done() // 阻塞直到取消
	return nil, ctx.Err()
}
func (f *blockedFS) Open(ctx context.Context, p string) (io.ReadCloser, error) {
	f.mu.Lock()
	f.opened = append(f.opened, p)
	f.mu.Unlock()
	pr, pw := io.Pipe()
	go func() {
		<-ctx.Done()
		pw.CloseWithError(ctx.Err())
	}()
	return pr, nil
}
func (f *blockedFS) Stat(_ context.Context, _ string) (*vfs.Info, error) {
	return nil, vfs.ErrNotExist
}
func (f *blockedFS) List(_ context.Context, _ string) ([]vfs.Info, error)  { return nil, nil }
func (f *blockedFS) Walk(_ context.Context, _ string, _ func(vfs.Info) error) error {
	return nil
}
func (f *blockedFS) MkdirAll(_ context.Context, _ string) error  { return nil }
func (f *blockedFS) Rename(_ context.Context, _, _ string) error { return nil }
func (f *blockedFS) Delete(_ context.Context, _ string) error    { return nil }

func waitState(t *testing.T, q *Queue, id int, want State) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, tk := range q.Tasks() {
			if tk.ID == id && tk.State == want {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("任务 %d 未到达状态 %s", id, want)
}

func TestCancelPendingTask(t *testing.T) {
	fs := &blockedFS{}
	q := NewQueue()
	q.SetFS(fs)
	q.SetConcurrency(1, 1)

	// 占满唯一的许可，让第二个任务停在 Pending
	first := q.EnqueueDownload("a", "/tmp/cf-cp-a", 10)
	waitState(t, q, first.ID, StateRunning)

	second := q.EnqueueDownload("b", "/tmp/cf-cp-b", 10)
	time.Sleep(50 * time.Millisecond) // 让它进入 Pending 排队

	q.Cancel(second.ID)
	waitState(t, q, second.ID, StateCanceled)

	// 取消第一个，释放许可；被取消的 pending 任务拿到许可后不得运行
	q.Cancel(first.ID)
	waitState(t, q, first.ID, StateCanceled)

	time.Sleep(200 * time.Millisecond)
	fs.mu.Lock()
	defer fs.mu.Unlock()
	for _, p := range fs.opened {
		if p == "b" {
			t.Errorf("已取消的 pending 任务仍被执行了 Open: %v", fs.opened)
		}
	}
}

func TestCancelBatch(t *testing.T) {
	fs := &blockedFS{}
	q := NewQueue()
	q.SetFS(fs)
	q.SetConcurrency(1, 1)

	batch := q.NextBatchID()
	var paths []string
	for i := 0; i < 3; i++ {
		p := t.TempDir() + "/f" + string(rune('0'+i)) + ".bin"
		if err := os.WriteFile(p, []byte("data"), 0o600); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, p)
		q.EnqueueUploadBatch(p, string(rune('x'+i)), 4, vfs.ConflictRename, false, batch)
	}
	time.Sleep(100 * time.Millisecond)

	var failedMu sync.Mutex
	var failedSeen = -1
	q.SetBatchCompletion(batch, func(failed int) {
		failedMu.Lock()
		failedSeen = failed
		failedMu.Unlock()
	})

	q.CancelBatch(batch)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		all := true
		for _, tk := range q.Tasks() {
			if tk.Batch == batch && tk.State != StateCanceled {
				all = false
			}
		}
		if all {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	for _, tk := range q.Tasks() {
		if tk.Batch == batch && tk.State != StateCanceled {
			t.Errorf("批次任务 %d 状态 = %s，应为 canceled", tk.ID, tk.State)
		}
	}
	failedMu.Lock()
	fv := failedSeen
	failedMu.Unlock()
	if fv < 0 {
		t.Errorf("批次回调未触发（应有失败计数 > 0）")
	}
	// 任务 1 取消前已在 Running（Put 已发生）；Pending 的 y/z 不得被执行
	fs.mu.Lock()
	defer fs.mu.Unlock()
	for _, p := range fs.puts {
		if p == "y" || p == "z" {
			t.Errorf("已取消的 pending 任务仍被执行了 Put: %v", fs.puts)
		}
	}
}
