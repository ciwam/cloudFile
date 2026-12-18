// 纯逻辑函数的单元测试：排序、路径换算、预览分类、大小格式化。
package app

import (
	"strings"
	"testing"
	"time"

	"github.com/wangs/cloudFile/vfs"
)

func es(entries ...vfs.Info) []vfs.Info { return entries }

func e(path string, size int64, mod time.Time) vfs.Info {
	return vfs.Info{Path: path, Name: nameOf(path), Size: size, IsDir: strings.HasSuffix(path, "/"), ModTime: mod}
}

func nameOf(p string) string {
	p = strings.TrimSuffix(p, "/")
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[i+1:]
	}
	return p
}

func TestSortEntries(t *testing.T) {
	t1 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	t3 := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)

	t.Run("名称正序大小写不敏感", func(t *testing.T) {
		got := es(e("b", 1, t1), e("A", 1, t1), e("c", 1, t1))
		sortEntries(got, "", false)
		want := []string{"A", "b", "c"}
		for i := range want {
			if got[i].Name != want[i] {
				t.Errorf("第 %d 项 = %s, want %s", i, got[i].Name, want[i])
			}
		}
	})
	t.Run("默认列目录不置顶与文件混排", func(t *testing.T) {
		got := es(e("z.txt", 1, t1), e("dir/", 0, t1))
		sortEntries(got, "", false)
		// e() 的 Name 取自去斜杠基名：dir 与 z.txt 按名称混排，目录不置顶
		if got[0].Path != "dir/" || got[1].Path != "z.txt" {
			t.Errorf("得到 %s, %s；目录未按名称混排", got[0].Path, got[1].Path)
		}
	})
	t.Run("大小列", func(t *testing.T) {
		got := es(e("a", 300, t1), e("b", 100, t1), e("c", 200, t1))
		sortEntries(got, "大小", false)
		if got[0].Size != 100 || got[2].Size != 300 {
			t.Errorf("正序错: %v %v %v", got[0].Size, got[1].Size, got[2].Size)
		}
		sortEntries(got, "大小", true)
		if got[0].Size != 300 || got[2].Size != 100 {
			t.Errorf("倒序错: %v %v %v", got[0].Size, got[1].Size, got[2].Size)
		}
	})
	t.Run("修改时间列倒序", func(t *testing.T) {
		got := es(e("old", 1, t1), e("new", 1, t3), e("mid", 1, t2))
		sortEntries(got, "修改时间", true)
		if got[0].Name != "new" || got[2].Name != "old" {
			t.Errorf("倒序错: %s %s %s", got[0].Name, got[1].Name, got[2].Name)
		}
	})
	t.Run("倒序时相等元素不反转（稳定）", func(t *testing.T) {
		got := es(e("first", 5, t1), e("second", 5, t1), e("third", 5, t1))
		sortEntries(got, "大小", true)
		if got[0].Name != "first" || got[2].Name != "third" {
			t.Errorf("相等元素被反转: %s %s %s", got[0].Name, got[1].Name, got[2].Name)
		}
	})
}

func TestEqualEntry(t *testing.T) {
	t1 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	if !equalEntry(e("A.TXT", 1, t1), e("a.txt", 1, t1), "") {
		t.Error("名称列应大小写不敏感")
	}
	if equalEntry(e("a", 1, t1), e("a", 2, t1), "大小") {
		t.Error("大小列 1≠2")
	}
	if !equalEntry(e("a", 1, t1), e("b", 1, t1), "大小") {
		t.Error("大小列相等未识别")
	}
}

func TestSameEntries(t *testing.T) {
	t1 := time.Now()
	a := es(e("x", 1, t1))
	b := es(e("x", 1, t1))
	if !sameEntries(a, b) {
		t.Error("相同条目应相等")
	}
	b[0].Size = 2
	if sameEntries(a, b) {
		t.Error("大小不同应不等")
	}
	b[0].Size = 1
	b[0].ETag = "\"abc\""
	if sameEntries(a, b) {
		t.Error("ETag 不同应不等")
	}
	if sameEntries(a, nil) {
		t.Error("长度不同应不等")
	}
}

func TestEntryNames(t *testing.T) {
	names := entryNames(es(e("a", 0, time.Now()), e("b", 0, time.Now())))
	if len(names) != 2 || names[0] != "a" || names[1] != "b" {
		t.Errorf("= %v", names)
	}
	many := make([]vfs.Info, 5)
	for i := range many {
		many[i] = e(strings.Repeat("x", i+1), 0, time.Now())
	}
	got := entryNames(many)
	if len(got) != 4 || got[3] != "等 5 项" {
		t.Errorf("截断错误: %v", got)
	}
}

