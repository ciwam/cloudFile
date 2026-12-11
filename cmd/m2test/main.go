// Package main 是 M2 验收测试：SQLite 缓存层对真实 123 网盘的索引、写穿、搜索。
package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/wangs/cloudFile/cache"
	"github.com/wangs/cloudFile/vfs"
	"github.com/wangs/cloudFile/webdav"
)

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

func main() {
	loadEnv(".env.local")
	fs := webdav.New(webdav.Config{
		BaseURL:  os.Getenv("WEBDAV_123_URL"),
		Username: os.Getenv("WEBDAV_123_USERNAME"),
		Password: os.Getenv("WEBDAV_123_PASSWORD"),
	})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	dbPath := filepath.Join(os.TempDir(), fmt.Sprintf("cf-m2-%d.db", time.Now().Unix()))
	defer os.Remove(dbPath)
	store, err := cache.Open(dbPath)
	if err != nil {
		fmt.Println("cache.Open:", err)
		os.Exit(1)
	}
	defer store.Close()

	root := fmt.Sprintf("m2-%d", time.Now().Unix())
	defer fs.Delete(ctx, root)

	// 云端建树：root/{docs/{a.txt,b.txt}, pics/c.jpg, top.txt}
	tree := map[string]string{
		root + "/docs/a.txt":  "aaa",
		root + "/docs/b.txt":  "bbbb",
		root + "/pics/c.jpg":  "ccc",
		root + "/top.txt":     "top",
	}
	// 123 盘 MkdirAll 依赖 Stat，目录层级刚建时有可见性延迟，逐层重试
	if err := fs.MkdirAll(ctx, root); err != nil {
		fmt.Println("建根目录失败:", err)
		os.Exit(1)
	}
	time.Sleep(2 * time.Second)
	for p, c := range tree {
		var err error
		for i := 0; i < 5; i++ {
			if _, err = fs.Put(ctx, p, bytes.NewReader([]byte(c)), int64(len(c)), vfs.ConflictFail); err == nil {
				break
			}
			time.Sleep(1 * time.Second)
		}
		if err != nil {
			fmt.Println("准备云端数据失败:", p, err)
			os.Exit(1)
		}
	}
	time.Sleep(3 * time.Second) // 等一致性窗口

	// 1. 全量索引（Walk 从根 "." 遍历整棵云端树，云端可能有其他目录，所以 Count 按含 root 前缀统计）
	err = store.Rebuild(ctx, fs, func(done int) {}, nil)
	check("Rebuild 全量索引", err == nil, fmt.Sprintf("%v", err))
	if err == nil {
		cnt, _ := store.Count(ctx)
		prefixed := 0
		all, _ := store.Search(ctx, "")
		for _, it := range all {
			if strings.HasPrefix(it.Path, root) {
				prefixed++
			}
		}
		// 树含 4 文件 + 3 目录(docs,pics,root)
		check("root 前缀条目 = 7", prefixed == 7 && cnt >= 7, fmt.Sprintf("prefixed=%d cnt=%d", prefixed, cnt))
	}

	// 2. 缓存 List 根
	items, ok, err := store.List(ctx, root)
	check("缓存 List 根目录 3 项（docs/pics/top.txt）", err == nil && ok && len(items) == 3, fmt.Sprintf("ok=%v n=%d err=%v", ok, len(items), err))

	// 3. 缓存 List 子目录
	sub, ok, err := store.List(ctx, root+"/docs")
	check("缓存 List docs 2 文件", err == nil && ok && len(sub) == 2, fmt.Sprintf("ok=%v n=%d err=%v", ok, len(sub), err))

	// 4. 写穿：上传新文件 → Put 缓存 → List 出现
	info, err := fs.Put(ctx, root+"/docs/new.txt", bytes.NewReader([]byte("new")), 3, vfs.ConflictFail)
	check("云端上传 new.txt", err == nil, fmt.Sprintf("%v", err))
	if err == nil {
		err = store.Put(ctx, *info)
		check("写穿 Put new.txt", err == nil, fmt.Sprintf("%v", err))
		sub, _, err := store.List(ctx, root+"/docs")
		check("写穿后缓存可见 new.txt", err == nil && len(sub) == 3, fmt.Sprintf("n=%d err=%v", len(sub), err))
	}

	// 5. 写穿删除：云端删 → 缓存 Delete → 列表消失
	err = fs.Delete(ctx, root+"/docs/new.txt")
	check("云端删除 new.txt", err == nil, fmt.Sprintf("%v", err))
	if err == nil {
		err = store.Delete(ctx, root+"/docs/new.txt")
		check("写穿 Delete", err == nil, fmt.Sprintf("%v", err))
		sub, _, _ := store.List(ctx, root+"/docs")
		check("写穿删除后缓存 2 项", len(sub) == 2, fmt.Sprintf("n=%d", len(sub)))
	}

	// 6. 写穿重命名（目录级联）：docs → documents
	err = fs.Rename(ctx, root+"/docs", root+"/documents")
	check("云端 Rename docs→documents", err == nil, fmt.Sprintf("%v", err))
	if err == nil {
		err = store.Rename(ctx, root+"/docs", root+"/documents")
		check("写穿 Rename", err == nil, fmt.Sprintf("%v", err))
		sub, ok, _ := store.List(ctx, root+"/documents")
		check("级联后 documents 下 2 文件", err == nil && ok && len(sub) == 2, fmt.Sprintf("ok=%v n=%d err=%v", ok, len(sub), err))
		sub, ok, _ = store.List(ctx, root+"/docs")
		check("旧路径缓存已无", ok == false || len(sub) == 0, fmt.Sprintf("ok=%v n=%d", ok, len(sub)))
	}

	// 7. 缓存搜索（Search("") 列全量，按名称过滤避免全树其他同名干扰）
	hits, err := store.Search(ctx, "b.txt")
	n := 0
	for _, h := range hits {
		if strings.HasPrefix(h.Path, root) && strings.HasSuffix(h.Path, "documents/b.txt") {
			n++
		}
	}
	check("搜索 b.txt 命中", err == nil && n == 1, fmt.Sprintf("n=%d err=%v", n, err))

	// 8. 校验对齐：云端 Walk(root) 的条目（path 相对 root）都能在缓存找到（加 root 前缀）
	time.Sleep(2 * time.Second)
	cloud := map[string]bool{}
	fs.Walk(ctx, root, func(i vfs.Info) error { cloud[i.Path] = true; return nil })
	missing := 0
	for p := range cloud {
		full := root + "/" + p
		items, _, _ := store.List(ctx, vfsParentForTest(full))
		found := false
		for _, it := range items {
			if it.Path == full {
				found = true
			}
		}
		if !found {
			missing++
		}
	}
	check("云端条目全部在缓存", missing == 0, fmt.Sprintf("missing=%d cloud=%d", missing, len(cloud)))

	fmt.Printf("\n结果: %d 通过, %d 失败\n", pass, fail)
	if fail > 0 {
		os.Exit(1)
	}
}

func vfsParentForTest(p string) string {
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[:i]
	}
	return "" // 缓存顶层 parent 存的是 ""
}
