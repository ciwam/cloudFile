package vfs

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// SafeName 把一个本地文件名清洗成可安全用作云端路径段的名称：
//   - 剥掉路径分隔符与 ".."，防止路径穿越（名为 "../../etc" 的本地文件
//     会被写到云端根外或别的目录）
//   - 去掉控制字符（不可见且部分服务器拒绝）
//   - 截断超长名（字节上限 250，留出改名后缀 name(1).ext 的余地）
//
// 清洗结果为空时返回 "untitled"。上传命名与重命名输入都走这里。
func SafeName(name string) string {
	name = strings.ReplaceAll(name, "/", "_")
	name = strings.ReplaceAll(name, "\\", "_")
	if name == ".." || name == "." {
		return "untitled"
	}
	var sb strings.Builder
	for _, r := range name {
		if unicode.IsControl(r) {
			continue
		}
		sb.WriteRune(r)
	}
	name = sb.String()
	// 按字节截断，不劈开 UTF-8 序列（DecodeLastRune 遇残缺序列返回
	// RuneError 且宽度为 1，逐步回退到完整边界）
	const maxNameBytes = 250
	if len(name) > maxNameBytes {
		cut := maxNameBytes
		for cut > 0 {
			r, size := utf8.DecodeLastRuneInString(name[:cut])
			if r != utf8.RuneError || size != 1 {
				break
			}
			cut--
		}
		name = name[:cut]
	}
	if strings.TrimSpace(name) == "" {
		return "untitled"
	}
	return name
}

func utf8Start(b byte) bool { return b&0xC0 != 0x80 }
