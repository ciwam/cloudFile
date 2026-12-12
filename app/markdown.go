package app

// Markdown 预览：包装 mygo 内置的 ui/markdown 视图（CommonMark 全量：
// 表格、任务列表、代码块、图片、锚点），主题取窗口主题的默认值。

import (
	"github.com/egoist/mygo/ui"
	uimd "github.com/egoist/mygo/ui/markdown"
)

// mdOptions 复用同一份 Options（包文档建议应用持有一份给同类视图共用）。
var mdOptions uimd.Options

func mdView(c *ui.Context, src string) {
	// 滚动容器由调用方（previewView）提供，这里只放视图本体
	ui.Column(c).Fill().Padding(4, 2).Children(func() {
		uimd.View(c, src, &mdOptions)
	})
}
