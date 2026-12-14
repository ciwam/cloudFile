// indextest 全量索引计时工具：走与应用相同的链路（webdav FS → Walk 收集
// → cache.SyncAll），统计耗时与条目数，用于真实网盘的索引性能验证。
// 用法：go run ./cmd/indextest [-db 路径] [-verify] [-conc N]
// 凭据从 .env.local 读取（WEBDAV_123_URL/USERNAME/PASSWORD）。
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/wangs/cloudFile/cache"
	"github.com/wangs/cloudFile/vfs"
	"github.com/wangs/cloudFile/webdav"
)

func loadEnv(path string) {
	data, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintln(os.Stderr, "读 .env.local 失败:", err)
		os.Exit(1)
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

func main() {
	dbPath := flag.String("db", "", "缓存库路径（默认临时目录，测完删除）")
	verify := flag.Bool("verify", false, "索引完成后与第二次遍历比对验证数据")
	conc := flag.Int("conc", 8, "逐层遍历并发数")
	incr := flag.Bool("incr", false, "全量后再跑一次增量校验，对比耗时与结果")
	rate := flag.Int("rate", 0, "全局请求最小间隔毫秒数（0 用 webdav 默认；-1 关闭限速）")
	flag.Parse()

	if *rate == -1 {
		webdav.ReqInterval = 0
	} else if *rate > 0 {
		webdav.ReqInterval = time.Duration(*rate) * time.Millisecond
	}

	loadEnv(".env.local")
	server := os.Getenv("WEBDAV_123_URL")
	user := os.Getenv("WEBDAV_123_USERNAME")
	pwd := os.Getenv("WEBDAV_123_PASSWORD")
	if server == "" || user == "" || pwd == "" {
		fmt.Fprintln(os.Stderr, "缺少 WEBDAV_123_URL/USERNAME/PASSWORD")
		os.Exit(1)
	}

	if *dbPath == "" {
		*dbPath = filepath.Join(os.TempDir(), fmt.Sprintf("cf-indextest-%d.db", time.Now().UnixNano()%1e9))
	}
	store, err := cache.Open(*dbPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "打开缓存库失败:", err)
		os.Exit(1)
	}
	defer func() {
		store.Close()
		if *dbPath != "" && strings.HasPrefix(filepath.Base(*dbPath), "cf-indextest") {
			os.Remove(*dbPath)
		}
	}()

	fs := webdav.New(webdav.Config{BaseURL: server, Username: user, Password: pwd})
	webdav.WalkConcurrency = *conc
	ctx := context.Background()

	fmt.Printf("=== 全量索引测试 server=%s conc=%d ===\n", server, *conc)
	t0 := time.Now()
	var items []vfs.Info
	err = fs.Walk(ctx, ".", func(i vfs.Info) error {
		items = append(items, i)
		if len(items)%10000 == 0 {
			fmt.Printf("  [%s] 已检索 %d\n", time.Since(t0).Round(time.Second), len(items))
		}
		return nil
	})
	tWalk := time.Since(t0)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Walk 失败: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("Walk 完成: %d 条目 耗时=%s\n", len(items), tWalk.Round(time.Millisecond))

	t1 := time.Now()
	if err := store.SyncAll(ctx, items, nil); err != nil {
		fmt.Fprintf(os.Stderr, "SyncAll 失败: %v\n", err)
		os.Exit(1)
	}
	n, _ := store.Count(ctx)
	fmt.Printf("SyncAll 完成: 库内 %d 条目 耗时=%s\n", n, time.Since(t1).Round(time.Millisecond))
	fmt.Printf("总耗时=%s\n", time.Since(t0).Round(time.Millisecond))

	if *verify {
		fmt.Println("--- 第二次遍历比对 ---")
		t2 := time.Now()
		var again []vfs.Info
		err = fs.Walk(ctx, ".", func(i vfs.Info) error {
			again = append(again, i)
			return nil
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "第二次 Walk 失败: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("第二次 Walk: %d 条目 耗时=%s\n", len(again), time.Since(t2).Round(time.Millisecond))
		key := func(i vfs.Info) string { return i.Path }
		sort.Slice(items, func(a, b int) bool { return key(items[a]) < key(items[b]) })
		sort.Slice(again, func(a, b int) bool { return key(again[a]) < key(again[b]) })
		same := len(items) == len(again)
		if same {
			for i := range items {
				if key(items[i]) != key(again[i]) || items[i].Size != again[i].Size || items[i].IsDir != again[i].IsDir {
					fmt.Printf("  差异 @%d: %+v vs %+v\n", i, items[i], again[i])
					same = false
					if i > 5 {
						break
					}
				}
			}
		}
		if same {
			fmt.Println("两次遍历结果一致 ✓")
		} else {
			fmt.Println("两次遍历存在差异（云端可能在变化，或遍历不稳定）")
		}
		// 抽样打印 5 条
		rnd := time.Now().UnixNano()
		for i := 0; i < 5 && len(items) > 0; i++ {
			it := items[(rnd>>uint(i*7))%int64(len(items))]
			b, _ := json.Marshal(it)
			fmt.Printf("  样例: %s\n", b)
		}
	}
	if *incr {
		fmt.Println("--- 增量校验（全量库上） ---")
		// 连跑 2 次增量：第 1 次验证与全量一致，第 2 次应为纯跳过（稳态耗时）
		for i := 1; i <= 2; i++ {
			ti := time.Now()
			res, err := store.IncrementalSync(ctx, fs, ".", nil)
			if err != nil {
				fmt.Fprintf(os.Stderr, "增量校验 %d 失败: %v\n", i, err)
				os.Exit(1)
			}
			n, _ := store.Count(ctx)
			fmt.Printf("增量 %d: 耗时=%s 扫描=%d 跳过=%d +%d -%d 库内=%d\n",
				i, time.Since(ti).Round(time.Millisecond), res.Scanned, res.Skipped, res.Added, res.Removed, n)
		}
		fmt.Println("--- 增量结果与全量比对 ---")
		var again []vfs.Info
		t3 := time.Now()
		err = fs.Walk(ctx, ".", func(i vfs.Info) error {
			again = append(again, i)
			return nil
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "比对 Walk 失败: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("比对 Walk: %d 条目 耗时=%s\n", len(again), time.Since(t3).Round(time.Millisecond))
		// 库内导出
		rows, err := store.DumpAll()
		if err != nil {
			fmt.Fprintf(os.Stderr, "DumpAll 失败: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("库内行数=%d（Walk %d，差 %d：比对 Walk 与增量间云端可能仍在变化）\n",
			len(rows), len(again), len(rows)-len(again))
	}
	fmt.Printf("GOMAXPROCS=%d runtime=%s\n", runtime.GOMAXPROCS(0), runtime.Version())
}