func TestParentDirAndLocalPath(t *testing.T) {
	cases := []struct{ in, parent, local string }{
		{"a/b/c", "a/b", "/a/b/c"},
		{"a", ".", "/a"},
		{".", ".", "/"},
	}
	for _, c := range cases {
		if got := parentDir(c.in); got != c.parent {
			t.Errorf("parentDir(%q) = %q, want %q", c.in, got, c.parent)
		}
		if got := localPath(c.in); got != c.local {
			t.Errorf("localPath(%q) = %q, want %q", c.in, got, c.local)
		}
	}
	if got := localPath(""); got != "/" {
		t.Errorf("localPath(\"\") = %q, want /", got)
	}
}

// TestWindowsLocalPath 验证 Windows 路径语义：vpath 是 slash 形式的绝对
// 路径（C:/Users/x），localPath 原样返回——加前导 / 会拼出 /C:\... 非法
// 路径（"volume label syntax is incorrect"，Windows 本地栏曾整体不可用）。
func TestWindowsLocalPath(t *testing.T) {
	old := localGOOS
	localGOOS = "windows"
	defer func() { localGOOS = old }()

	cases := []struct{ vpath, want string }{
		{"C:/Users/v-wangsong", "C:/Users/v-wangsong"},
		{"C:/Users/x/file.txt", "C:/Users/x/file.txt"},
	}
	for _, c := range cases {
		if got := localPath(c.vpath); got != c.want {
			t.Errorf("localPath(%q) = %q, want %q", c.vpath, got, c.want)
		}
	}
	if got := toLocalVPath(`C:\Users\v-wangsong`); got != "C:/Users/v-wangsong" {
		t.Errorf("toLocalVPath 反斜杠 = %q", got)
	}
	if got := toLocalVPath("/Users/x"); got != "/Users/x" {
		t.Errorf("toLocalVPath 绝对路径 = %q", got)
	}
	// vpath 往返：绝对路径 → vpath → localPath 应还原
	orig := `C:\Users\v-wangsong\Documents`
	if got := localPath(toLocalVPath(orig)); got != "C:/Users/v-wangsong/Documents" {
		t.Errorf("往返 = %q", got)
	}
	// parentDir 在 Windows vpath 上正确导航到盘符根
	if got := parentDir("C:/Users"); got != "C:" {
		t.Errorf(`parentDir("C:/Users") = %q, want "C:"`, got)
	}
	if got := parentDir("C:"); got != "." {
		t.Errorf(`parentDir("C:") = %q, want "."`, got)
	}
}

func TestPreviewClassification(t *testing.T) {
	cases := []struct {
		name string
		kind previewKind
		md   bool
		ok   bool
	}{
		{"photo.PNG", previewImage, false, true},
		{"notes.md", previewText, true, true},
		{"main.go", previewText, false, true},
		{"Makefile", previewText, false, true},
		{"README", previewText, true, true},
		{"movie.mp4", previewUnknown, false, false},
		{"archive.zip", previewUnknown, false, false},
	}
	for _, c := range cases {
		kind, md := previewClassification(c.name)
		if kind != c.kind || md != c.md {
			t.Errorf("previewClassification(%q) = (%v,%v), want (%v,%v)", c.name, kind, md, c.kind, c.md)
		}
	}
	// ok 只由"非 unknown"表达
	if kind, _ := previewClassification("movie.mp4"); kind != previewUnknown {
		t.Error("不支持类型应返回 previewUnknown")
	}
}

func TestFmtSize(t *testing.T) {
	a := &App{}
	cases := []struct {
		n    int64
		want string
	}{
		{0, "0 B"},
		{512, "512 B"},
		{1 << 10, "1.0 KB"},
		{1536, "1.5 KB"},
		{5 << 20, "5.0 MB"},
		{3 << 30, "3.0 GB"},
	}
	for _, c := range cases {
		if got := a.fmtSize(c.n); got != c.want {
			t.Errorf("fmtSize(%d) = %q, want %q", c.n, got, c.want)
		}
	}
}

func TestSortByName(t *testing.T) {
	// loadLocal 用：目录在前，各自按名称（大小写不敏感）排序
	got := es(e("zeta", 1, time.Time{}), e("Alpha/", 0, time.Time{}), e("beta/", 0, time.Time{}), e("Apple", 1, time.Time{}))
	sortByName(got)
	want := []string{"Alpha/", "beta/", "Apple", "zeta"}
	for i := range want {
		if got[i].Path != want[i] {
			t.Errorf("第 %d 项 = %s, want %s", i, got[i].Path, want[i])
		}
	}
}
