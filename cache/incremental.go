// 增量索引：利用 123 盘目录 mtime 随子树内容变化并传导到祖先的特性
// （真机实测：深层文件增/删/改，父目录到根的 mtime 全部更新），从根
// 逐层 List，目录 mtime 与缓存一致则整支子树跳过——日常校验只扫描
// 有变化的分支，7 万条目的网盘从全量 38 分钟降到秒级（无变化时）。
package cache

import (
	"context"

	"github.com/wangs/cloudFile/vfs"
)

// IncrResult 增量同步结果统计。
type IncrResult struct {
	Scanned  int // 实际 List 过的目录数
	Visited  int // 下潜的目录数（mtime 变化或新目录）
	Skipped  int // mtime 未变整支跳过的目录数
	Added    int // 新增/更新的条目数
	Removed  int // 删除的条目数
	Total    int // 同步后缓存总条目数
	FullSync bool // 回退全量的原因非空时为 true
}

// IncrementalSync 增量同步：从 root 逐层比对，目录 mtime 未变整支跳过。
// 收尾删除"未访问分支"中云端已不存在的条目（下潜过的分支由逐层比对
// 处理删除）。跳过判定为保守的乐观策略：mtime 相同即认为子树未变——
// 若服务端改内容不更新目录 mtime 会漏检，下次全量兜底（手动重建索引
// 仍走全量）。
//
// root "." 表示从缓存根开始。伪代码：
//
//	walk(dir):
//	  cloud = List(dir)                    // 一次 PROPFIND
//	  scanned++
//	  应用本层差异（新增/更新/删除，带墓碑检查）
//	  visited++
//	  for 子目录 d:
//	    if 缓存有 d 且 d.ModTime == 云端 d.ModTime 且 缓存中有其子目录记录: skipped++（不下潜）
//	    else: walk(d)
func (s *Store) IncrementalSync(ctx context.Context, fs vfs.FS, root string, progress func(done int)) (IncrResult, error) {
	res := IncrResult{}
	if err := s.StartIndexing(ctx, "incr"); err != nil {
		return res, err
	}
	defer func() {
		if !res.FullSync {
			_ = s.FinishIndexing(ctx)
		}
	}()

	// dirState: 目录 path -> 缓存中的 mtime（未下潜判定用）。
	// walk 返回该目录的云端子项列表里各子目录的 mtime（下发判定时与缓存比对）。
	var walk func(dir string) error
	walk = func(dir string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		cloud, err := fs.List(ctx, dir)
		if err != nil {
			return err
		}
		res.Scanned++
		res.Visited++

		cloudSet := map[string]vfs.Info{}
		for _, e := range cloud {
			cloudSet[e.Path] = e
		}
		cached, _, err := s.List(ctx, dir)
		if err != nil {
			return err
		}
		cachedSet := map[string]vfs.Info{}
		for _, c := range cached {
			cachedSet[c.Path] = c
		}
		// 本层差异：云端有的写进缓存（墓碑内的新条目可能是删后重建，直接写）。
		// 目录↔文件类型翻转时先级联删旧子树——Put 只覆盖该行，子行残留会
		// 永久污染搜索结果（SyncAll 全快照无此问题，增量必须自己清）。
		for _, e := range cloud {
			c, ok := cachedSet[e.Path]
			if ok && c.Size == e.Size && c.ETag == e.ETag && c.IsDir == e.IsDir &&
				c.ModTime.Unix() == e.ModTime.Unix() {
				continue
			}
			if ok && c.IsDir != e.IsDir {
				if err := s.Delete(ctx, e.Path); err != nil {
					return err
				}
			}
			if err := s.Put(ctx, e); err != nil {
				return err
			}
			res.Added++
			if progress != nil {
				progress(res.Added)
			}
		}
		// 云端没有的缓存条目：删除（级联删除子树 + 墓碑防校验写回）。
		// 注意下潜前先应用删除，防止把已删目录当作"未变"跳过。
		// 最终一致性防护：123 盘的 PROPFIND 有 ~2s 残留窗口与限流静默
		// 截断（单次 List 可能漏掉新目录）——删除前重新 List 二次确认，
		// 两次都看不到才删（与 verifyDirOnce 的双重确认同一思想）。
		for _, c := range cached {
			if _, ok := cloudSet[c.Path]; !ok {
				if c.IsDir {
					recheck, err := fs.List(ctx, dir)
					if err == nil {
						found := false
						for _, e := range recheck {
							if e.Path == c.Path {
								found = true
								break
							}
						}
						if found {
							continue // 二次可见：首次 List 是残留/截断，不删
						}
					}
				}
				n0, _ := s.Count(ctx)
				if err := s.Delete(ctx, c.Path); err != nil {
					return err
				}
				n1, _ := s.Count(ctx)
				res.Removed += n0 - n1
			}
		}
		// 子目录下潜判定：mtime 相同且缓存里确有其子记录才整支跳过
		// （伪代码第三条件）。缺"缓存有子记录"检查的场景：手动刷新
		// ClearDir 清掉目录全部后代只重写第一层——重写的子目录行带云端
		// 当前 mtime，若无此条件则下次增量把"只有壳没有内容"的子树永久
		// 跳过（搜索/索引看不到，直到 mtime 变化或全量重建）。
		for _, e := range cloud {
			if !e.IsDir {
				continue
			}
			if c, ok := cachedSet[e.Path]; ok && c.ModTime.Unix() == e.ModTime.Unix() {
				kids, _, kerr := s.List(ctx, e.Path)
				if kerr == nil && len(kids) > 0 {
					res.Skipped++
					continue
				}
				// 缓存无子记录（空壳或空目录）：下潜确认
			}
			if err := walk(e.Path); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(root); err != nil {
		res.FullSync = true
		return res, err
	}
	// 清墓碑：增量路径删除时留下的墓碑此时已无对应校验逻辑会写回的场景
	// （SyncAll 才清），保守起见这里不清，由启动流程的 CleanTombstones 过期清理。

	n, err := s.Count(ctx)
	if err != nil {
		return res, err
	}
	res.Total = n
	return res, nil
}
