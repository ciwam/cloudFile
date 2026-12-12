// 验证 URL 转义修复：文件名含 %、#、空格、中文时 CRUD 全链路正常。
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/wangs/cloudFile/webdav"
)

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

	const dir = "escape-test"
	names := []string{
		"100%进度.txt",
		"a#b#c.txt",
		"带 空格 的 名.txt",
		"中文名+plus&amp.txt",
		"50%off#1 (1).md",
	}
	must(fs.MkdirAll(ctx, dir))
	defer func() {
		if err := fs.Delete(ctx, dir); err != nil {
			fmt.Println("清理失败(手动删 escape-test):", err)
		} else {
			fmt.Println("已清理", dir)
		}
	}()

	for _, name := range names {
		vp := dir + "/" + name
		content := "content of " + name
		info, err := fs.Put(ctx, vp, strings.NewReader(content), int64(len(content)), "rename")
		if err != nil {
			fmt.Printf("FAIL Put %s: %v\n", name, err)
			os.Exit(1)
		}
		if info.Path != vp {
			fmt.Printf("FAIL Put %s: 返回路径 %s\n", name, info.Path)
			os.Exit(1)
		}
		rc, err := fs.Open(ctx, vp)
		if err != nil {
			fmt.Printf("FAIL Open %s: %v\n", name, err)
			os.Exit(1)
		}
		got, _ := io.ReadAll(rc)
		rc.Close()
		if string(got) != content {
			fmt.Printf("FAIL 回读不一致 %s: %q\n", name, got)
			os.Exit(1)
		}
		st, err := fs.Stat(ctx, vp)
		if err != nil || st.Size != int64(len(content)) {
			fmt.Printf("FAIL Stat %s: %v\n", name, err)
			os.Exit(1)
		}
		fmt.Printf("ok %s\n", name)
	}

	// Rename 特殊名
	must(fs.Rename(ctx, dir+"/a#b#c.txt", dir+"/100%off#2.md"))
	if _, err := fs.Stat(ctx, dir+"/100%off#2.md"); err != nil {
		fmt.Printf("FAIL Rename 后 Stat: %v\n", err)
		os.Exit(1)
	}
	fmt.Println("ok Rename 特殊名")

	// List 目录能看到全部
	items, err := fs.List(ctx, dir)
	must(err)
	if len(items) != len(names) {
		fmt.Printf("FAIL List %d 项, want %d: %v\n", len(items), len(names), items)
		os.Exit(1)
	}
	fmt.Println("ok List 全部可见")
	fmt.Println("\n结果: 全部通过")
}

func must(err error) {
	if err != nil {
		fmt.Println("FAIL:", err)
		os.Exit(1)
	}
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
