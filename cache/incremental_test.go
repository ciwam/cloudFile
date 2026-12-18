// IncrementalSync 的单元测试：用内存假 FS 模拟 123 盘行为（目录 mtime
// 随子树内容变化并传导到祖先），验证跳过判定与差量同步的正确性。
package cache

import (
	"context"
	"fmt"
	"io"
	"sort"
	"testing"
	"time"

	"github.com/wangs/cloudFile/vfs"
)

// getEntry 从缓存读单条；不存在返回 nil。
func getEntry(t *testing.T, s *Store, path string) *vfs.Info {
	t.Helper()
	infos, ok, err := s.List(context.Background(), parentOf(path))
	if err != nil || !ok {
		return nil
	}
	for _, i := range infos {
		if i.Path == path {
			return &i
		}
	}
	return nil
}

func parentOf(p string) string {
	if i := lastIndexByte(p, '/'); i >= 0 {
		return p[:i]
	}
	return "."
}

// fakeFS 内存文件系统：目录 mtime 在子树任何变化时更新自身与所有祖先
// （模拟真机实测的 123 盘行为）。时钟单调递增（+1h/次）——Delete/Rename
// 等操作若用 time.Now()，同秒内 Unix 时间戳相同会让跳过判定误命中。
type fakeFS struct {
	files map[string]*fnode // path -> 节点（含目录）
	clock int64             // 单调假时钟（unix 秒）
}

type fnode struct {
	info vfs.Info
}

func newFakeFS() *fakeFS {
	return &fakeFS{
		clock: 1000,
		files: map[string]*fnode{
			".": {info: vfs.Info{Path: ".", Name: ".", IsDir: true, ModTime: time.Unix(1000, 0)}},
		},
	}
}

// tick 前进假时钟，返回新时刻。
func (f *fakeFS) tick() time.Time {
	f.clock += 3600
	return time.Unix(f.clock, 0)
}

// touch 更新 path 及其所有祖先的 mtime。
func (f *fakeFS) touch(path string, t time.Time) {
	for {
		parent := "."
		if i := lastIndexByte(path, '/'); i >= 0 {
			parent = path[:i]
		}
		if n, ok := f.files[parent]; ok {
			n.info.ModTime = t
		}
		if parent == "." {
			return
		}
		path = parent
	}
}

func (f *fakeFS) put(path string, size int64, isDir bool, mtime time.Time) {
	name := path
	if i := lastIndexByte(path, '/'); i >= 0 {
		name = path[i+1:]
	}
	f.files[path] = &fnode{info: vfs.Info{Path: path, Name: name, Size: size, IsDir: isDir, ModTime: mtime}}
	f.touch(path, mtime)
}

func (f *fakeFS) Stat(ctx context.Context, path string) (*vfs.Info, error) {
	if n, ok := f.files[path]; ok {
		i := n.info
		return &i, nil
	}
	return nil, vfs.ErrNotExist
}

