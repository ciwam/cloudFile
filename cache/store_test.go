// cache 包核心逻辑的单元测试：树结构/级联重命名/墓碑/SyncAll 差量同步
// （含 json_each 删除分支）/List 根约定。此前全靠 m2test 真机验收。
package cache

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wangs/cloudFile/vfs"
)

func openT2(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func seed(t *testing.T, s *Store) {
	t.Helper()
	ctx := context.Background()
	entries := []vfs.Info{
		{Path: "docs", Name: "docs", IsDir: true},
		{Path: "docs/a.txt", Name: "a.txt", Size: 1},
		{Path: "docs/b.txt", Name: "b.txt", Size: 2},
		{Path: "pics", Name: "pics", IsDir: true},
		{Path: "top.txt", Name: "top.txt", Size: 3},
	}
	for _, e := range entries {
		if err := s.Put(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
}

func TestListTree(t *testing.T) {
	s := openT2(t)
	seed(t, s)
	ctx := context.Background()

	// 根目录：3 项（docs/pics/top.txt），ok 表示缓存命中
	items, ok, err := s.List(ctx, ".")
	if err != nil || !ok {
		t.Fatalf("List 根: ok=%v err=%v", ok, err)
	}
	if len(items) != 3 {
		t.Fatalf("根应 3 项, got %d: %v", len(items), names(items))
	}
	// 目录在前
	if !items[0].IsDir || !items[1].IsDir {
		t.Fatalf("目录应排前面: %v", names(items))
	}
	// 子目录
	sub, ok, err := s.List(ctx, "docs")
	if err != nil || !ok || len(sub) != 2 {
		t.Fatalf("List docs: ok=%v n=%d err=%v", ok, len(sub), err)
	}
	// 空目录 vs 未缓存目录的区分（ok 语义）
	if _, ok, _ := s.List(ctx, "nonexistent"); ok {
		t.Fatal("未缓存目录 ok 应为 false")
	}
	if err := s.Put(ctx, vfs.Info{Path: "empty", Name: "empty", IsDir: true}); err != nil {
		t.Fatal(err)
	}
	items, ok, _ = s.List(ctx, "empty")
	if !ok || len(items) != 0 {
		t.Fatalf("空目录应 ok=true 且 0 项, ok=%v n=%d", ok, len(items))
	}
}

func TestRenameCascades(t *testing.T) {
	s := openT2(t)
	seed(t, s)
	ctx := context.Background()

	if err := s.Rename(ctx, "docs", "documents"); err != nil {
		t.Fatal(err)
	}
	sub, _, _ := s.List(ctx, "documents")
	if len(sub) != 2 {
		t.Fatalf("级联后 documents 应有 2 项, got %d", len(sub))
	}
	if _, ok, _ := s.List(ctx, "docs"); ok && len(must(t, s, "docs")) > 0 {
		t.Fatal("旧路径应已无条目")
	}
	// Rename 是原地改写（非删除），旧路径无墓碑——写穿删除路径才留墓碑
	if s.Tombstoned(ctx, "docs", time.Hour) {
		t.Fatal("Rename 不应留墓碑（旧条目被改写而非删除）")
	}
}

func must(t *testing.T, s *Store, dir string) []vfs.Info {
	t.Helper()
	items, _, err := s.List(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	return items
}

func TestTombstoneBlocksAndExpires(t *testing.T) {
	s := openT2(t)
	seed(t, s)
	ctx := context.Background()

	if err := s.Delete(ctx, "top.txt"); err != nil {
		t.Fatal(err)
	}
	if !s.Tombstoned(ctx, "top.txt", time.Hour) {
		t.Fatal("刚删除的路径应有墓碑")
	}
	if s.Tombstoned(ctx, "docs/a.txt", time.Hour) {
		t.Fatal("未删除的路径不应有墓碑")
	}
	// TTL 过期后墓碑不再生效
	if s.Tombstoned(ctx, "top.txt", time.Nanosecond) {
		t.Fatal("过期墓碑不应生效")
	}
	// 过期墓碑可被 CleanTombstones 删掉
	n, err := s.CleanTombstones(ctx, time.Nanosecond)
	if err != nil || n != 1 {
		t.Fatalf("应清理 1 行, got %d err=%v", n, err)
	}
}

func TestClearDir(t *testing.T) {
	s := openT2(t)
	seed(t, s)
	ctx := context.Background()

	if err := s.ClearDir(ctx, "docs"); err != nil {
		t.Fatal(err)
	}
	if n := len(must(t, s, "docs")); n != 0 {
		t.Fatalf("ClearDir 后 docs 应为空, got %d", n)
	}
	if n := len(must(t, s, ".")); n != 2 {
		t.Fatalf("其他条目应保留（pics/top.txt）, got %d", n)
	}
}

// TestSyncAllDiffDelete：SyncAll 的差量同步——快照里没有的条目被删除
// （走 json_each SQL 分支），快照里的保留。该 SQL 路径此前只靠真机 m2test。
func TestSyncAllDiffDelete(t *testing.T) {
	s := openT2(t)
	seed(t, s) // 5 条
	ctx := context.Background()

	// 新快照：只剩 pics 与其一个文件（docs 树与 top.txt 被删）
	snapshot := []vfs.Info{
		{Path: "pics", Name: "pics", IsDir: true},
		{Path: "pics/x.png", Name: "x.png", Size: 9},
	}
	var done int
	if err := s.SyncAll(ctx, snapshot, func(n int) { done = n }); err != nil {
		t.Fatalf("SyncAll 失败: %v", err)
	}
	if done != len(snapshot) {
		t.Fatalf("进度应=快照条数 %d, got %d", len(snapshot), done)
	}
	// 快照条目在，被删的不在
	if len(must(t, s, "pics")) != 1 {
		t.Fatal("pics/x.png 应在缓存")
	}
	if items := must(t, s, "."); len(items) != 1 {
		t.Fatalf("根应只剩 pics, got %v", names(items))
	}
	// SyncAll 清空墓碑（快照即权威，删除已被云端确认）
	if s.Tombstoned(ctx, "docs", time.Hour) {
		t.Fatal("SyncAll 后不应有墓碑残留")
	}
}

func TestCountAndMeta(t *testing.T) {
	s := openT2(t)
	seed(t, s)
	ctx := context.Background()

	n, err := s.Count(ctx)
	if err != nil || n != 5 {
		t.Fatalf("Count 应 5, got %d err=%v", n, err)
	}
	if err := s.SetMeta(ctx, "k", "v"); err != nil {
		t.Fatal(err)
	}
	v, err := s.GetMeta(ctx, "k")
	if err != nil || v != "v" {
		t.Fatalf("GetMeta: %q err=%v", v, err)
	}
	// 索引状态
	if !s.LastIndexed(ctx).IsZero() {
		t.Fatal("未索引过 LastIndexed 应为零值")
	}
	if err := s.StartIndexing(ctx, "full"); err != nil {
		t.Fatal(err)
	}
	if !s.IndexInterrupted(ctx) {
		t.Fatal("StartIndexing 后未 Finish 应报中断")
	}
	if err := s.FinishIndexing(ctx); err != nil {
		t.Fatal(err)
	}
	if s.IndexInterrupted(ctx) {
		t.Fatal("Finish 后不应报中断")
	}
	if s.LastIndexed(ctx).IsZero() {
		t.Fatal("Finish 后 LastIndexed 应有值")
	}
}

// TestRenameCascadesChinese 中文目录级联重命名：substr 偏移必须按字符数
// 而非字节数——此前用 len()（字节），中文前缀下后代路径被截成乱码。
func TestRenameCascadesChinese(t *testing.T) {
	s := openT2(t)
	ctx := context.Background()
	entries := []vfs.Info{
		{Path: "2026资料", Name: "2026资料", IsDir: true},
		{Path: "2026资料/合同", Name: "合同", IsDir: true},
		{Path: "2026资料/合同/风险要点.md", Name: "风险要点.md", Size: 5},
		{Path: "2026资料/纪要.md", Name: "纪要.md", Size: 6},
	}
	for _, e := range entries {
		if err := s.Put(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Rename(ctx, "2026资料", "2027档案"); err != nil {
		t.Fatal(err)
	}
	// 后代路径必须完整（中文字符按码点替换，不截断）。逐层 List 验证
	// path 与 parent 树一致（Store 无 Stat，且 List 能同时暴露乱码）。
	sub, ok, err := s.List(ctx, "2027档案")
	if err != nil || !ok || len(sub) != 2 {
		t.Fatalf("List 新目录: ok=%v n=%d err=%v", ok, len(sub), err)
	}
	deep, ok, err := s.List(ctx, "2027档案/合同")
	if err != nil || !ok || len(deep) != 1 || deep[0].Path != "2027档案/合同/风险要点.md" {
		t.Fatalf("深层后代路径不完整或乱码: ok=%v err=%v %+v", ok, err, deep)
	}
	if sub[0].Path != "2027档案/合同" && sub[1].Path != "2027档案/合同" {
		t.Fatalf("子目录 path 不对: %+v", sub)
	}
	// 旧路径全部不存在
	root, _, _ := s.List(ctx, ".")
	for _, it := range root {
		if it.Path == "2026资料" {
			t.Error("旧路径 2026资料 应已不存在")
		}
	}
}

// TestSchemaMetaSingleRow schema_meta 必须单行主键：此前无主键、每次启动
// INSERT 一行无限膨胀，多行还会让版本查询 Scan 报错。
func TestSchemaMetaSingleRow(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "test.db")
	s1, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	s1.Close()
	// 再开两次：行数不得增长
	for i := 0; i < 2; i++ {
		s2, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		s2.Close()
	}
	s3, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s3.Close()
	var n int
	if err := s3.db.QueryRow(`SELECT COUNT(*) FROM schema_meta`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("schema_meta 应单行, got %d", n)
	}
}

// TestSchemaMetaLegacyMigrate 存量库（旧表无主键、多行）打开时压缩为
// 单行主键表且版本值保留。
func TestSchemaMetaLegacyMigrate(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "test.db")
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	// 手工改造成旧形态：无主键表 + 多行
	if _, err := s.db.Exec(`DROP TABLE schema_meta;
		CREATE TABLE schema_meta (version INTEGER NOT NULL);
		INSERT INTO schema_meta (version) VALUES (1);
		INSERT INTO schema_meta (version) VALUES (1);
		INSERT INTO schema_meta (version) VALUES (1);`); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s2, err := Open(dir) // 打开即迁移
	if err != nil {
		t.Fatalf("打开存量库应成功: %v", err)
	}
	defer s2.Close()
	var n, v int
	if err := s2.db.QueryRow(`SELECT COUNT(*) FROM schema_meta`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("迁移后应单行, got %d", n)
	}
	if err := s2.db.QueryRow(`SELECT version FROM schema_meta`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	if v != schemaVersion {
		t.Fatalf("版本应保留, got %d", v)
	}
}

// TestResetForAccount 账号指纹机制：同指纹 no-op；换指纹清空条目/墓碑/
// 索引状态但保留 cred.* 凭据，下次 LastIndexed 归零走全量。
func TestResetForAccount(t *testing.T) {
	s := openT2(t)
	seed(t, s)
	ctx := context.Background()

	// 首次记录指纹（老版本升级首启）：采纳当前指纹、不清库——否则升级
	// 用户的有效索引被无谓清掉重建
	reset, err := s.ResetForAccount(ctx, "fp1")
	if err != nil || reset {
		t.Fatalf("首次应采纳指纹 reset=false, got %v err=%v", reset, err)
	}
	if n := len(must(t, s, ".")); n == 0 {
		t.Fatal("首次采纳指纹不应清条目")
	}
	// 凭据行（cred.*）保留
	if err := s.SetMeta(ctx, "cred.password", "enc"); err != nil {
		t.Fatal(err)
	}
	// 同指纹 no-op：写入新条目后 reset=false 且条目保留
	if err := s.Put(ctx, vfs.Info{Path: "keep", Name: "keep"}); err != nil {
		t.Fatal(err)
	}
	beforeKeep := len(must(t, s, "."))
	reset, err = s.ResetForAccount(ctx, "fp1")
	if err != nil || reset {
		t.Fatalf("同指纹应 no-op, got %v err=%v", reset, err)
	}
	if n := len(must(t, s, ".")); n != beforeKeep {
		t.Fatalf("同指纹不应清条目, got %d", n)
	}
	// 换指纹：再清空，cred 保留
	if v, _ := s.GetMeta(ctx, "cred.password"); v != "enc" {
		t.Fatal("前置：cred 应已写入")
	}
	if reset, err := s.ResetForAccount(ctx, "fp2"); err != nil || !reset {
		t.Fatalf("换指纹应 reset=true, got %v err=%v", reset, err)
	}
	if len(must(t, s, ".")) != 0 {
		t.Fatal("换指纹后条目应清空")
	}
	if v, _ := s.GetMeta(ctx, "cred.password"); v != "enc" {
		t.Fatal("cred.* 凭据应保留")
	}
}

// TestRenameCascadesWildcardName 回归：目录名含 LIKE 通配符（_ %）时，
// 级联删除/改名不得波及无关子树（data_2024 与 dataX2024）。
func TestRenameCascadesWildcardName(t *testing.T) {
	s := openT2(t)
	ctx := context.Background()
	for _, p := range []string{"data_2024", "data_2024/f", "dataX2024", "dataX2024/g", "pct%50", "pct%50/h"} {
		if err := s.Put(ctx, vfs.Info{Path: p, Name: base(p), IsDir: !strings.Contains(p, ".")}); err != nil {
			t.Fatal(err)
		}
	}
	// 改名 data_2024 → renamed：dataX2024 的子树不得被改写
	if err := s.Rename(ctx, "data_2024", "renamed"); err != nil {
		t.Fatal(err)
	}
	sub, ok, _ := s.List(ctx, "dataX2024")
	if !ok || len(sub) != 1 || sub[0].Path != "dataX2024/g" {
		t.Fatalf("通配符名目录的无关子树不应被改写, ok=%v sub=%+v", ok, sub)
	}
	sub, ok, _ = s.List(ctx, "renamed")
	if !ok || len(sub) != 1 || sub[0].Path != "renamed/f" {
		t.Fatalf("改名后子树应跟随, ok=%v sub=%+v", ok, sub)
	}
	// 删除 data_2024：dataX2024 不得被级联删
	if err := s.Delete(ctx, "renamed"); err != nil {
		t.Fatal(err)
	}
	if sub, ok, _ = s.List(ctx, "dataX2024"); !ok || len(sub) != 1 {
		t.Fatalf("通配符名目录的无关子树不应被级联删除")
	}
	if sub, ok, _ = s.List(ctx, "pct%50"); !ok || len(sub) != 1 {
		t.Fatalf("含 %% 的目录名不受影响")
	}
}

func base(p string) string {
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[i+1:]
	}
	return p
}
