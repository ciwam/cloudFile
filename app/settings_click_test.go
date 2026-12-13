// 设置面板（含 MCP 令牌区）与上传确认框的 headless 模拟点击验证。
package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/wangs/cloudFile/cache"
	"github.com/wangs/cloudFile/config"
	"github.com/wangs/cloudFile/mcp"
	"github.com/wangs/cloudFile/transfer"
)

func newSettingsApp(t *testing.T) (*App, *ui.Tester) {
	t.Helper()
	store, err := cache.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	a := &App{
		fs: &dlCaptureFS{opened: make(chan string, 4)}, store: store,
		tq: transfer.NewQueue(), panelHeight: 190, cloudName: "测试盘",
		cfg: config.Default(),
	}
	a.tq.SetFS(a.fs)
	a.local = &pane{side: "local", cwd: "tmp"}
	a.cloud = &pane{side: "cloud", cwd: "."}
	tt := ui.NewTester(a.view, 1280, 1100)
	return a, tt
}

// scrollToSettings 滚动设置对话框：面板内容包在 MaxHeight 滚动区里，
// 底部的令牌操作/保存按钮在窗口外，先滚上来再点。
func scrollToSettings(tt *ui.Tester) {
	tt.Scroll(640, 500, 0, 600)
	tt.Frame()
}

// TestSettingsDialogMCPSection 设置面板：MCP 关闭时无令牌区，打开后出现
// 端口与连接令牌行，复制/重新生成可点。
func TestSettingsDialogMCPSection(t *testing.T) {
	a, tt := newSettingsApp(t)
	a.showMCPSet = true
	tt.Frame()

	// 1. MCP 默认关：无"连接令牌"行
	if tt.HasText("连接令牌") {
		t.Fatal("MCP 未开启时不应显示令牌区")
	}

	// 2. 打开开关 → 令牌区出现
	a.cfg.MCPEnabled = true
	tt.Frame()
	if !tt.HasText("连接令牌") || !tt.HasText("端口") {
		t.Fatal("MCP 开启后应显示端口与令牌区")
	}
	// 令牌显示为前缀省略形态（服务未启动显示"（未启动）"或前缀）
	if !tt.HasText("未启动") && !tt.HasText("…") {
		t.Fatalf("令牌应显示前缀或未启动占位: %q", a.mcpTokenDisplay())
	}

	// 3. 重新生成可点：mcpSrv 为 nil 会崩，先给它接上
	a.mcpSrv = &mcp.Server{}
	if tok, err := a.mcpSrv.RotateAndApply(); err != nil || tok == "" {
		t.Fatalf("初始化令牌: %v", err)
	}
	tt.Frame()
	scrollToSettings(tt)
	if err := tt.Click("重新生成"); err != nil {
		t.Fatalf("点重新生成: %v", err)
	}
	tt.Frame()
	if a.mcpSrv.Token() == "" {
		t.Fatal("重新生成后应有新令牌")
	}
	// 显示的值与令牌前缀一致
	if disp := a.mcpTokenDisplay(); !strings.HasPrefix(a.mcpSrv.Token(), strings.TrimSuffix(disp, "…")) {
		t.Fatalf("显示 %q 应为令牌 %s 的前缀", disp, a.mcpSrv.Token())
	}
}

// TestSettingsDialogSaveFields 保存按钮走 saveMCPSettings 的字段校验。
func TestSettingsDialogSaveFields(t *testing.T) {
	a, tt := newSettingsApp(t)
	a.showMCPSet = true
	// MCP 开关保持关：SetEnabled(false) 只 Stop，不真实监听端口
	a.mcpSrv = &mcp.Server{}
	// 越界值：端口 0（非法→默认）、预览 MB 999（越界→默认）、保留天数 0
	a.mcpPortText = "0"
	a.previewMBText = "999"
	a.tempDaysText = "0"
	a.startDirText = ""
	tt.Frame()
	scrollToSettings(tt)
	if err := tt.Click("保存"); err != nil {
		t.Fatalf("点保存: %v", err)
	}
	tt.Frame()
	if a.cfg.MCPPort != 27879 {
		t.Fatalf("非法端口应回落默认 27879, got %d", a.cfg.MCPPort)
	}
	if a.cfg.TextPreviewMB != 5 {
		t.Fatalf("越界预览 MB 应回落 5, got %d", a.cfg.TextPreviewMB)
	}
	if a.cfg.TempFileDays != 7 {
		t.Fatalf("越界保留天数应回落 7, got %d", a.cfg.TempFileDays)
	}
	if a.showMCPSet {
		t.Fatal("保存后设置对话框应关闭")
	}
}

// TestUploadDeleteAfterConfirmDialog 上传后删本地确认框：确认走批次入队、
// 取消不上传。
func TestUploadDeleteAfterConfirmDialog(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "to-upload.txt")
	if err := os.WriteFile(src, []byte("v"), 0o600); err != nil {
		t.Fatal(err)
	}
	a, tt := newSettingsApp(t)
	a.fs.(*dlCaptureFS).statMissing = true // 云端无同名，无冲突直接入队
	a.cloud.cwd = "."

	// 模拟 pickAndUpload(deleteAfter=true) 选择文件后的状态
	a.confirmDeleteAfter = true
	a.pendingUploadPaths = []string{src}
	tt.Frame()

	if !tt.HasText("上传后删除本地副本？") {
		t.Fatal("确认框未显示")
	}
	if !tt.HasText("1 个路径待上传") {
		t.Fatal("确认框未显示待上传数")
	}

	// 1. 取消：不入队、状态清空
	if err := tt.Click("取消"); err != nil {
		t.Fatalf("点取消: %v", err)
	}
	tt.Frame()
	if a.confirmDeleteAfter || a.pendingUploadPaths != nil {
		t.Fatal("取消后应清空确认状态")
	}
	if n := len(a.tq.Tasks()); n != 0 {
		t.Fatalf("取消后不应有任务, got %d", n)
	}

	// 2. 确认：走 planUpload（无冲突直接入队），任务带批次删本地标记
	a.confirmDeleteAfter = true
	a.pendingUploadPaths = []string{src}
	tt.Frame()
	if err := tt.Click("开始上传"); err != nil {
		t.Fatalf("点开始上传: %v", err)
	}
	// planUpload 在后台收集 + enqueueUploadPlan 在 goroutine 建目录后入队
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if n := len(a.tq.Tasks()); n > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
		tt.Frame()
	}
	tasks := a.tq.Tasks()
	if len(tasks) != 1 {
		t.Fatalf("确认后应入队 1 个上传任务, got %d", len(tasks))
	}
	if !tasks[0].DeleteAfter {
		t.Fatal("上传任务应带删本地标记")
	}
	if tasks[0].Batch == 0 {
		t.Fatal("上传任务应有批次 ID")
	}
}
