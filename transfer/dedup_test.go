// 重复下载去重的单元测试：同 (remote, local) 活跃任务复用，不产生并发写。
package transfer

import (
	"context"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wangs/cloudFile/vfs"
)

// TestDownloadDedup：并发入队 5 个相同 (remote, local) 的下载，底层 Open
// 只应被调用 1 次（4 个复用既有任务）。
func TestDownloadDedup(t *testing.T) {
	var opens atomic.Int64
	fs := &onceFS{opens: &opens}
	q := NewQueue()
	q.SetFS(fs)
	q.SetConcurrency(3, 3)

	local := t.TempDir() + "/dedup.bin"
	var ids []int
	for i := 0; i < 5; i++ {
		tk := q.EnqueueDownload("same.bin", local, 10)
		ids = append(ids, tk.ID)
	}
	// 全部同一 ID
	for _, id := range ids[1:] {
		if id != ids[0] {
			t.Fatalf("重复入队应复用任务：got ids %v", ids)
		}
	}
	// 等任务完成
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if opens.Load() >= 1 {
			st := <-q.Done(ids[0])
			_ = st
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if n := opens.Load(); n != 1 {
		t.Fatalf("Open 应只调用 1 次, got %d", n)
	}
}

// onceFS 内容可读，计数 Open。
type onceFS struct {
	opens *atomic.Int64
}

func (f *onceFS) Open(_ context.Context, _ string) (io.ReadCloser, error) {
	f.opens.Add(1)
	return io.NopCloser(io.LimitReader(zeroReader{}, 10)), nil
}
func (f *onceFS) Stat(_ context.Context, _ string) (*vfs.Info, error) {
	return nil, vfs.ErrNotExist
}
func (f *onceFS) List(_ context.Context, _ string) ([]vfs.Info, error) { return nil, nil }
func (f *onceFS) Walk(_ context.Context, _ string, _ func(vfs.Info) error) error {
	return nil
}
func (f *onceFS) Put(_ context.Context, _ string, _ io.Reader, _ int64, _ vfs.Conflict) (*vfs.Info, error) {
	return nil, vfs.ErrExist
}
func (f *onceFS) MkdirAll(_ context.Context, _ string) error { return nil }
func (f *onceFS) Rename(_ context.Context, _, _ string) error { return nil }
func (f *onceFS) Delete(_ context.Context, _ string) error    { return nil }

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 0
	}
	return len(p), nil
}
