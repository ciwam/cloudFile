package app

// 轻量 Markdown 渲染：解析常用语法转为 mygo RichText spans。覆盖标题、
// 粗体/斜体/行内代码/删除线、链接、引用、无序/有序列表、代码块、分隔线。
// 表格、图片、脚注等高级语法按原文显示（预览够用，不追求完整）。

import (
	"strings"

	"github.com/egoist/mygo/ui"
)

// mdSpan 一个渲染片段：文字+样式。
type mdSpan struct {
	text   string
	bold   bool
	italic bool
	code   bool
	strike bool
	link   string
}

// renderMarkdown 把 markdown 文本渲染进 c（在调用方提供的滚动容器内）。
func renderMarkdown(c *ui.Context, src string) {
	t := c.Theme()
	lines := strings.Split(strings.ReplaceAll(src, "\r\n", "\n"), "\n")
	var para []mdSpan // 段落累积（普通行按段落合并渲染）
	flush := func() {
		if len(para) == 0 {
			return
		}
		ui.RichText(c).Wrap().Children(func() {
			for _, sp := range para {
				s := ui.Span{Text: sp.text}
				if sp.bold {
					s.Weight = 600
				}
				if sp.italic {
					s.Italic = true
				}
				if sp.code {
					s.Font = "Menlo"
					s.Size = 12
					s.Background = t.SurfaceHover
					s.Radius = 3
				}
				if sp.strike {
					s.Strikethrough = true
				}
				if sp.link != "" {
					s.Underline = true
					s.Color = t.AccentText
				}
				ui.RichText(c, s)
			}
		})
		para = nil
	}
	inCode := false
	var codeBuf []string
	flushCode := func() {
		ui.Column(c).Fill().Padding(6, 10).Background(t.SurfaceHover).Radius(6).Children(func() {
			ui.Text(c, strings.Join(codeBuf, "\n")).Font("Menlo").FontSize(12).Wrap()
		})
		codeBuf = nil
	}
	for _, line := range lines {
		// 围栏代码块
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			if inCode {
				flushCode()
				inCode = false
			} else {
				flush()
				inCode = true
			}
			continue
		}
		if inCode {
			codeBuf = append(codeBuf, line)
			continue
		}
		trimmed := strings.TrimSpace(line)
		switch {
		case trimmed == "":
			flush()
		case strings.HasPrefix(trimmed, "#"):
			level := 0
			for level < len(trimmed) && trimmed[level] == '#' {
				level++
			}
			flush()
			size := []float32{20, 17, 15, 14, 13, 12}[min(level, 6)-1]
			ui.Text(c, strings.TrimSpace(trimmed[level:])).
				Bold().FontSize(size).Padding(4, 0, 2, 0)
		case trimmed == "---" || trimmed == "***" || trimmed == "___":
			flush()
			ui.Box(c).Height(1).Fill().Margin(4, 0).Background(t.Border)
		case strings.HasPrefix(trimmed, ">"):
			flush()
			ui.Row(c).Padding(2, 0).Children(func() {
				ui.Box(c).Width(3).Fill().Background(t.Border).Radius(2)
				ui.Column(c).Grow(1).Padding(0, 0, 0, 8).Children(func() {
					renderInline(c, strings.TrimPrefix(trimmed, ">"), t, false)
				})
			})
		case strings.HasPrefix(trimmed, "- ") || strings.HasPrefix(trimmed, "* ") ||
			strings.HasPrefix(trimmed, "+ "):
			flush()
			ui.Row(c).Gap(6).Padding(1, 0).Children(func() {
				ui.Text(c, "•").TextColor(t.TextMuted)
				ui.Column(c).Grow(1).Children(func() {
					renderInline(c, strings.TrimPrefix(trimmed, trimmed[:2]), t, false)
				})
			})
		default:
			// 有序列表 1. 2.
			if n, rest, ok := orderedItem(trimmed); ok {
				flush()
				ui.Row(c).Gap(6).Padding(1, 0).Children(func() {
					ui.Textf(c, "%d.", n).TextColor(t.TextMuted)
					ui.Column(c).Grow(1).Children(func() {
						renderInline(c, rest, t, false)
					})
				})
				continue
			}
			// 普通文本行累积进段落
			para = append(para, inlineSpans(line, t)...)
			para = append(para, mdSpan{text: " "})
		}
	}
	if inCode {
		flushCode()
	}
	flush()
}

// orderedItem 识别 "3. 内容" 形式的有序列表项。
func orderedItem(s string) (int, string, bool) {
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i == 0 || i > 4 || i+1 >= len(s) || s[i] != '.' || s[i+1] != ' ' {
		return 0, "", false
	}
	n := 0
	for _, ch := range s[:i] {
		n = n*10 + int(ch-'0')
	}
	return n, s[i+2:], true
}

// renderInline 渲染一行行内语法（可多行合并）。
func renderInline(c *ui.Context, text string, t *ui.Theme, _ bool) {
	ui.RichText(c).Wrap().Children(func() {
		for _, sp := range inlineSpans(text, t) {
			s := ui.Span{Text: sp.text}
			if sp.bold {
				s.Weight = 600
			}
			if sp.italic {
				s.Italic = true
			}
			if sp.code {
				s.Font = "Menlo"
				s.Size = 12
				s.Background = t.SurfaceHover
				s.Radius = 3
			}
			if sp.strike {
				s.Strikethrough = true
			}
			if sp.link != "" {
				s.Underline = true
				s.Color = t.AccentText
			}
			ui.RichText(c, s)
		}
	})
}

// inlineSpans 解析行内语法：**粗** *斜* `代码` ~~删除~~ [文字](链接)。
func inlineSpans(s string, t *ui.Theme) []mdSpan {
	var out []mdSpan
	var buf strings.Builder
	emit := func() {
		if buf.Len() > 0 {
			out = append(out, mdSpan{text: buf.String()})
			buf.Reset()
		}
	}
	i := 0
	for i < len(s) {
		switch {
		case strings.HasPrefix(s[i:], "**"): // 粗体
			if j := strings.Index(s[i+2:], "**"); j >= 0 {
				emit()
				out = append(out, mdSpan{text: s[i+2 : i+2+j], bold: true})
				i += 2 + j + 2
				continue
			}
		case strings.HasPrefix(s[i:], "~~"): // 删除线
			if j := strings.Index(s[i+2:], "~~"); j >= 0 {
				emit()
				out = append(out, mdSpan{text: s[i+2 : i+2+j], strike: true})
				i += 2 + j + 2
				continue
			}
		case s[i] == '`': // 行内代码
			if j := strings.IndexByte(s[i+1:], '`'); j >= 0 {
				emit()
				out = append(out, mdSpan{text: s[i+1 : i+1+j], code: true})
				i += 1 + j + 1
				continue
			}
		case strings.HasPrefix(s[i:], "["): // [文字](链接)
			if j := strings.Index(s[i:], "]("); j > 0 {
				if k := strings.IndexByte(s[i+j+2:], ')'); k >= 0 {
					emit()
					out = append(out, mdSpan{text: s[i+1 : i+j], link: s[i+j+2 : i+j+2+k]})
					i += j + 2 + k + 1
					continue
				}
			}
		case s[i] == '*': // 斜体（单星）
			if j := strings.IndexByte(s[i+1:], '*'); j > 0 {
				emit()
				out = append(out, mdSpan{text: s[i+1 : i+1+j], italic: true})
				i += 1 + j + 1
				continue
			}
		}
		buf.WriteByte(s[i])
		i++
	}
	emit()
	return out
}
