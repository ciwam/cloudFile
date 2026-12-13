// MCP 令牌持久化的单元测试：首次生成、跨启动复用、损坏文件重生成、
// RotateAndApply 轮换后旧会话失效新令牌生效。
package mcp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// TokenPath 依赖 UserCacheDir（测试进程共享，无法隔离到 t.TempDir）——
// 这里直接测文件读写语义，轮换用真实路径（值随机，不冲突）。

func TestEnsureTokenStable(t *testing.T) {
	tok1, err := ensureToken()
	if err != nil {
		t.Fatal(err)
	}
	if len(tok1) != 48 {
		t.Fatalf("令牌应为 48 位 hex, got %d", len(tok1))
	}
	tok2, err := ensureToken()
	if err != nil {
		t.Fatal(err)
	}
	if tok1 != tok2 {
		t.Fatal("ensureToken 应复用已持久化的令牌")
	}
	// 文件内容与令牌一致
	b, _ := os.ReadFile(TokenPath())
	if strings.TrimSpace(string(b)) != tok1 {
		t.Fatal("落盘内容应与令牌一致")
	}
}

func TestLoadTokenCorrupt(t *testing.T) {
	// 破坏文件：loadToken 返回空，ensureToken 重新生成
	if err := os.WriteFile(TokenPath(), []byte("not-a-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	if loadToken() != "" {
		t.Fatal("损坏文件应返回空")
	}
	tok, err := ensureToken()
	if err != nil {
		t.Fatal(err)
	}
	if len(tok) != 48 {
		t.Fatalf("损坏后应重新生成, got %q", tok)
	}
}

func TestRotateAndApplyInvalidatesOldSession(t *testing.T) {
	s := &Server{}
	tok1, err := ensureToken()
	if err != nil {
		t.Fatal(err)
	}
	s.token = tok1
	s.sessions = map[string]bool{tok1: true}

	tok2, err := s.RotateAndApply()
	if err != nil {
		t.Fatal(err)
	}
	if tok2 == tok1 {
		t.Fatal("轮换后令牌应变化")
	}
	if s.Token() != tok2 {
		t.Fatal("轮换后 Token() 应返回新值")
	}
	if len(s.sessions) != 0 {
		t.Fatal("轮换后旧会话应全部失效")
	}
	// 落盘文件已更新
	if loadToken() != tok2 {
		t.Fatal("轮换后落盘应为新令牌")
	}
}

// TestOldTokenRejected 令牌轮换后，客户端带着旧 Mcp-Session-Id 请求应被拒。
func TestOldTokenRejected(t *testing.T) {
	s := &Server{sessions: map[string]bool{}}
	oldTok, _ := ensureToken()
	s.token = oldTok

	// 轮换
	newTok, _ := s.RotateAndApply()

	// 旧令牌请求 tools/list → invalid session
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	req := httptest.NewRequest("POST", "/mcp", strings.NewReader(body))
	req.Header.Set("Mcp-Session-Id", oldTok)
	rec := httptest.NewRecorder()
	s.handle(rec, req)
	var resp struct {
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("响应解析失败: %v", err)
	}
	if resp.Error == nil || resp.Error.Message != "invalid session" {
		t.Fatalf("旧令牌应被拒: %s", rec.Body.String())
	}

	// 新令牌请求 → 成功
	req2 := httptest.NewRequest("POST", "/mcp", strings.NewReader(body))
	req2.Header.Set("Mcp-Session-Id", newTok)
	rec2 := httptest.NewRecorder()
	s.handle(rec2, req2)
	if rec2.Body.String() == "" || strings.Contains(rec2.Body.String(), "invalid session") {
		t.Fatalf("新令牌应通过: %s", rec2.Body.String())
	}
	_ = http.StatusOK
}

// TestOriginAllowed Origin 校验：host 恰为 127.0.0.1/localhost/::1 才放行，
// 前缀相似域名（localhost.evil.com）与任意远程 host 拒绝。
func TestOriginAllowed(t *testing.T) {
	allowed := []string{
		"http://127.0.0.1:27879",
		"http://localhost:27879",
		"http://localhost",
		"http://127.0.0.1",
		"http://[::1]:27879",
	}
	for _, o := range allowed {
		if !originAllowed(o) {
			t.Errorf("%s 应放行", o)
		}
	}
	denied := []string{
		"http://localhost.evil.com",   // 前缀绕过尝试
		"http://127.0.0.1.evil.com",   // 同上
		"https://localhost:27879",     // scheme 不符
		"http://example.com",          // 远程
		"file://localhost",            // scheme 不符
		"http://localhost:27879/path", // host 仍对，path 无所谓——放行类
		"not a url",
	}
	for _, o := range denied {
		if o == "http://localhost:27879/path" {
			continue // path 不影响 host 判定，应放行
		}
		if originAllowed(o) {
			t.Errorf("%s 应拒绝", o)
		}
	}
}
