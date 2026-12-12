package cache

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

// TestMigratePreservesCredMeta：schema 版本不符整库重建时，meta 表里的
// 凭据（cred.*）必须保留——打包版用户没有 .env.local，丢了即锁死。
func TestMigratePreservesCredMeta(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "test.db")
	s, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	// 存凭据 + 索引进度
	ctx := context.Background()
	if err := s.SetMeta(ctx, "cred.server", "https://example.com"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetMeta(ctx, "cred.password.enc", "xx cipher xx"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetMeta(ctx, "indexing", "1"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetMeta(ctx, "indexed_at", "12345"); err != nil {
		t.Fatal(err)
	}
	s.Close()

	// 用更低版本号的直连连接模拟旧库
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`UPDATE schema_meta SET version = ?`, schemaVersion-1); err != nil {
		t.Fatal(err)
	}
	raw.Close()

	// 重新打开：应触发重建
	s2, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	for _, key := range []string{"cred.server", "cred.password.enc"} {
		v, err := s2.GetMeta(ctx, key)
		if err != nil || v == "" {
			t.Fatalf("重建后凭据 %s 丢失: %q %v", key, v, err)
		}
	}
	if v, _ := s2.GetMeta(ctx, "indexing"); v != "" {
		t.Fatalf("索引进度应随重建清空, got %q", v)
	}
}
