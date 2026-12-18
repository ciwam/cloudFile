// Package mcp 实现内置的 MCP（Model Context Protocol）服务端：
// Streamable HTTP 传输（POST /mcp，JSON-RPC 2.0），仅绑定 127.0.0.1，
// 校验 Origin 防 DNS rebinding，会话令牌每次启动新生成。
// AI 代理（Claude、Cursor 等）通过它安全地操作云端与本地文件。
package mcp

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// Server MCP 服务端。
type Server struct {
	mu       sync.Mutex
	enabled  bool
	port     int
	httpSrv  *http.Server
	sessions map[string]bool
	token    string // 本次启动的会话令牌

	// Handlers 由 app 层注入（读写真实数据）
	ListDir   func(path string) (any, error)
	GetInfo   func(path string) (any, error)
	Upload    func(remotePath string, localPath string) (any, error)
	Download  func(remotePath string, destPath string) (any, error)
	Delete    func(path string) (any, error)
	Mkdir     func(path string) (any, error)
	Search    func(query string) (any, error)
	LocalList func(path string) (any, error)
}

// TokenPath 会话令牌的存放路径（用户缓存目录，0600 权限）。dev 模式
// （文件密钥）与正式版隔离目录，避免 dev 测试轮换掉正式版的令牌。
func TokenPath() string {
	base, err := os.UserCacheDir()
	if err != nil {
		base = os.TempDir()
	}
	name := "cloudFile"
	if os.Getenv("CLOUDFILE_KEY_FILE") == "1" {
		name = "cloudFile-dev"
	}
	p := filepath.Join(base, name)
	_ = os.MkdirAll(p, 0o700)
	return filepath.Join(p, "mcp-token")
}

// loadToken 读持久化令牌；无文件或内容非法（非 hex、长度不对）返回空。
func loadToken() string {
	b, err := os.ReadFile(TokenPath())
	if err != nil {
		return ""
	}
	tok := strings.TrimSpace(string(b))
	if len(tok) != 48 { // 24 字节 hex
		return ""
	}
	for _, c := range tok {
		if !strings.ContainsRune("0123456789abcdef", c) {
			return ""
		}
	}
	return tok
}

// ensureToken 取持久化令牌，没有则生成一个并落盘。令牌跨启动稳定——
// AI 客户端配置一次即可，不随应用重启失效；用户可在设置面板主动轮换。
func ensureToken() (string, error) {
	if tok := loadToken(); tok != "" {
		return tok, nil
	}
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	tok := hex.EncodeToString(b)
	if err := os.WriteFile(TokenPath(), []byte(tok), 0o600); err != nil {
		return "", err
	}
	return tok, nil
}

// RotateToken 生成新令牌并覆盖旧文件（设置面板"重新生成令牌"用）。
func RotateToken() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	tok := hex.EncodeToString(b)
	if err := os.WriteFile(TokenPath(), []byte(tok), 0o600); err != nil {
		return "", err
	}
	return tok, nil
}

// SetEnabled 开关服务（端口变化时先 Stop 再以新端口 Start）。
func (s *Server) SetEnabled(enabled bool, port int) error {
	s.mu.Lock()
	s.enabled = enabled
	s.port = port
	enabledNow := enabled
	portNow := port
	s.mu.Unlock()

	_ = s.Stop()
	if !enabledNow {
		return nil
	}
	return s.start(portNow)
}

func (s *Server) start(port int) error {
	tok, err := ensureToken()
	if err != nil {
		return fmt.Errorf("生成 MCP 会话令牌: %w", err)
	}
	s.mu.Lock()
	s.token = tok
	s.sessions = map[string]bool{}
	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", s.handle)
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	s.httpSrv = &http.Server{Addr: addr, Handler: mux}
	s.mu.Unlock()

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("MCP 监听 %s: %w", addr, err)
	}
	go func() {
		if err := s.httpSrv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Printf("[mcp] serve: %v", err)
		}
	}()
	log.Printf("[mcp] listening on %s", addr)
	return nil
}

// Stop 停止监听（幂等）。
func (s *Server) Stop() error {
	s.mu.Lock()
	srv := s.httpSrv
	s.httpSrv = nil
	s.sessions = map[string]bool{}
	s.mu.Unlock()
	if srv != nil {
		return srv.Close()
	}
	return nil
}

