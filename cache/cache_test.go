// Search 的 LIKE 通配符转义与墓碑清理的单元测试。
package cache

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/wangs/cloudFile/vfs"
)

func openT(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// TestSearchEscapesLikeWildcards：搜 "100%" 只命中名字含字面 "100%" 的
// 条目，不得把 % 当通配符（"100x"、"100abc" 都不该命中）。
func TestSearchEscapesLikeWildcards(t *testing.T) {
	s := openT(t)
	ctx := context.Background()
	for _, n := range []string{"100%off.txt", "100x.txt", "100abc.txt", "plain_underscore.txt", "plainxunderscore.txt"} {
		if err := s.Put(ctx, vfs.Info{Path: n, Name: n, Size: 1}); err != nil {
			t.Fatal(err)
		}
	}
	hits, err := s.Search(ctx, "100%")
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].Name != "100%off.txt" {
		t.Fatalf("搜 100%% 应只命中字面名, got %v", names(hits))
	}
	hits, err = s.Search(ctx, "plain_underscore")
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].Name != "plain_underscore.txt" {
		t.Fatalf("搜 plain_underscore 应只命中字面名, got %v", names(hits))
	}
	// 普通搜索不受影响
	hits, _ = s.Search(ctx, "100x")
	if len(hits) != 1 || hits[0].Name != "100x.txt" {
		t.Fatalf("普通搜索被破坏, got %v", names(hits))
	}
}

func names(hits []vfs.Info) []string {
	var out []string
	for _, h := range hits {
		out = append(out, h.Name)
	}
	return out
}

// TestCleanTombstones：过期的墓碑行被删除，未过期的保留。
func TestCleanTombstones(t *testing.T) {
	s := openT(t)
	ctx := context.Background()
	for _, p := range []string{"a.txt", "b.txt"} {
		if err := s.Put(ctx, vfs.Info{Path: p, Name: p, Size: 1}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Delete(ctx, "a.txt"); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, "b.txt"); err != nil {
		t.Fatal(err)
	}
	// 墓碑刚刚写入：24h 内的清理不应删任何行
	n, err := s.CleanTombstones(ctx, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("未过期墓碑不应被清理, deleted=%d", n)
	}
	// 0 秒上限：全部过期，应删 2 行
	n, err = s.CleanTombstones(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("过期墓碑应被清理, deleted=%d", n)
	}
}
