package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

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

func main() {
	loadEnv(".env.local")
	fs := webdav.New(webdav.Config{BaseURL: os.Getenv("WEBDAV_123_URL"), Username: os.Getenv("WEBDAV_123_USERNAME"), Password: os.Getenv("WEBDAV_123_PASSWORD")})
	ctx := context.Background()

	// 串行重复 List 顶级目录 3 次，看条目数是否稳定（检验限流静默空响应）
	for _, dir := range []string{".", "dev", "work", "数据备份"} {
		counts := []int{}
		for i := 0; i < 3; i++ {
			items, err := fs.List(ctx, dir)
			if err != nil {
				fmt.Printf("%s: 第%d次 err=%v\n", dir, i+1, err)
				continue
			}
			counts = append(counts, len(items))
		}
		fmt.Printf("%s: 三次条目数 %v\n", dir, counts)
	}

	// 并发重复 List 同一目录 16 路，对比串行结果
	t0 := time.Now()
	type res struct {
		n   int
		err error
	}
	ch := make(chan res, 16)
	for i := 0; i < 16; i++ {
		go func() {
			items, err := fs.List(ctx, "dev")
			ch <- res{len(items), err}
		}()
	}
	concCounts := []int{}
	for i := 0; i < 16; i++ {
		r := <-ch
		if r.err != nil {
			fmt.Printf("并发 List err=%v\n", r.err)
			continue
		}
		concCounts = append(concCounts, r.n)
	}
	fmt.Printf("并发16 List(dev): 条目数分布=%v 耗时=%s\n", concCounts, time.Since(t0).Round(time.Second))
}
