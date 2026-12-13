// Package main 是 M1 验收测试：对真实 123 网盘跑 WebDAV 后端全流程。
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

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

func main() {
	loadEnv(".env.local")
	base := os.Getenv("WEBDAV_123_URL")
	user := os.Getenv("WEBDAV_123_USERNAME")
	pwd := os.Getenv("WEBDAV_123_PASSWORD")
	if base == "" || user == "" || pwd == "" {
		fmt.Println("缺少 .env.local 配置（WEBDAV_123_URL/USERNAME/PASSWORD）")
		os.Exit(1)
	}

	fs := webdav.New(webdav.Config{BaseURL: base, Username: user, Password: pwd})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	root := fmt.Sprintf("cloudFile-test/m1-%d", time.Now().Unix())

	// 1. Stat 根
	_, err := fs.Stat(ctx, ".")
	check("Stat 根目录", err)

	// 2. MkdirAll 嵌套目录
	check("MkdirAll a/b/c", fs.MkdirAll(ctx, root+"/a/b/c"))

	// 3. List 列目录（123 盘目录写入有 ~1-2s 最终一致性窗口，轮询等待出现）
	var items []vfs.Info
	listOk := false
	for i := 0; i < 10; i++ {
		items, err = fs.List(ctx, root)
		if err == nil && len(items) == 1 && items[0].IsDir {
			listOk = true
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	check("List 返回 1 个目录（等待一致性窗口）", errOr(listOk, fmt.Sprintf("items=%d err=%v", len(items), err)))

	// 4. Put 上传 + 冲突策略
	content := []byte("hello 123pan webdav from cloudFile M1 test")
	info, err := fs.Put(ctx, root+"/a/hello.txt", bytes.NewReader(content), int64(len(content)), vfs.ConflictFail)
	check("Put 上传 hello.txt", err)
	if err == nil {
		check("Put 返回 ETag", errOr(info != nil && info.ETag != "", fmt.Sprintf("etag=%v", info != nil && info.ETag != "")))
	}

	// 5. ConflictFail 重复上传应报 ErrExist
	_, err = fs.Put(ctx, root+"/a/hello.txt", bytes.NewReader(content), int64(len(content)), vfs.ConflictFail)
	check("ConflictFail 报 ErrExist", errOr(errIs(err, vfs.ErrExist), fmt.Sprintf("err=%v", err)))

	// 6. ConflictRename 自动改名
	info2, err := fs.Put(ctx, root+"/a/hello.txt", bytes.NewReader([]byte("second")), 6, vfs.ConflictRename)
	check("ConflictRename 生成 hello(1).txt", errOr(err == nil && info2 != nil && strings.Contains(info2.Path, "hello(1).txt"), fmt.Sprintf("path=%v", info2 != nil && info2.Path != "")))

	// 7. ConflictSkip 静默跳过
	info3, err := fs.Put(ctx, root+"/a/hello.txt", bytes.NewReader([]byte("skip")), 4, vfs.ConflictSkip)
	check("ConflictSkip 返回 nil info", errOr(err == nil && info3 == nil, fmt.Sprintf("info=%v err=%v", info3 != nil, err)))

	// 7b. ConflictOverwrite 覆盖上传（If-Match 条件写 + ETag 回读校验路径）：
	// 覆盖后回读内容必须是新内容；ETag 必须变化（未变说明覆盖未生效）
	time.Sleep(2 * time.Second) // 过一致性窗口再取稳定 ETag
	before, err := fs.Stat(ctx, root+"/a/hello.txt")
	if err != nil {
		check("Overwrite 前取 ETag", err)
	} else {
		newContent := []byte("overwritten content v2")
		infoOw, err := fs.Put(ctx, root+"/a/hello.txt", bytes.NewReader(newContent), int64(len(newContent)), vfs.ConflictOverwrite)
		check("ConflictOverwrite 覆盖成功", errOr(err == nil && infoOw != nil, fmt.Sprintf("err=%v", err)))
		if err == nil {
			check("Overwrite 后 ETag 变化", errOr(before.ETag == "" || infoOw.ETag != before.ETag,
				fmt.Sprintf("before=%s after=%s", before.ETag, infoOw.ETag)))
			rc, err := fs.Open(ctx, root+"/a/hello.txt")
			if err != nil {
				check("Overwrite 后回读", err)
			} else {
				got, readErr := io.ReadAll(rc)
				rc.Close()
				check("Overwrite 后回读", readErr)
				check("Overwrite 内容为新值", errOr(bytes.Equal(got, newContent), fmt.Sprintf("got %q", got)))
			}
		}
	}

	// 8. Open 下载回读（若已跑 Overwrite 用例则内容为 v2）
	rc, err := fs.Open(ctx, root+"/a/hello.txt")
	if err != nil {
		check("Open 下载", err)
	} else {
		got, readErr := io.ReadAll(rc)
		rc.Close()
		check("Open 下载", readErr)
		check("下载内容一致", errOr(bytes.Equal(got, content) || bytes.Equal(got, []byte("overwritten content v2")), fmt.Sprintf("got %q", got)))
	}

	// 9. Put 大小校验（本地声明的 size 与内容不符时……此处只验证正常路径 size 匹配已在 info 中体现）

	// 10. Stat 单文件（Overwrite 后内容为 v2）
	st, err := fs.Stat(ctx, root+"/a/hello.txt")
	check("Stat 文件", errOr(err == nil && st != nil && st.Size == int64(len([]byte("overwritten content v2"))), fmt.Sprintf("size=%v", st != nil && st.Size > 0)))

	// 11. Rename
	check("Rename hello.txt -> moved.txt", fs.Rename(ctx, root+"/a/hello.txt", root+"/a/moved.txt"))
	_, err = fs.Stat(ctx, root+"/a/moved.txt")
	check("Rename 后新路径存在", err)
	// 123 盘实测：写入/重命名后有最长 ~2s 的最终一致性窗口（旧路径 STAT 仍 207）。
	// 写穿缓存的正确性不依赖 Stat 立即失效，测试轮询等待窗口过后再验证。
	waitGone := false
	for i := 0; i < 12; i++ {
		_, err = fs.Stat(ctx, root+"/a/hello.txt")
		if errIs(err, vfs.ErrNotExist) {
			waitGone = true
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	check("Rename 后旧路径 ErrNotExist（等待一致性窗口）", errOr(waitGone, fmt.Sprintf("err=%v", err)))

	// 12. Rename 到已存在路径应 ErrExist
	check("Rename 到已存在报 ErrExist", errOr(errIs(fs.Rename(ctx, root+"/a/moved.txt", root+"/a/moved.txt"), vfs.ErrExist), "期望 ErrExist"))

	// 123 盘实测：DELETE/重命名后有最长 ~2s 的最终一致性窗口（旧路径 STAT 仍 207）。
	// 写穿缓存的正确性不依赖 Stat 立即失效，故测试等待窗口过后再验证。
	time.Sleep(3 * time.Second)

	// 13. Walk 全树
	var walked []string
	err = fs.Walk(ctx, root, func(i vfs.Info) error {
		walked = append(walked, i.Path)
		return nil
	})
	check("Walk 全树", err)
	if err == nil {
		hasMoved, hasC := false, false
		for _, p := range walked {
			if strings.HasSuffix(p, "moved.txt") {
				hasMoved = true
			}
			if strings.HasSuffix(p, "c") {
				hasC = true
			}
		}
		check("Walk 含深层文件与目录", errOr(hasMoved && hasC, fmt.Sprintf("n=%d moved=%v c=%v", len(walked), hasMoved, hasC)))
	}

	// 14. Delete 文件
	check("Delete moved.txt", fs.Delete(ctx, root+"/a/moved.txt"))
	waitGone = false
	for i := 0; i < 12; i++ {
		_, err = fs.Stat(ctx, root+"/a/moved.txt")
		if errIs(err, vfs.ErrNotExist) {
			waitGone = true
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	check("Delete 后 ErrNotExist（等待一致性窗口）", errOr(waitGone, fmt.Sprintf("err=%v", err)))

	// 15. 大文件上传（5MB 随机数据，验证流式与校验）
	big := make([]byte, 5<<20)
	rand.Read(big)
	binfo, err := fs.Put(ctx, root+"/big.bin", bytes.NewReader(big), int64(len(big)), vfs.ConflictFail)
	check("Put 5MB 大文件", err)
	if err == nil && binfo != nil {
		check("5MB 大小校验", errOr(binfo.Size == int64(len(big)), fmt.Sprintf("size=%d", binfo.Size)))
	}

	// 16. 清理
	check("Delete 测试目录", fs.Delete(ctx, "cloudFile-test"))

	fmt.Printf("\n结果: %d 通过, %d 失败\n", pass, fail)
	if fail > 0 {
		os.Exit(1)
	}
}

func errOr(ok bool, detail string) error {
	if !ok {
		return fmt.Errorf("断言失败: %s", detail)
	}
	return nil
}

func errIs(err, target error) bool {
	if err == nil {
		return false
	}
	return err == target
}

func loadEnv(path string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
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