func (f *fakeFS) List(ctx context.Context, dir string) ([]vfs.Info, error) {
	if dir == "." {
		dir = ""
	}
	prefix := dir
	if prefix != "" {
		prefix += "/"
	}
	var out []vfs.Info
	for p, n := range f.files {
		if p == "." { // 根自身不是任何目录的子项
			continue
		}
		if dir == "" && !containsSlash(p) || dir != "" && len(p) > len(prefix) && p[:len(prefix)] == prefix && !containsSlash(p[len(prefix):]) {
			out = append(out, n.info)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

func containsSlash(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == '/' {
			return true
		}
	}
	return false
}

func (f *fakeFS) Walk(ctx context.Context, root string, fn func(vfs.Info) error) error {
	var paths []string
	for p := range f.files {
		if p != "." && p != root {
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)
	for _, p := range paths {
		if err := fn(f.files[p].info); err != nil {
			return err
		}
	}
	return nil
}

func (f *fakeFS) Open(ctx context.Context, path string) (io.ReadCloser, error) {
	return nil, fmt.Errorf("not implemented")
}

func (f *fakeFS) Put(ctx context.Context, path string, r io.Reader, size int64, conflict vfs.Conflict) (*vfs.Info, error) {
	f.put(path, size, false, f.tick())
	i := f.files[path].info
	return &i, nil
}

func (f *fakeFS) MkdirAll(ctx context.Context, path string) error {
	f.put(path, 0, true, f.tick())
	return nil
}

func (f *fakeFS) Rename(ctx context.Context, oldPath, newPath string) error {
	n, ok := f.files[oldPath]
	if !ok {
		return vfs.ErrNotExist
	}
	delete(f.files, oldPath)
	n.info.Path = newPath
	f.files[newPath] = n
	f.touch(newPath, f.tick())
	return nil
}

func (f *fakeFS) Delete(ctx context.Context, path string) error {
	if _, ok := f.files[path]; !ok {
		return vfs.ErrNotExist
	}
	delete(f.files, path)
	// 级联删子树
	for p := range f.files {
		if len(p) > len(path)+1 && p[:len(path)+1] == path+"/" {
			delete(f.files, p)
		}
	}
	f.touch(path, f.tick())
	return nil
}

var _ = vfs.FS((*fakeFS)(nil))

func pathsOf(infos []vfs.Info) []string {
	out := make([]string, len(infos))
	for i, e := range infos {
		out[i] = e.Path
	}
	return out
}

func assertPaths(t *testing.T, got, want []string) {
	t.Helper()
	sort.Strings(got)
	sort.Strings(want)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("路径不一致\ngot:  %v\nwant: %v", got, want)
	}
}

func dumpCache(t *testing.T, s *Store) []string {
	t.Helper()
	all, err := s.DumpAll()
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, len(all))
	for i, row := range all {
		fmt.Sscanf(row, "%s", &out[i])
	}
	return out
}

// 建标准测试树：
//
//	a/        (dir, f1.txt)
//	b/        (dir)
//	b/c/      (dir, deep.txt)
func seedTree(f *fakeFS, t0 time.Time) {
	f.put("a", 0, true, t0)
	f.put("b", 0, true, t0)
	f.put("b/c", 0, true, t0)
	f.put("a/f1.txt", 10, false, t0)
	f.put("b/c/deep.txt", 20, false, t0)
}

// TestIncrementalNoChange 无变化时全部跳过，缓存内容不变。
func TestIncrementalNoChange(t *testing.T) {
	f := newFakeFS()
	t0 := time.Unix(1000, 0)
	seedTree(f, t0)
	s := openT(t)
	ctx := context.Background()

	// 先全量入缓存
	var all []vfs.Info
	if err := f.Walk(ctx, ".", func(i vfs.Info) error { all = append(all, i); return nil }); err != nil {
		t.Fatal(err)
	}
	if err := s.SyncAll(ctx, all, nil); err != nil {
		t.Fatal(err)
	}

	res, err := s.IncrementalSync(ctx, f, ".", nil)
	if err != nil {
		t.Fatal(err)
	}
	// a、b 在根层被评估并跳过；b/c 因 b 跳过而未被评估（不计入 Skipped）
	if res.Skipped != 2 {
		t.Fatalf("无变化应跳过 a、b, got %+v", res)
	}
	if res.Visited != 1 || res.Scanned != 1 {
		t.Fatalf("只应扫描根, got %+v", res)
	}
	if res.Added != 0 || res.Removed != 0 {
		t.Fatalf("无变化不应有增删, got %+v", res)
	}
	assertPaths(t, dumpCache(t, s), pathsOf(all))
}

// TestIncrementalDeepModify 深层文件修改：只下潜变化支，无关分支跳过。
func TestIncrementalDeepModify(t *testing.T) {
	f := newFakeFS()
	t0 := time.Unix(1000, 0)
	seedTree(f, t0)
	s := openT(t)
	ctx := context.Background()
	var all []vfs.Info
	f.Walk(ctx, ".", func(i vfs.Info) error { all = append(all, i); return nil })
	s.SyncAll(ctx, all, nil)

	// 修改深层文件，b/c 的 mtime 及祖先 b、根变化；a 不变
	t1 := t0.Add(5 * time.Minute)
	f.put("b/c/deep.txt", 99, false, t1)

	res, err := s.IncrementalSync(ctx, f, ".", nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Skipped != 1 { // 只有 a 跳过
		t.Fatalf("应只跳过 a, got skipped=%d visited=%d", res.Skipped, res.Visited)
	}
	// Added=3：deep.txt 更新 + 目录 b、b/c 自身 mtime 更新（必须写回，
	// 否则下次跳过判定用旧 mtime 误判）
	if res.Added != 3 {
		t.Fatalf("应更新 3 条（deep.txt+b+b/c 的 mtime）, got %+v", res)
	}
	// 缓存中 deep.txt 的新大小
	if e := getEntry(t, s, "b/c/deep.txt"); e == nil || e.Size != 99 {
		t.Fatalf("deep.txt 应更新为 99, got %+v", e)
	}
}

// TestIncrementalAddRemoveRename 增、删、重命名各验证一遍。
func TestIncrementalAddRemoveRename(t *testing.T) {
	f := newFakeFS()
	t0 := time.Unix(1000, 0)
	seedTree(f, t0)
	s := openT(t)
	ctx := context.Background()
	var all []vfs.Info
	f.Walk(ctx, ".", func(i vfs.Info) error { all = append(all, i); return nil })
	s.SyncAll(ctx, all, nil)

	// 新增 a/f2.txt
	t1 := t0.Add(time.Minute)
	f.put("a/f2.txt", 5, false, t1)
	res, err := s.IncrementalSync(ctx, f, ".", nil)
	if err != nil {
		t.Fatal(err)
	}
	// Added=2：f2.txt 新增 + 目录 a 自身 mtime 更新（写回供下次跳过判定）
	if res.Added != 2 {
		t.Fatalf("新增 1 条 + 目录 mtime 更新, got %+v", res)
	}
	if getEntry(t, s, "a/f2.txt") == nil {
		t.Fatalf("a/f2.txt 应在缓存: %v", err)
	}

	// 删除 a/f2.txt（目录 mtime 变化）
	f.Delete(ctx, "a/f2.txt")
	res, err = s.IncrementalSync(ctx, f, ".", nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Removed != 1 {
		t.Fatalf("删除 1 条, got %+v", res)
	}
	if getEntry(t, s, "a/f2.txt") != nil {
		t.Fatalf("a/f2.txt 应已从缓存删除")
	}

	// 重命名 a/f1.txt -> a/f1r.txt
	f.Rename(ctx, "a/f1.txt", "a/f1r.txt")
	res, err = s.IncrementalSync(ctx, f, ".", nil)
	if err != nil {
		t.Fatal(err)
	}
	// +2（f1r.txt + 目录 a mtime 更新）-1（f1.txt）
	if res.Added != 2 || res.Removed != 1 {
		t.Fatalf("重命名=+2-1（含目录 mtime 更新）, got %+v", res)
	}
	if getEntry(t, s, "a/f1r.txt") == nil {
		t.Fatal("a/f1r.txt 应在缓存")
	}
	if getEntry(t, s, "a/f1.txt") != nil {
		t.Fatal("a/f1.txt 应已删除")
	}
}

// TestIncrementalDirRemoved 云端整个子目录被删除：级联清缓存。
func TestIncrementalDirRemoved(t *testing.T) {
	f := newFakeFS()
	t0 := time.Unix(1000, 0)
	seedTree(f, t0)
	s := openT(t)
	ctx := context.Background()
	var all []vfs.Info
	f.Walk(ctx, ".", func(i vfs.Info) error { all = append(all, i); return nil })
	s.SyncAll(ctx, all, nil)

	f.Delete(ctx, "b") // 整支删除
	res, err := s.IncrementalSync(ctx, f, ".", nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Removed != 3 { // b, b/c, b/c/deep.txt
		t.Fatalf("应级联删 3 条, got %+v", res)
	}
	assertPaths(t, dumpCache(t, s), []string{"a", "a/f1.txt"})
}

// TestIncrementalEmptyCache 缓存为空时增量等价全量。
func TestIncrementalEmptyCache(t *testing.T) {
	f := newFakeFS()
	t0 := time.Unix(1000, 0)
	seedTree(f, t0)
	s := openT(t)
	ctx := context.Background()

	res, err := s.IncrementalSync(ctx, f, ".", nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Added != 5 || res.Total != 5 {
		t.Fatalf("空缓存应全量写入 5 条, got %+v", res)
	}
	assertPaths(t, dumpCache(t, s), []string{"a", "a/f1.txt", "b", "b/c", "b/c/deep.txt"})
}

// TestIncrementalNeverIndexedDir 缓存只有目录壳（无子记录）时即使 mtime
// 一致也要下潜补齐——ClearDir 手动刷新只重写第一层，无此条件会让子树
// 永久脱离索引。
func TestIncrementalNeverIndexedDir(t *testing.T) {
	f := newFakeFS()
	t0 := time.Unix(1000, 0)
	seedTree(f, t0)
	s := openT(t)
	ctx := context.Background()

	// 模拟中断：只索引到 a、b 一层（b/c 及其内容没进缓存），b 的 mtime
	// 与云端一致
	var part []vfs.Info
	for _, p := range []string{"a", "b", "a/f1.txt"} {
		part = append(part, f.files[p].info)
	}
	s.SyncAll(ctx, part, nil)

	res, err := s.IncrementalSync(ctx, f, ".", nil)
	if err != nil {
		t.Fatal(err)
	}
	// b 的 mtime 未变但缓存无其子记录（只有壳）：新逻辑下潜补齐——
	// 否则手动刷新（ClearDir 只重写第一层）留下的空壳会让子树永久
	// 脱离索引。a 有完整子记录仍跳过。
	if res.Skipped != 1 {
		t.Fatalf("a 应凭 mtime+子记录跳过, got %+v", res)
	}
	if res.Total != 5 {
		t.Fatalf("b 的缺失子树应被补齐, got %+v", res)
	}
	if getEntry(t, s, "b/c/deep.txt") == nil {
		t.Fatal("b/c/deep.txt 应被补齐（壳检测触发下潜）")
	}
}

// TestIncrementalCacheAhead 缓存有云端没有的条目（云端被外部删除）时清除。
func TestIncrementalCacheAhead(t *testing.T) {
	f := newFakeFS()
	t0 := time.Unix(1000, 0)
	seedTree(f, t0)
	s := openT(t)
	ctx := context.Background()
	var all []vfs.Info
	f.Walk(ctx, ".", func(i vfs.Info) error { all = append(all, i); return nil })
	s.SyncAll(ctx, all, nil)

	// 缓存多一条幽灵（模拟云端已删但缓存残留）
	ghost := vfs.Info{Path: "ghost.txt", Name: "ghost.txt", Size: 1, ModTime: t0}
	if err := s.Put(ctx, ghost); err != nil {
		t.Fatal(err)
	}
	res, err := s.IncrementalSync(ctx, f, ".", nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Removed != 1 {
		t.Fatalf("应删除幽灵 1 条, got %+v", res)
	}
	if getEntry(t, s, "ghost.txt") != nil {
		t.Fatal("ghost.txt 应已删除")
	}
}

// TestIncrementalAfterInterrupt 中断态缓存（indexing=1、indexed_at 已有）
// 走增量修补：entries 表是上次成功索引的完整快照（SyncAll 单事务，中断
// 即未提交），增量逐层比对云端可直接补差，不应要求全量重建。
func TestIncrementalAfterInterrupt(t *testing.T) {
	f := newFakeFS()
	t0 := time.Unix(1000, 0)
	seedTree(f, t0)
	s := openT(t)
	ctx := context.Background()

	// 上一次成功索引：完整快照 + FinishIndexing
	var all []vfs.Info
	if err := f.Walk(ctx, ".", func(i vfs.Info) error { all = append(all, i); return nil }); err != nil {
		t.Fatal(err)
	}
	if err := s.SyncAll(ctx, all, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishIndexing(ctx); err != nil {
		t.Fatal(err)
	}

	// 中断：某次索引开始后程序退出（只留下 indexing=1）
	if err := s.StartIndexing(ctx, "full"); err != nil {
		t.Fatal(err)
	}
	if !s.IndexInterrupted(ctx) {
		t.Fatal("应处于中断态")
	}

	// 云端在中断期间新增一个文件（根层）
	f.put("a/new-after-crash.txt", 42, false, time.Unix(2000, 0))

	// 启动决策：LastIndexed 非零（有完整快照）→ 走增量，而非全量。
	// 这里直接验证增量修补的正确性：补齐差异 + 清中断标志。
	res, err := s.IncrementalSync(ctx, f, ".", nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.FullSync {
		t.Fatal("增量不应回退全量")
	}
	// 新文件 + 其父目录 a（云端 mtime 变化触发的条目刷新）
	if res.Added != 2 {
		t.Fatalf("应更新 2 项（新文件 + 父目录 mtime）, got %+v", res)
	}
	if s.IndexInterrupted(ctx) {
		t.Fatal("增量完成后中断标志应已清除")
	}
	if s.LastIndexed(ctx).IsZero() {
		t.Fatal("增量完成后应有完成时间")
	}
	assertPaths(t, dumpCache(t, s), append(pathsOf(all), "a/new-after-crash.txt"))
}

// TestIncrementalInterruptedNeedsFull 增量校验（写入逐条即时提交）中断后，
// 缓存处于部分状态：IndexInterruptedMode 应报告 "incr"，启动流程据此走
// 全量重建而非增量修补（增量修补会被已更新的目录 mtime 跳过缺失子树）。
func TestIncrementalInterruptedNeedsFull(t *testing.T) {
	f := newFakeFS()
	t0 := time.Unix(1000, 0)
	seedTree(f, t0)
	s := openT(t)
	ctx := context.Background()

	// 上次全量成功
	var all []vfs.Info
	f.Walk(ctx, ".", func(i vfs.Info) error { all = append(all, i); return nil })
	s.SyncAll(ctx, all, nil)
	s.FinishIndexing(ctx)

	// 本次增量校验开始后中断：StartIndexing(incr) 后 FinishIndexing 未调
	if err := s.StartIndexing(ctx, "incr"); err != nil {
		t.Fatal(err)
	}
	if mode := s.IndexInterruptedMode(ctx); mode != "incr" {
		t.Fatalf("中断模式应为 incr, got %q", mode)
	}

	// 全量中断的对照：mode=full
	if err := s.StartIndexing(ctx, "full"); err != nil {
		t.Fatal(err)
	}
	if mode := s.IndexInterruptedMode(ctx); mode != "full" {
		t.Fatalf("中断模式应为 full, got %q", mode)
	}

	// 旧库无 mode 记录：保守按 full
	if err := s.setMeta(ctx, "indexing", "1"); err != nil {
		t.Fatal(err)
	}
	_, _ = s.db.ExecContext(ctx, `DELETE FROM meta WHERE key='indexing_mode'`)
	if mode := s.IndexInterruptedMode(ctx); mode != "full" {
		t.Fatalf("旧库无 mode 应保守按 full, got %q", mode)
	}
}

// TestIncrementalDirFileFlip 目录↔文件类型翻转：Put 覆盖行本身，但旧目录
// 的子行（parent 指向它）不会被"云端没有"的删除逻辑清掉（该层 cloudSet
// 只列本层，子行在本层之外）——必须显式级联删，否则子行永久污染搜索。
func TestIncrementalDirFileFlip(t *testing.T) {
	f := newFakeFS()
	t0 := time.Unix(1000, 0)
	seedTree(f, t0)
	s := openT(t)
	ctx := context.Background()
	var all []vfs.Info
	f.Walk(ctx, ".", func(i vfs.Info) error { all = append(all, i); return nil })
	s.SyncAll(ctx, all, nil)

	// 云端把目录 b（含 b/c、b/c/deep.txt）替换为同名文件
	f.Delete(ctx, "b")
	f.put("b", 777, false, t0.Add(time.Minute))

	if _, err := s.IncrementalSync(ctx, f, ".", nil); err != nil {
		t.Fatal(err)
	}
	// 级联删发生在差异循环（不计入 Removed），用缓存状态断言
	if e := getEntry(t, s, "b/c/deep.txt"); e != nil {
		t.Fatalf("b/c/deep.txt 应随类型翻转级联删除, got %+v", *e)
	}
	if e := getEntry(t, s, "b/c"); e != nil {
		t.Fatalf("b/c 应已删除, got %+v", *e)
	}
	if e := getEntry(t, s, "b"); e == nil || e.IsDir || e.Size != 777 {
		t.Fatalf("b 应为 777 字节文件, got %+v", e)
	}
}
