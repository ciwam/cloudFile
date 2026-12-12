// Package main M5 验收：腾空间闭环——批次上传"全部成功才删本地"语义、回迁。
package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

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
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	q := transfer.NewQueue()
	q.SetFS(fs)

	root := fmt.Sprintf("m5-%d", time.Now().Unix())
	defer fs.Delete(ctx, root)

	dir, _ := os.MkdirTemp("", "cf-m5-*")
	defer os.RemoveAll(dir)

	// 场景 A：批次全成功 → 本地全删
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte("aaa"), 0o644)
	os.WriteFile(filepath.Join(dir, "b.txt"), []byte("bbb"), 0o644)
	batch := q.NextBatchID()
	var callbacks []int
	q.SetBatchCompletion(batch, func(failed int) { callbacks = append(callbacks, failed) })
	q.EnqueueUploadBatch(filepath.Join(dir, "a.txt"), root+"/a.txt", 3, vfs.ConflictFail, true, batch)
	q.EnqueueUploadBatch(filepath.Join(dir, "b.txt"), root+"/b.txt", 3, vfs.ConflictFail, true, batch)
	// 等批次完成（回调触发）+ 废纸篓删除确认
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		if len(callbacks) > 0 {
			// 再给删除留 15s
			time.Sleep(15 * time.Second)
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	check("批次回调触发", len(callbacks) > 0, "无回调")
	if len(callbacks) > 0 {
		check("批次全成功 failed=0", callbacks[0] == 0, fmt.Sprintf("callbacks=%v", callbacks))
	}
	_, err1 := os.Stat(filepath.Join(dir, "a.txt"))
	_, err2 := os.Stat(filepath.Join(dir, "b.txt"))
	check("全成功后本地 a.txt 已删", os.IsNotExist(err1), fmt.Sprintf("err=%v", err1))
	check("全成功后本地 b.txt 已删", os.IsNotExist(err2), fmt.Sprintf("err=%v", err2))
	time.Sleep(2 * time.Second)
	st, err := fs.Stat(ctx, root+"/a.txt")
	check("云端 a.txt 存在", err == nil && st.Size == 3, fmt.Sprintf("err=%v", err))

	// 场景 B：批次有失败（目标已存在且 ConflictFail）→ 本地全保留
	os.WriteFile(filepath.Join(dir, "c.txt"), []byte("ccc"), 0o644)
	os.WriteFile(filepath.Join(dir, "d.txt"), []byte("ddd"), 0o644)
	// 先占位让 d.txt 上传失败
	if _, err := fs.Put(ctx, root+"/d.txt", bytes.NewReader([]byte("exists")), 6, vfs.ConflictFail); err != nil {
		check("预置云端冲突文件", false, err.Error())
	}
	batch2 := q.NextBatchID()
	callbacks = nil
	q.SetBatchCompletion(batch2, func(failed int) { callbacks = append(callbacks, failed) })
	q.EnqueueUploadBatch(filepath.Join(dir, "c.txt"), root+"/c.txt", 3, vfs.ConflictFail, true, batch2)
	q.EnqueueUploadBatch(filepath.Join(dir, "d.txt"), root+"/d.txt", 3, vfs.ConflictFail, true, batch2)
	deadline = time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		if len(callbacks) > 0 {
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	check("失败批次回调触发", len(callbacks) > 0, "无回调")
	if len(callbacks) > 0 {
		check("失败批次 failed>=1", callbacks[0] >= 1, fmt.Sprintf("callbacks=%v", callbacks))
	}
	_, err1 = os.Stat(filepath.Join(dir, "c.txt"))
	_, err2 = os.Stat(filepath.Join(dir, "d.txt"))
	check("失败批次本地 c.txt 保留", err1 == nil, fmt.Sprintf("err=%v", err1))
	check("失败批次本地 d.txt 保留", err2 == nil, fmt.Sprintf("err=%v", err2))

	// 场景 C：回迁——下载 root 回本地
	migDir, _ := os.MkdirTemp("", "cf-m5-mig-*")
	defer os.RemoveAll(migDir)
	q.EnqueueDownload(root+"/a.txt", filepath.Join(migDir, "a.txt"), 3)
	deadline = time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		allDone := true
		for _, t := range q.Tasks() {
			if t.Kind == "download" && t.State != transfer.StateDone && t.State != transfer.StateFailed {
				allDone = false
			}
		}
		if allDone {
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	got, err := os.ReadFile(filepath.Join(migDir, "a.txt"))
	check("回迁内容一致", err == nil && string(got) == "aaa", fmt.Sprintf("got=%q err=%v", got, err))

	// 删云端副本
	check("回迁后删云端副本", fs.Delete(ctx, root+"/a.txt") == nil, "delete err")

	fmt.Printf("\n结果: %d 通过, %d 失败\n", pass, fail)
	if fail > 0 {
		os.Exit(1)
	}
}
