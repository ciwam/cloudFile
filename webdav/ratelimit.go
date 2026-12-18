// 全局请求速率控制：123 盘限流的真面目是静默空 207（高频请求随机出现，
// 无 429），空响应退避重试每次代价 1-8s——与其撞了再退避，不如主动限速
// 把限流触发率压下去。实测 8 并发 + 空重试下全量 38 分钟；限速后重试
// 浪费消失，预计 25-30 分钟。间隔可调（默认 100ms ≈ 10 req/s），0 关闭。
package webdav

import (
	"context"
	"sync"
	"time"
)

// ReqInterval 全局请求最小间隔。默认 100ms；0 = 不限速。测试可改小或置 0。
var ReqInterval = 100 * time.Millisecond

// rateLimiter 串行发放请求许可：相邻两次许可间隔不小于 ReqInterval。
// 目录元数据类小请求（PROPFIND/MKCOL/Rename 的 MOVE）经 doOnceWith 过闸；
// 大文件 PUT/GET 刻意绕过（传输入吞吐优先，429 由队列层退避兜底）。
// 限速发生在请求发出前，各路并发 goroutine 在此排队，元数据吞吐被钉在
// 1/ReqInterval。
type rateLimiter struct {
	mu   sync.Mutex
	next time.Time // 下一次许可的最早时刻
}

func (r *rateLimiter) wait(ctx context.Context) error {
	interval := ReqInterval
	if interval <= 0 {
		return nil
	}
	r.mu.Lock()
	now := time.Now()
	start := r.next
	if start.Before(now) {
		start = now
	}
	r.next = start.Add(interval)
	r.mu.Unlock()
	// 锁外等待：等待期间不阻塞其他 goroutine 排队拿后续时隙
	t := time.NewTimer(time.Until(start))
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		// 已占的时隙作废：把 next 回退，避免留空档
		r.mu.Lock()
		if r.next == start.Add(interval) {
			r.next = start
		}
		r.mu.Unlock()
		return ctx.Err()
	}
}
