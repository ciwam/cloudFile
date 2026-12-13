// 大文件验收测试（1GB 级）：上传流式、云端大小校验、下载校验、
// 队列层 CDN 截断重试路径。耗时较长（取决于带宽），不进常规 m1 验收。
// 需求口径为 10GB 级断网场景；断点续传已声明非目标，本测试验证 1GB 级
// 全流程与中断（ctx 取消）后的清理语义。
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/wangs/cloudFile/transfer"
	"github.com/wangs/cloudFile/vfs"
	"github.com/wangs/cloudFile/webdav"
)

var pass, fail int

func check(name string, err error) {
	if err != nil {
		fail++
		fmt.Printf("FAIL %s: %v\n", name, err)
	} else {
		pass++
		fmt.Printf("ok   %s\n", name)
	}
}

const size = 1 << 30 // 1 GiB

func main() {
	loadEnv(".env.local")
	base := os.Getenv("WEBDAV_123_URL")
	user := os.Getenv("WEBDAV_123_USERNAME")
	pwd := os.Getenv("WEBDAV_123_PASSWORD")
	if base == "" || user == "" || pwd == "" {
		fmt.Println("缺少 .env.local 配置")
		os.Exit(1)
	}
	fs := webdav.New(webdav.Config{BaseURL: base, Username: user, Password: pwd})
	ctx := context.Background()
	root := fmt.Sprintf("cloudfile-big-%d", time.Now().Unix())

	check("MkdirAll 测试目录", fs.MkdirAll(ctx, root))
	defer fs.Delete(ctx, root)

	// 1. 1GB 随机数据上传（流式，不整块驻内存：用 reader 包 4MB 块）
	fmt.Println("生成 1GB 随机数据…")
	data := make([]byte, 64<<20) // 64MB 随机种子块
	rand.Read(data)
	start := time.Now()
	upStart := start
	_, err := fs.Put(ctx, root+"/big.bin", io.LimitReader(cycle(data), size), size, vfs.ConflictFail)
	check("Put 1GB 上传", err)
	upCost := time.Since(upStart)
	fmt.Printf("     上传耗时 %s（%.1f MB/s）\n", upCost.Round(time.Second), float64(size>>20)/upCost.Seconds())
	if err != nil {
		fmt.Printf("\n结果: %d 通过, %d 失败\n", pass, fail)
		os.Exit(1)
	}

	// 2. 云端大小校验
	st, err := fs.Stat(ctx, root+"/big.bin")
	check("云端大小=1GB", errOr(err == nil && st.Size == size, fmt.Sprintf("size=%d err=%v", st.Size, err)))

	// 3. 队列层下载（走 CDN + 截断重试路径）+ 内容抽验
	q := transfer.NewQueue()
	q.SetFS(fs)
	q.SetConcurrency(1, 1)
	local := os.TempDir() + "/cloudfile-big-dl.bin"
	defer os.Remove(local)
	os.Remove(local)
	t := q.EnqueueDownload(root+"/big.bin", local, size)
	dlStart := time.Now()
	var done transfer.Task
	deadline := time.Now().Add(30 * time.Minute)
	for {
		found := false
		for _, tk := range q.Tasks() {
			if tk.ID == t.ID {
				found = true
				if tk.State == transfer.StateDone || tk.State == transfer.StateFailed || tk.State == transfer.StateCanceled {
					done = tk
				}
			}
		}
		if !found {
			fmt.Printf("     （任务 %d 记录不在队列中——可能已被清理）\n", t.ID)
			break
		}
		if done.ID != 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	dlCost := time.Since(dlStart)
	check("队列下载 1GB 完成", errOr(done.State == transfer.StateDone, fmt.Sprintf("state=%s err=%s", done.State, done.Err)))
	fmt.Printf("     下载耗时 %s（%.1f MB/s）\n", dlCost.Round(time.Second), float64(size>>20)/dlCost.Seconds())

	// 4. 内容抽验：首块、中块、尾块各比对 1MB
	fi, err := os.Stat(local)
	check("本地大小=1GB", errOr(err == nil && fi.Size() == size, fmt.Sprintf("size=%d", fi.Size())))
	if err == nil {
		f, oerr := os.Open(local)
		if oerr != nil {
			check("打开下载文件", oerr)
		} else {
			defer f.Close()
			for _, off := range []int64{0, size / 2, size - 4<<20} {
				want := block(data, off)
				got := make([]byte, len(want))
				if _, err := f.ReadAt(got, off); err != nil {
					check(fmt.Sprintf("抽验 @%dMB", off>>20), err)
					continue
				}
				check(fmt.Sprintf("内容抽验 @%dMB", off>>20), errOr(bytes.Equal(got, want), "不匹配"))
			}
		}
	}

	// 5. 中断语义：下载中途取消，本地半成品由队列清理（downloadOnce copyErr 分支）
	os.Remove(local)
	q2 := transfer.NewQueue()
	q2.SetFS(fs)
	q2.SetConcurrency(1, 1)
	t2 := q2.EnqueueDownload(root+"/big.bin", local, size)
	time.Sleep(2 * time.Second) // 让下载跑起来
	q2.Cancel(t2.ID)
	var d2 transfer.Task
	deadline2 := time.Now().Add(2 * time.Minute)
	for time.Now().Before(deadline2) {
		for _, tk := range q2.Tasks() {
			if tk.ID == t2.ID && (tk.State == transfer.StateDone || tk.State == transfer.StateFailed || tk.State == transfer.StateCanceled) {
				d2 = tk
			}
		}
		if d2.ID != 0 {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	check("取消进入 canceled", errOr(d2.State == transfer.StateCanceled, fmt.Sprintf("state=%s", d2.State)))
	_, statErr := os.Stat(local)
	check("取消后半成品已清理", errOr(os.IsNotExist(statErr), "半成品残留"))

	fmt.Printf("\n结果: %d 通过, %d 失败\n", pass, fail)
	if fail > 0 {
		os.Exit(1)
	}
}

// cycle 让 64MB 种子块可无限读。
func cycle(seed []byte) io.Reader {
	return &cycleReader{seed: seed}
}

type cycleReader struct {
	seed []byte
	pos  int
}

func (c *cycleReader) Read(p []byte) (int, error) {
	n := 0
	for n < len(p) {
		copied := copy(p[n:], c.seed[c.pos:])
		n += copied
		c.pos = (c.pos + copied) % len(c.seed)
	}
	return n, nil
}

func block(seed []byte, off int64) []byte {
	out := make([]byte, 1<<20)
	for i := range out {
		out[i] = seed[(int(off)+i)%len(seed)]
	}
	return out
}

func errOr(ok bool, detail string) error {
	if !ok {
		return fmt.Errorf("断言失败: %s", detail)
	}
	return nil
}

func loadEnv(path string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	for _, line := range bytes.Split(data, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 || bytes.HasPrefix(line, []byte("#")) {
			continue
		}
		if k, v, ok := bytes.Cut(line, []byte("=")); ok {
			os.Setenv(string(bytes.TrimSpace(k)), string(bytes.TrimSpace(v)))
		}
	}
}

var _ = vfs.ErrNotExist
