package transfer

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wangs/cloudFile/vfs"
)

// slowFS Put/Open 都阻塞一段时间，记录并发峰值。
type slowFS struct {
	mu       sync.Mutex
	inFlight atomic.Int64
	peak     atomic.Int64
}

func (f *slowFS) track() {
	cur := f.inFlight.Add(1)
	for {
		p := f.peak.Load()
		if cur <= p || f.peak.CompareAndSwap(p, cur) {
			break
		}
	}
	time.Sleep(150 * time.Millisecond)
	f.inFlight.Add(-1)
}

func (f *slowFS) Stat(_ context.Context, _ string) (*vfs.Info, error) {
	return nil, vfs.ErrNotExist
}
func (f *slowFS) List(_ context.Context, _ string) ([]vfs.Info, error) { return nil, nil }
func (f *slowFS) Walk(_ context.Context, _ string, _ func(vfs.Info) error) error {
	return nil
}
func (f *slowFS) Open(_ context.Context, _ string) (io.ReadCloser, error) {
	f.track()
	return io.NopCloser(strings.NewReader("")), nil
}
func (f *slowFS) Put(_ context.Context, p string, r io.Reader, size int64, _ vfs.Conflict) (*vfs.Info, error) {
	_, _ = io.Copy(io.Discard, r)
	f.track()
	return &vfs.Info{Path: p, Size: size}, nil
}
func (f *slowFS) MkdirAll(_ context.Context, _ string) error   { return nil }
func (f *slowFS) Rename(_ context.Context, _, _ string) error  { return nil }
func (f *slowFS) Delete(_ context.Context, _ string) error     { return nil }

func TestConcurrencyLimit(t *testing.T) {
	fs := &slowFS{}
	q := NewQueue()
	q.SetFS(fs)
	q.SetConcurrency(2, 2) // 上限 2

	for i := 0; i < 8; i++ {
		q.EnqueueUploadBatch(fmt.Sprintf("u%d", i), fmt.Sprintf("u%d", i), 1, vfs.ConflictRename, false, 0)
		q.EnqueueDownload(fmt.Sprintf("d%d", i), fmt.Sprintf("/tmp/cf-t%d", i), 1)
	}
	deadline := time.Now().Add(10 * time.Second)
	for len(q.Tasks()) > 0 && time.Now().Before(deadline) {
		q.ClearFinished()
		time.Sleep(50 * time.Millisecond)
	}
	if up := fs.peak.Load(); up > 2 {
		t.Fatalf("上传并发峰值 %d > 2", up)
	}
	if down := fs.peak.Load(); down > 2 {
		t.Fatalf("下载并发峰值 %d > 2", down)
	}
	t.Logf("并发峰值 = %d（上限 2，符合预期）", fs.peak.Load())
}
