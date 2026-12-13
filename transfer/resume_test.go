// 下载断点续传的单元测试：半成品 .part 从偏移续传、写满落成正式文件、
// ETag 变化从头下、Range 不可用退回整文件。
package transfer

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/wangs/cloudFile/vfs"
)

// resumeFS 支持 Range 续传的假后端：云端内容固定（remote → bytes），
// 记录每次 Open/OpenRange 的偏移；可选要求 ETag 匹配（模拟文件已变）。
type resumeFS struct {
	mu      sync.Mutex
	cloud   map[string][]byte
	etags   map[string]string // Stat 返回的 ETag
	ranges  []int64           // 每次 OpenRange 的 offset
	opens   int
	rangeOK bool // false 时 OpenRange 返回错误（模拟不支持）
}

func (f *resumeFS) Open(_ context.Context, _ string) (io.ReadCloser, error) {
	f.mu.Lock()
	f.opens++
	data := append([]byte(nil), f.cloud["f.bin"]...)
	f.mu.Unlock()
	return io.NopCloser(&sliceReader{data: data}), nil
}

func (f *resumeFS) OpenRange(_ context.Context, _ string, offset int64) (io.ReadCloser, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ranges = append(f.ranges, offset)
	if !f.rangeOK {
		return nil, fmt.Errorf("no range support")
	}
	data := append([]byte(nil), f.cloud["f.bin"][offset:]...)
	return io.NopCloser(&sliceReader{data: data}), nil
}

func (f *resumeFS) Stat(_ context.Context, _ string) (*vfs.Info, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return &vfs.Info{Path: "f.bin", Name: "f.bin", Size: int64(len(f.cloud["f.bin"])), ETag: f.etags["f.bin"]}, nil
}

func (f *resumeFS) List(_ context.Context, _ string) ([]vfs.Info, error) { return nil, nil }
func (f *resumeFS) Walk(_ context.Context, _ string, _ func(vfs.Info) error) error {
	return nil
}
func (f *resumeFS) Put(_ context.Context, _ string, _ io.Reader, _ int64, _ vfs.Conflict) (*vfs.Info, error) {
	return nil, vfs.ErrExist
}
func (f *resumeFS) MkdirAll(_ context.Context, _ string) error  { return nil }
func (f *resumeFS) Rename(_ context.Context, _, _ string) error { return nil }
func (f *resumeFS) Delete(_ context.Context, _ string) error    { return nil }

// sliceReader io.ReadCloser over byte slice。
type sliceReader struct {
	data []byte
}

