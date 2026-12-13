// Safego panic 兜底的单元测试：后台 goroutine panic 不崩测试进程且留日志。
package app

import (
	"strings"
	"testing"
	"time"
)

func TestSafegoRecovers(t *testing.T) {
	a := &App{}
	activeApp.Store(a) // logf 写入实例环形缓冲

	a.Safego("test-panic", func() {
		var m map[string]int
		m["boom"] = 1 // nil map 写入 panic
	})
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		a.mu.Lock()
		joined := strings.Join(a.logLines, "\n")
		a.mu.Unlock()
		if strings.Contains(joined, "test-panic goroutine panic") {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("未捕获到 panic 日志, got %v", a.logLines)
}

func TestSafegoNormalRun(t *testing.T) {
	a := &App{}
	called := make(chan bool, 1)
	a.Safego("test-ok", func() { called <- true })
	select {
	case <-called:
	case <-time.After(2 * time.Second):
		t.Fatal("正常函数未被调用")
	}
}
