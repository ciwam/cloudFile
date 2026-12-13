// SafeName 文件名清洗的单元测试：路径穿越、控制字符、超长名。
package vfs

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSafeName(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"normal.txt", "normal.txt"},
		{"../../etc/passwd", ".._.._etc_passwd"}, // 分隔符换下划线，保留字面
		{"a/b/c", "a_b_c"},
		{"back\\slash", "back_slash"},
		{"..", "untitled"},
		{".", "untitled"},
		{"", "untitled"},
		{"  ", "untitled"},
		{"bad\x07name", "badname"},       // 控制字符删除
		{"zero\x00byte", "zerobyte"},     // NUL 删除
		{"中文.png", "中文.png"},             // 正常 UTF-8 保留
		{"tab\there", "tabhere"},
	}
	for _, c := range cases {
		if got := SafeName(c.in); got != c.want {
			t.Errorf("SafeName(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	// 超长名：字节上限 250 且不劈开 UTF-8
	long := make([]byte, 0, 400)
	for len(long) < 300 {
		long = append(long, []byte("汉")...)
	}
	got := SafeName(string(long))
	if len(got) > 250 {
		t.Errorf("超长名未截断: %d 字节", len(got))
	}
	// 截断点必须是合法 UTF-8（多字节字符的末字节本身就是 continuation
	// byte，不能用末字节判断——用 utf8.ValidString）
	if !utf8.ValidString(got) {
		t.Errorf("截断劈开了 UTF-8 序列: %q", got)
	}
}

func TestSafeNameTruncatesMidRune(t *testing.T) {
	// 83 个汉字 = 249 字节；84 个 = 252 字节，截断后必须仍是合法 UTF-8
	s := ""
	for len(s) < 252 {
		s += "录"
	}
	got := SafeName(s)
	if !utf8.ValidString(got) {
		t.Fatalf("截断结果不是合法 UTF-8: %q", got)
	}
	if len(got) > 250 {
		t.Errorf("未截断: %d 字节", len(got))
	}
	if got != strings.Repeat("录", len(got)/3) {
		t.Errorf("截断出现残缺字符: %q", got)
	}
}
