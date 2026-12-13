package transfer

import (
	"context"
	"fmt"
	"io"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/wangs/cloudFile/vfs"
)

// remFS 记录 Put 失败后的 Delete 调用，云端模拟：Put 先留下"半截"文件。
type remFS struct {
	mu      sync.Mutex
	cloud   map[string]int64 // path -> size
	putErr  error
	deletes []string
}

func (f *remFS) Stat(_ context.Context, p string) (*vfs.Info, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if sz, ok := f.cloud[p]; ok {
		return &vfs.Info{Path: p, Size: sz}, nil
	}
	return nil, vfs.ErrNotExist
}
func (f *remFS) List(_ context.Context, _ string) ([]vfs.Info, error) { return nil, nil }
func (f *remFS) Walk(_ context.Context, _ string, _ func(vfs.Info) error) error {
	return nil
}
func (f *remFS) Open(_ context.Context, _ string) (io.ReadCloser, error) {
	return nil, vfs.ErrNotExist
}
func (f *remFS) Put(_ context.Context, p string, r io.Reader, size int64, _ vfs.Conflict) (*vfs.Info, error) {
	io.Copy(io.Discard, r)
	f.mu.Lock()
	defer f.mu.Unlock()
	// 模拟半途失败：云端留下 size/2 的残缺文件
	f.cloud[p] = size / 2
	return nil, f.putErr
}
func (f *remFS) MkdirAll(_ context.Context, _ string) error   { return nil }
func (f *remFS) Rename(_ context.Context, _, _ string) error  { return nil }
func (f *remFS) Delete(_ context.Context, p string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.cloud, p)
	f.deletes = append(f.deletes, p)
	return nil
}

func TestUploadResidueCleanup(t *testing.T) {
	fs := &remFS{cloud: map[string]int64{}, putErr: fmt.Errorf("网络中断")}
	q := NewQueue()
	q.SetFS(fs)
	q.SetConcurrency(1, 1)

	os_src := "/tmp/cf-residue-test.txt"
	writeSrc(t, os_src, 1000)

	// Rename 语义：失败后应清理半截残留
	tk := q.EnqueueUploadBatch(os_src, "residue.bin", 1000, vfs.ConflictRename, false, 0)
	waitTerminal(t, q, tk.ID)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		fs.mu.Lock()
		n := len(fs.deletes)
		fs.mu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	fs.mu.Lock()
	if len(fs.deletes) != 1 || fs.deletes[0] != "residue.bin" {
		t.Fatalf("Rename 语义应清理残留, deletes=%v", fs.deletes)
	}
	fs.mu.Unlock()

	// Overwrite 语义：不动云端（可能覆盖用户原文件）
	fs.deletes = nil
	tk2 := q.EnqueueUploadBatch(os_src, "ow.bin", 1000, vfs.ConflictOverwrite, false, 0)
	waitTerminal(t, q, tk2.ID)
	if len(fs.deletes) != 0 {
		t.Fatalf("Overwrite 语义不应清理残留, deletes=%v", fs.deletes)
	}
	os.Remove(os_src)
}

func writeSrc(t *testing.T, path string, size int) {
	t.Helper()
	if err := os.WriteFile(path, make([]byte, size), 0o600); err != nil {
		t.Fatal(err)
	}
}

func waitTerminal(t *testing.T, q *Queue, id int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, tk := range q.Tasks() {
			if tk.ID == id {
				switch tk.State {
				case StateDone, StateFailed, StateCanceled:
					return
				}
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("任务未到终态")
}
