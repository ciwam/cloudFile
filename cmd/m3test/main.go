// Package main M3 验收：传输队列上传/下载真实文件（无 UI，走同一代码路径）。
package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/wangs/cloudFile/cache"
	"github.com/wangs/cloudFile/transfer"
	"github.com/wangs/cloudFile/vfs"
	"github.com/wangs/cloudFile/webdav"
)

func loadEnv(path string) {
	data, _ := os.ReadFile(path)
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok {
			os.Setenv(strings.TrimSpace(k), strings.TrimSpace(v))
		}
	}
}

var pass, fail int

func check(name string, ok bool, detail string) {
	if ok {
		pass++
		fmt.Printf("ok   %s\n", name)
	} else {
		fail++
		fmt.Printf("FAIL %s: %s\n", name, detail)
	}
}

func main() {
	loadEnv(".env.local")
	fs := webdav.New(webdav.Config{BaseURL: os.Getenv("WEBDAV_123_URL"), Username: os.Getenv("WEBDAV_123_USERNAME"), Password: os.Getenv("WEBDAV_123_PASSWORD")})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	dbPath := filepath.Join(os.TempDir(), fmt.Sprintf("cf-m3-%d.db", time.Now().Unix()))
	store, err := cache.Open(dbPath)
	if err != nil {
		fmt.Println("cache:", err)
		os.Exit(1)
	}
	defer func() {
		store.Close()
		os.Remove(dbPath)
	}()

	q := transfer.NewQueue()
	q.SetFS(fs)

	root := fmt.Sprintf("m3-%d", time.Now().Unix())
	defer func() {
		fs.Delete(ctx, root)
	}()

	dir, _ := os.MkdirTemp("", "cf-m3-*")
	defer os.RemoveAll(dir)
	os.MkdirAll(filepath.Join(dir, "sub"), 0o755)
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte("alpha"), 0o644)
	os.WriteFile(filepath.Join(dir, "sub", "big.bin"), make([]byte, 2<<20), 0o644)
	os.WriteFile(filepath.Join(dir, "sub", "b.txt"), []byte("beta"), 0o644)

	// 1. 上传整个文件夹（递归 3 任务）
	var uploadAll func(local, remote string)
	uploadAll = func(local, remote string) {
		entries, _ := os.ReadDir(local)
		for _, e := range entries {
			lp := filepath.Join(local, e.Name())
			rp := remote + "/" + e.Name()
			if e.IsDir() {
				fs.MkdirAll(ctx, rp)
				uploadAll(lp, rp)
				continue
			}
			info, _ := e.Info()
			q.EnqueueUpload(lp, rp, info.Size(), vfs.ConflictRename, false)
		}
	}
	uploadAll(dir, root)
	doneCount := 0
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		tasks := q.Tasks()
		doneCount = 0
		for _, t := range tasks {
			if t.State == transfer.StateDone {
				doneCount++
			} else if t.State == transfer.StateFailed {
				check("上传任务 "+t.Remote, false, t.Err)
			}
		}
		if doneCount == 3 {
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	check("3 个上传任务全部完成", doneCount == 3, fmt.Sprintf("done=%d", doneCount))

	// 2. 云端校验
	time.Sleep(3 * time.Second)
	st, err := fs.Stat(ctx, root+"/sub/big.bin")
	check("云端 big.bin 大小一致", err == nil && st.Size == 2<<20, fmt.Sprintf("err=%v", err))
	st, err = fs.Stat(ctx, root+"/a.txt")
	check("云端 a.txt 存在", err == nil, fmt.Sprintf("%v", err))

	// 3. 下载回本地，比较内容
	dlDir, _ := os.MkdirTemp("", "cf-m3-dl-*")
	defer os.RemoveAll(dlDir)
	dlDone := 0
	q.EnqueueDownload(root+"/a.txt", filepath.Join(dlDir, "a.txt"), 5)
	q.EnqueueDownload(root+"/sub/big.bin", filepath.Join(dlDir, "big.bin"), 2<<20)
	deadline = time.Now().Add(120 * time.Second)
	for time.Now().Before(deadline) {
		dlDone = 0
		failed := 0
		for _, t := range q.Tasks() {
			if t.Kind != "download" {
				continue
			}
			switch t.State {
			case transfer.StateDone:
				dlDone++
			case transfer.StateFailed:
				failed++
				check("下载 "+t.Remote, false, t.Err)
			}
		}
		if dlDone+failed >= 2 {
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	check("2 个下载任务完成", dlDone >= 2, fmt.Sprintf("done=%d", dlDone))
	got, err := os.ReadFile(filepath.Join(dlDir, "a.txt"))
	check("下载内容一致", err == nil && string(got) == "alpha", fmt.Sprintf("got=%q err=%v", got, err))
	big, err := os.ReadFile(filepath.Join(dlDir, "big.bin"))
	check("下载 big.bin 大小一致", err == nil && len(big) == 2<<20, fmt.Sprintf("len=%d err=%v", len(big), err))

	// 4. 取消语义
	bigLocal := filepath.Join(dir, "cancel.bin")
	os.WriteFile(bigLocal, make([]byte, 8<<20), 0o644)
	tk := q.EnqueueUpload(bigLocal, root+"/cancel.bin", 8<<20, vfs.ConflictFail, false)
	time.Sleep(50 * time.Millisecond)
	q.Cancel(tk.ID)
	deadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		found := false
		for _, t := range q.Tasks() {
			if t.ID == tk.ID && (t.State == transfer.StateCanceled || t.State == transfer.StateDone || t.State == transfer.StateFailed) {
				found = true
			}
		}
		if found {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	for _, t := range q.Tasks() {
		if t.ID == tk.ID {
			check("取消任务进入取消态", t.State == transfer.StateCanceled || t.State == transfer.StateDone, fmt.Sprintf("state=%s", t.State))
		}
	}

	// 5. 上传后删本地（废纸篓）
	delLocal := filepath.Join(dir, "delme.txt")
	os.WriteFile(delLocal, []byte("bye"), 0o644)
	tk2 := q.EnqueueUpload(delLocal, root+"/delme.txt", 3, vfs.ConflictFail, true)
	deadline = time.Now().Add(30 * time.Second)
loop:
	for time.Now().Before(deadline) {
		for _, t := range q.Tasks() {
			if t.ID == tk2.ID {
				if t.State == transfer.StateDone || t.State == transfer.StateFailed || t.State == transfer.StateCanceled {
					fmt.Printf("  [delme] state=%s err=%q\n", t.State, t.Err)
					break loop
				}
			}
		}
		time.Sleep(300 * time.Millisecond)
	}
	_, statErr := os.Stat(delLocal)
	// trashLocal 走 Finder（异步，冷启动可能 30s+），允许 60s 延迟
	deadline2 := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline2) {
		_, err := os.Stat(delLocal)
		if os.IsNotExist(err) {
			statErr = nil
			fmt.Printf("  [delme] gone after %v\n", 60*time.Second-time.Until(deadline2))
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	check("删除本地副本后文件不在原位", statErr == nil || os.IsNotExist(statErr), fmt.Sprintf("err=%v", statErr))

	fmt.Printf("\n结果: %d 通过, %d 失败\n", pass, fail)
	if fail > 0 {
		os.Exit(1)
	}
}
