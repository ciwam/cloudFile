// rateLimiter 的单元测试：间隔正确性、并发吞吐上限、ctx 取消时隙回退。
package webdav

import (
	"context"
	"sync"
	"testing"
	"time"
)

func TestRateLimiterSpacing(t *testing.T) {
	orig := ReqInterval
	ReqInterval = 20 * time.Millisecond
	t.Cleanup(func() { ReqInterval = orig })

	r := &rateLimiter{}
	ctx := context.Background()
	t0 := time.Now()
	const n = 5
	for i := 0; i < n; i++ {
		if err := r.wait(ctx); err != nil {
			t.Fatal(err)
		}
	}
	elapsed := time.Since(t0)
	// n 个请求，首个立即可发，之后每 (n-1)*interval
	want := time.Duration(n-1) * ReqInterval
	if elapsed < want {
		t.Fatalf("限速未生效: %v < %v", elapsed, want)
	}
	if elapsed > want+50*time.Millisecond {
		t.Fatalf("限速过慢: %v > %v+50ms", elapsed, want)
	}
}

func TestRateLimiterZero(t *testing.T) {
	ReqInterval = 0
	r := &rateLimiter{}
	t0 := time.Now()
	for i := 0; i < 100; i++ {
		if err := r.wait(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if time.Since(t0) > 10*time.Millisecond {
		t.Fatal("interval=0 应不限速")
	}
}

func TestRateLimiterCancel(t *testing.T) {
	orig := ReqInterval
	ReqInterval = 50 * time.Millisecond
	t.Cleanup(func() { ReqInterval = orig })

	r := &rateLimiter{}
	// 占掉第一个时隙后 next 在 50ms 后
	if err := r.wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	// 取消的等待不应留空档：取消后立刻再等，拿到的应是原时隙
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(10 * time.Millisecond)
		cancel()
	}()
	if err := r.wait(ctx); err == nil {
		t.Fatal("已取消的等待应返回 ctx.Err")
	}
	// 回退后 next 应仍在 ~50ms 处：再等一次，总耗时应 < 100ms
	t0 := time.Now()
	if err := r.wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	if el := time.Since(t0); el > 100*time.Millisecond {
		t.Fatalf("取消未回退时隙，多等了: %v", el)
	}
}

func TestRateLimiterConcurrent(t *testing.T) {
	orig := ReqInterval
	ReqInterval = 5 * time.Millisecond
	t.Cleanup(func() { ReqInterval = orig })

	r := &rateLimiter{}
	const n = 20
	var wg sync.WaitGroup
	t0 := time.Now()
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := r.wait(context.Background()); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	elapsed := time.Since(t0)
	// 并发 20 路，全部过闸至少 (n-1)*interval
	if min := time.Duration(n-1) * ReqInterval; elapsed < min {
		t.Fatalf("并发限速未生效: %v < %v", elapsed, min)
	}
}
