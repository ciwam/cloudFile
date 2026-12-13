// 日志文件保留期清理的单元测试：超期删除、近期的保留、非日志文件不动。
package app

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPruneLogFiles(t *testing.T) {
	dir := t.TempDir()
	today := time.Now().Format("2006-01-02")
	old, _ := time.Parse("2006-01-02", today)
	old = old.AddDate(0, 0, -(logKeepDays + 3))
	oldDay := old.Format("2006-01-02")

	files := map[string]bool{
		"app-" + today + ".log":    false, // 当天：保留
		"app-" + oldDay + ".log":   true,  // 超期：删
		"app-" + oldDay + ".log.1": true,  // 超期轮转：删
		"app-2020-01-01.log":       true,  // 很久以前：删
		"app-garbage.log":          false, // 日期解析失败：不动
		"other.txt":                false, // 非日志文件：不动
		"app-" + today + ".log.1":  false, // 当天轮转：保留
	}
	for name := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	pruneLogFiles(dir, today)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	present := map[string]bool{}
	for _, e := range entries {
		present[e.Name()] = true
		if files[e.Name()] {
			t.Errorf("%s 应已被清理", e.Name())
		}
	}
	for name, wantDeleted := range files {
		if wantDeleted && present[name] {
			t.Errorf("%s 应已被清理但仍存在", name)
		}
		if !wantDeleted && !present[name] {
			t.Errorf("%s 应保留但不见了", name)
		}
	}
}