// Token 当前会话令牌（持久化，跨启动稳定；重新生成用 RotateAndApply）。
func (s *Server) Token() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.token
}

// RotateAndApply 生成新令牌并立即生效（旧会话全部失效，客户端需更新配置）。
func (s *Server) RotateAndApply() (string, error) {
	tok, err := RotateToken()
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	s.token = tok
	s.sessions = map[string]bool{}
	s.mu.Unlock()
	return tok, nil
}

// jsonrpc 请求/响应结构。
type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string      `json:"jsonrpc"`
	ID      interface{} `json:"id"`
	Result  interface{} `json:"result,omitempty"`
	Error   *rpcError   `json:"error,omitempty"`
}

// handle POST /mcp：Streamable HTTP 入口。
func (s *Server) handle(w http.ResponseWriter, r *http.Request) {
	// 安全：仅 localhost 已由监听地址保证；Origin 校验防 DNS rebinding。
	// 解析 URL 比对 host——HasPrefix 会被 http://localhost.evil.com 这类
	// 解析到 127.0.0.1 的域名绕过。
	if o := r.Header.Get("Origin"); o != "" && !originAllowed(o) {
		http.Error(w, "origin not allowed", http.StatusForbidden)
		return
	}
	switch r.Method {
	case http.MethodPost:
		s.handlePost(w, r)
	case http.MethodGet:
		// 无服务器推送需求：GET 返回 405（客户端以此判断非 SSE 老传输）
		http.Error(w, "SSE not supported", http.StatusMethodNotAllowed)
	case http.MethodDelete:
		w.WriteHeader(http.StatusMethodNotAllowed)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// originAllowed Origin 头白名单：host 必须恰为 127.0.0.1 或 localhost
// （任意端口），scheme 必须 http。解析失败一律拒绝。
func originAllowed(origin string) bool {
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	if u.Scheme != "http" {
		return false
	}
	host := u.Hostname() // 不带端口
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}

func (s *Server) handlePost(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, "read body", http.StatusBadRequest)
		return
	}
	var req rpcRequest
	if err := json.Unmarshal(body, &req); err != nil {
		s.writeRPC(w, rpcResponse{JSONRPC: "2.0", ID: nil, Error: &rpcError{Code: -32700, Message: "parse error"}})
		return
	}

	s.mu.Lock()
	token := s.token
	s.mu.Unlock()
	if token == "" {
		s.writeRPC(w, rpcResponse{JSONRPC: "2.0", ID: idOf(req.ID), Error: &rpcError{Code: -32000, Message: "server disabled"}})
		return
	}

	switch req.Method {
	case "initialize":
		// initialize 同样要求会话令牌：客户端配置里本来就带
		// Mcp-Session-Id header（README 的安装命令如此），不设免认证
		// 豁免——否则本机任意进程 POST 一次 initialize 即可拿到令牌，
		// 调全部工具（读传任意本地文件/递归删云端）。
		if r.Header.Get("Mcp-Session-Id") != token {
			s.writeRPC(w, rpcResponse{JSONRPC: "2.0", ID: idOf(req.ID), Error: &rpcError{Code: -32000, Message: "invalid session"}})
			return
		}
		var params struct {
			ClientInfo struct {
				Name string `json:"name"`
			} `json:"clientInfo"`
		}
		_ = json.Unmarshal(req.Params, &params)
		s.writeRPC(w, rpcResponse{JSONRPC: "2.0", ID: idOf(req.ID), Result: map[string]any{
			"protocolVersion": "2025-03-26",
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "cloudFile", "version": "0.1.0"},
		}})
		return

	case "notifications/initialized":
		w.WriteHeader(http.StatusAccepted)
		return
	}

	// 其余请求要求会话头
	if r.Header.Get("Mcp-Session-Id") != token {
		s.writeRPC(w, rpcResponse{JSONRPC: "2.0", ID: idOf(req.ID), Error: &rpcError{Code: -32000, Message: "invalid session"}})
		return
	}

	switch req.Method {
	case "tools/list":
		s.writeRPC(w, rpcResponse{JSONRPC: "2.0", ID: idOf(req.ID), Result: map[string]any{"tools": toolsDef}})
	case "tools/call":
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			s.writeRPC(w, rpcResponse{JSONRPC: "2.0", ID: idOf(req.ID), Error: &rpcError{Code: -32602, Message: "invalid params"}})
			return
		}
		result, terr := s.callTool(params.Name, params.Arguments)
		content := map[string]any{}
		if terr != nil {
			content = map[string]any{"content": []map[string]any{{"type": "text", "text": terr.Error()}}, "isError": true}
		} else {
			b, _ := json.Marshal(result)
			content = map[string]any{"content": []map[string]any{{"type": "text", "text": string(b)}}}
		}
		s.writeRPC(w, rpcResponse{JSONRPC: "2.0", ID: idOf(req.ID), Result: content})
	case "ping":
		s.writeRPC(w, rpcResponse{JSONRPC: "2.0", ID: idOf(req.ID), Result: map[string]any{}})
	default:
		s.writeRPC(w, rpcResponse{JSONRPC: "2.0", ID: idOf(req.ID), Error: &rpcError{Code: -32601, Message: "method not found: " + req.Method}})
	}
}