func (r *sliceReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

func (r *sliceReader) Close() error { return nil }

// waitTaskDone 等任务到终态。
func waitTaskDone(t *testing.T, q *Queue, id int) Task {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, tk := range q.Tasks() {
			if tk.ID == id {
				switch tk.State {
				case StateDone, StateFailed, StateCanceled:
					return tk
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("任务未到终态")
	return Task{}
}

// TestDownloadResumeFromPart 半成品 .part 存在且 ETag 一致：从偏移续传，
// 写满后 part 改名为正式文件。
func TestDownloadResumeFromPart(t *testing.T) {
	content := make([]byte, 100)
	for i := range content {
		content[i] = byte(i)
	}
	dir := t.TempDir()
	local := filepath.Join(dir, "f.bin")
	// 模拟上次中断：前 40 字节已在 part 里
	part := local + ".part"
	if err := os.WriteFile(part, content[:40], 0o644); err != nil {
		t.Fatal(err)
	}
	fs := &resumeFS{
		cloud:   map[string][]byte{"f.bin": content},
		etags:   map[string]string{"f.bin": "etag-1"},
		rangeOK: true,
	}
	q := NewQueue()
	q.SetFS(fs)
	q.SetConcurrency(1, 1)

	tk := q.EnqueueDownloadETag("f.bin", local, 100, "etag-1")
	done := waitTaskDone(t, q, tk.ID)
	if done.State != StateDone {
		t.Fatalf("续传任务应成功, got %v err=%s", done.State, done.Err)
	}
	// OpenRange 应从 40 开始
	if len(fs.ranges) != 1 || fs.ranges[0] != 40 {
		t.Fatalf("应从偏移 40 续传, got %v", fs.ranges)
	}
	// part 已落成正式文件，内容完整
	got, err := os.ReadFile(local)
	if err != nil {
		t.Fatalf("正式文件不存在: %v", err)
	}
	if len(got) != 100 {
		t.Fatalf("内容长度 = %d, want 100", len(got))
	}
	for i := range content {
		if got[i] != content[i] {
			t.Fatalf("内容不一致 at %d", i)
		}
	}
	if _, err := os.Stat(part); !os.IsNotExist(err) {
		t.Fatal("完成后 part 应消失")
	}
}

// TestDownloadResumeETagChanged 云端文件已变（ETag 不符）：删 part 从头下。
func TestDownloadResumeETagChanged(t *testing.T) {
	content := make([]byte, 100)
	dir := t.TempDir()
	local := filepath.Join(dir, "f.bin")
	if err := os.WriteFile(local+".part", content[:40], 0o644); err != nil {
		t.Fatal(err)
	}
	fs := &resumeFS{
		cloud:   map[string][]byte{"f.bin": content},
		etags:   map[string]string{"f.bin": "etag-NEW"}, // 与入队快照不符
		rangeOK: true,
	}
	q := NewQueue()
	q.SetFS(fs)
	q.SetConcurrency(1, 1)

	tk := q.EnqueueDownloadETag("f.bin", local, 100, "etag-OLD")
	done := waitTaskDone(t, q, tk.ID)
	if done.State != StateDone {
		t.Fatalf("任务应成功, got %v err=%s", done.State, done.Err)
	}
	if len(fs.ranges) != 0 {
		t.Fatalf("ETag 不符不应续传, got %v", fs.ranges)
	}
	if _, err := os.Stat(local); err != nil {
		t.Fatalf("完整文件应存在: %v", err)
	}
}

// TestDownloadResumeNoRangeSupport 后端不支持 Range：退回整文件下载，
// part 作废，最终文件完整。
func TestDownloadResumeNoRangeSupport(t *testing.T) {
	content := make([]byte, 100)
	dir := t.TempDir()
	local := filepath.Join(dir, "f.bin")
	if err := os.WriteFile(local+".part", content[:40], 0o644); err != nil {
		t.Fatal(err)
	}
	fs := &resumeFS{
		cloud:   map[string][]byte{"f.bin": content},
		etags:   map[string]string{"f.bin": "etag-1"},
		rangeOK: false,
	}
	q := NewQueue()
	q.SetFS(fs)
	q.SetConcurrency(1, 1)

	tk := q.EnqueueDownloadETag("f.bin", local, 100, "etag-1")
	done := waitTaskDone(t, q, tk.ID)
	if done.State != StateDone {
		t.Fatalf("退回整文件应成功, got %v err=%s", done.State, done.Err)
	}
	got, err := os.ReadFile(local)
	if err != nil || len(got) != 100 {
		t.Fatalf("完整文件应存在且为 100 字节: %v %d", err, len(got))
	}
}

// TestDownloadResumeNoPart 无半成品：直接整文件下载（不调 OpenRange）。
func TestDownloadResumeNoPart(t *testing.T) {
	content := make([]byte, 50)
	fs := &resumeFS{
		cloud:   map[string][]byte{"f.bin": content},
		etags:   map[string]string{"f.bin": "etag-1"},
		rangeOK: true,
	}
	q := NewQueue()
	q.SetFS(fs)
	q.SetConcurrency(1, 1)
	local := filepath.Join(t.TempDir(), "f.bin")

	tk := q.EnqueueDownloadETag("f.bin", local, 50, "etag-1")
	done := waitTaskDone(t, q, tk.ID)
	if done.State != StateDone {
		t.Fatalf("任务应成功, got %v err=%s", done.State, done.Err)
	}
	if len(fs.ranges) != 0 {
		t.Fatalf("无 part 不应走 Range: %v", fs.ranges)
	}
}

// TestDownloadResumeNoSecondPass 续传完成判定回归：downloadOnce 续传
// 返回的是本次新写字节数（小于 Size），runDownload 不得把它当"不完整"
// 再全量下一遍（曾导致续传完成后又从头重下 + 落成 (1) 副本）。
func TestDownloadResumeNoSecondPass(t *testing.T) {
	content := make([]byte, 100)
	for i := range content {
		content[i] = byte(i)
	}
	dir := t.TempDir()
	local := filepath.Join(dir, "f.bin")
	if err := os.WriteFile(local+".part", content[:40], 0o644); err != nil {
		t.Fatal(err)
	}
	fs := &resumeFS{
		cloud:   map[string][]byte{"f.bin": content},
		etags:   map[string]string{"f.bin": "etag-1"},
		rangeOK: true,
	}
	q := NewQueue()
	q.SetFS(fs)
	q.SetConcurrency(1, 1)

	tk := q.EnqueueDownloadETag("f.bin", local, 100, "etag-1")
	done := waitTaskDone(t, q, tk.ID)
	if done.State != StateDone {
		t.Fatalf("续传应成功, got %v err=%s", done.State, done.Err)
	}
	// 整个任务只应 Range 续传一次；若误判不完整会再 OpenRange（从 0
	// 或重新 Stat 后从头），ranges 里会出现第二个记录
	if len(fs.ranges) != 1 || fs.ranges[0] != 40 {
		t.Fatalf("应恰好一次续传从 40, got %v", fs.ranges)
	}
	// 不应出现 (1) 副本
	if _, err := os.Stat(local[:len(local)-4] + "(1).bin"); !os.IsNotExist(err) {
		t.Fatal("不应产生改名副本")
	}
}

// TestStallWatchdog 连接停滞看门狗：Done 长时间无增长的任务被取消，
// 正常推进（或已终态）的任务不受影响。
func TestStallWatchdog(t *testing.T) {
	origTimeout, origSample := stallTimeout, stallSample
	stallTimeout, stallSample = 60*time.Millisecond, func() time.Duration { return 20 * time.Millisecond }
	defer func() { stallTimeout, stallSample = origTimeout, origSample }()

	q := NewQueue()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	q.mu.Lock()
	q.nextID = 1
	tk := &Task{ID: 1, Kind: "download", State: StateRunning, Done: 0}
	q.tasks = append(q.tasks, tk)
	q.mu.Unlock()
	go q.watchStall(1, cancel)

	// Done 恒 0：阈值后应被取消
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if ctx.Err() == nil {
		t.Fatal("停滞任务应在阈值后被取消")
	}

	// 推进中的任务不被取消
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	q.mu.Lock()
	q.nextID = 2
	tk2 := &Task{ID: 2, Kind: "download", State: StateRunning, Done: 0}
	q.tasks = append(q.tasks, tk2)
	q.mu.Unlock()
	go q.watchStall(2, cancel2)
	for i := 1; i <= 8; i++ {
		time.Sleep(20 * time.Millisecond)
		q.setTask(2, func(t2 *Task) { t2.Done += 1 })
	}
	if ctx2.Err() != nil {
		t.Fatal("有进展的任务不应被取消")
	}

	// 终态任务立即退出监视
	q.mu.Lock()
	tk2.State = StateDone
	q.mu.Unlock()
	done := make(chan struct{})
	go func() { q.watchStall(2, cancel2); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("终态任务应立即退出监视")
	}
}