func (s *Server) writeRPC(w http.ResponseWriter, resp rpcResponse) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func idOf(raw json.RawMessage) interface{} {
	if len(raw) == 0 {
		return nil
	}
	var v interface{}
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil
	}
	return v
}

// callTool 分发工具调用（参数为 JSON 原文）。
func (s *Server) callTool(name string, args json.RawMessage) (any, error) {
	var a struct {
		Path   string `json:"path"`
		Query  string `json:"query"`
		Local  string `json:"local_path"`
		Dest   string `json:"dest_path"`
		Remote string `json:"remote_path"`
	}
	_ = json.Unmarshal(args, &a)
	switch name {
	case "list_dir":
		return s.ListDir(a.Path)
	case "get_file_info":
		return s.GetInfo(a.Path)
	case "upload_file":
		return s.Upload(a.Remote, a.Local)
	case "download_file":
		return s.Download(a.Remote, a.Dest)
	case "delete_path":
		return s.Delete(a.Path)
	case "make_dir":
		return s.Mkdir(a.Path)
	case "search_files":
		return s.Search(a.Query)
	default:
		return nil, fmt.Errorf("未知工具: %s", name)
	}
}

// toolsDef 工具清单（MCP tools/list 返回）。
var toolsDef = []map[string]any{
	{
		"name":        "list_dir",
		"description": "列出云端目录内容（123 网盘）。path 为相对根的路径，根传 \".\"",
		"inputSchema": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{"type": "string", "description": "云端目录路径，根为 \".\""},
			},
			"required": []string{"path"},
		},
	},
	{
		"name":        "get_file_info",
		"description": "查询单个云端文件/目录的元数据（大小、修改时间、ETag）",
		"inputSchema": map[string]any{
			"type":       "object",
			"properties": map[string]any{"path": map[string]any{"type": "string"}},
			"required":   []string{"path"},
		},
	},
	{
		"name":        "upload_file",
		"description": "上传本地文件到云端指定路径",
		"inputSchema": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"local_path":  map[string]any{"type": "string", "description": "本地文件绝对路径"},
				"remote_path": map[string]any{"type": "string", "description": "云端目标路径"},
			},
			"required": []string{"local_path", "remote_path"},
		},
	},
	{
		"name":        "download_file",
		"description": "下载云端文件到本地指定路径",
		"inputSchema": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"remote_path": map[string]any{"type": "string"},
				"dest_path":   map[string]any{"type": "string", "description": "本地保存绝对路径"},
			},
			"required": []string{"remote_path", "dest_path"},
		},
	},
	{
		"name":        "delete_path",
		"description": "删除云端文件或目录（递归）。谨慎使用",
		"inputSchema": map[string]any{
			"type":       "object",
			"properties": map[string]any{"path": map[string]any{"type": "string"}},
			"required":   []string{"path"},
		},
	},
	{
		"name":        "make_dir",
		"description": "在云端递归创建目录",
		"inputSchema": map[string]any{
			"type":       "object",
			"properties": map[string]any{"path": map[string]any{"type": "string"}},
			"required":   []string{"path"},
		},
	},
	{
		"name":        "search_files",
		"description": "按名称模糊搜索云端文件（走本地缓存索引）",
		"inputSchema": map[string]any{
			"type":       "object",
			"properties": map[string]any{"query": map[string]any{"type": "string"}},
			"required":   []string{"query"},
		},
	},
}
