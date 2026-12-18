// Package cache 实现云端目录的本地 SQLite 缓存：全量索引、写穿更新、
// 进目录单层校验。缓存只是加速层，以云端为准。
package cache

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	_ "modernc.org/sqlite"

	"github.com/wangs/cloudFile/vfs"
)

// schemaVersion 缓存表结构版本；不符则整库重建。
const schemaVersion = 3

// Store 本地缓存。
type Store struct {
	db *sql.DB
}

func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // modernc/sqlite 并发写限制
	s := &Store{db: db}
	if err := s.init(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) init() error {
	if _, err := s.db.Exec(`PRAGMA journal_mode=WAL; PRAGMA synchronous=NORMAL;`); err != nil {
		return err
	}
	// 存量库的 schema_meta 无主键（每次启动 INSERT 一行，无限膨胀）：
	// 重建为单行主键表，保留任意一行的版本值。建表前的兼容迁移。
	var cols []string
	rows, err := s.db.Query(`PRAGMA table_info(schema_meta)`)
	if err == nil {
		for rows.Next() {
			var cid int
			var name, typ string
			var notNull, pk int
			var dflt interface{}
			if rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk) == nil {
				cols = append(cols, name)
			}
		}
		rows.Close()
	}
	hasID := false
	for _, c := range cols {
		if c == "id" {
			hasID = true
		}
	}
	if len(cols) > 0 && !hasID {
		// 旧表：压缩到一行并重建为主键表
		if _, err := s.db.Exec(`CREATE TABLE schema_meta_new (id INTEGER PRIMARY KEY CHECK (id = 1), version INTEGER NOT NULL);
			INSERT INTO schema_meta_new (id, version) SELECT 1, version FROM schema_meta LIMIT 1;
			DROP TABLE schema_meta;
			ALTER TABLE schema_meta_new RENAME TO schema_meta;`); err != nil {
			return err
		}
	}
	var v int
	err = s.db.QueryRow(`SELECT version FROM schema_meta LIMIT 1`).Scan(&v)
	switch {
	case err == nil && v == schemaVersion:
		// 版本匹配仍补一遍建表（防历史半迁移状态：版本行在、表缺失）
		_, err = s.db.Exec(createTables)
		return err
	case err == nil && v != schemaVersion:
		// 版本不符，重建缓存表。凭据密文也在 meta 表（cred.* 键）——
		// 打包版用户没有 .env.local，重建丢凭据即应用锁死，必须保留。
		// meta 里除凭据外的索引进度键随重建一起清掉。
		if _, err := s.db.Exec(`DROP TABLE IF EXISTS entries; DROP TABLE IF EXISTS tombstones; DROP TABLE IF EXISTS schema_meta;`); err != nil {
			return err
		}
		// meta 表重建为仅含 cred.* 行
		if _, err := s.db.Exec(`CREATE TABLE meta_new (key TEXT NOT NULL PRIMARY KEY, value TEXT NOT NULL);
			INSERT INTO meta_new SELECT key, value FROM meta WHERE key LIKE 'cred.%';
			DROP TABLE meta;
			ALTER TABLE meta_new RENAME TO meta;`); err != nil {
			return err
		}
	case err != nil:
		// 首次建库
	}
	if _, err := s.db.Exec(createTables); err != nil {
		return err
	}
	// 版本行 upsert（主键 id=1）：此前无主键、每次启动 INSERT 一行，
	// 版本行随启动次数无限增长且多行让 Scan 报错
	_, err = s.db.Exec(`INSERT INTO schema_meta (id, version) VALUES (1, ?)
		ON CONFLICT(id) DO UPDATE SET version = excluded.version`, schemaVersion)
	return err
}

const createTables = `
CREATE TABLE IF NOT EXISTS schema_meta (id INTEGER PRIMARY KEY CHECK (id = 1), version INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS entries (
	parent TEXT NOT NULL,        -- 父目录 vpath，根子项的 parent 为 ''
	name TEXT NOT NULL,
	path TEXT NOT NULL PRIMARY KEY,  -- 完整 vpath（相对根），根为 '.'
	size INTEGER NOT NULL,
	is_dir INTEGER NOT NULL,
	mod_time INTEGER NOT NULL,   -- unix seconds
	etag TEXT NOT NULL DEFAULT '',
	indexed_at INTEGER NOT NULL  -- 索引时间
);
CREATE INDEX IF NOT EXISTS idx_entries_parent ON entries(parent);
CREATE TABLE IF NOT EXISTS tombstones (
	path TEXT NOT NULL PRIMARY KEY,  -- 被删除的 vpath
	deleted_at INTEGER NOT NULL      -- unix seconds
);
CREATE TABLE IF NOT EXISTS meta (
	key TEXT NOT NULL PRIMARY KEY,   -- indexing / indexed_at / entry_count
	value TEXT NOT NULL
);`

// Info 转换vfs.Info → 行。
func upsertStmt() string {
	return `INSERT INTO entries (parent, name, path, size, is_dir, mod_time, etag, indexed_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(path) DO UPDATE SET
	parent=excluded.parent, name=excluded.name, size=excluded.size,
	is_dir=excluded.is_dir, mod_time=excluded.mod_time, etag=excluded.etag,
	indexed_at=excluded.indexed_at`
}

// Rebuild 全量重建索引：清空后写入整棵树。
func (s *Store) Rebuild(ctx context.Context, fs vfs.FS, progress func(done int), onError func(path string, err error) error) error {
	if _, err := s.db.Exec(`DELETE FROM entries;`); err != nil {
		return err
	}
	done := 0
	err := fs.Walk(ctx, ".", func(i vfs.Info) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.Put(ctx, i); err != nil {
			if onError != nil {
				return onError(i.Path, err)
			}
			return err
		}
		done++
		if progress != nil {
			progress(done)
		}
		return nil
	})
	return err
}

// Put 写入/更新单条记录（写穿用）。
func (s *Store) Put(ctx context.Context, i vfs.Info) error {
	parent := vfsParent(i.Path)
	_, err := s.db.ExecContext(ctx, upsertStmt(),
		parent, i.Name, i.Path, i.Size, boolInt(i.IsDir), i.ModTime.Unix(), i.ETag, time.Now().Unix())
	return err
}

// likeEscape 转义路径里的 LIKE 通配符（配合 SQL 的 ESCAPE '\' 子句）——
// 未转义时目录名含 %/_（如 data_2024）会让级联删除/改名波及无关子树。
func likeEscape(dir string) string {
	if dir == "." || dir == "" {
		return ""
	}
	return strings.NewReplacer("\\", "\\\\", "%", "\\%", "_", "\\_").Replace(dir)
}

// Delete 删除记录；目录时级联删除所有后代。
func (s *Store) Delete(ctx context.Context, path string) error {
	esc := likeEscape(path)
	prefix := esc + "/%"
	// 墓碑：123 盘 LIST 最终一致性会让已删条目在 PROPFIND 结果里残留数分钟，
	// 记录删除以防 verify 把残留当作"新增"重新写回缓存（列表闪烁的根源）。
	if path != "." {
		_, _ = s.db.ExecContext(ctx,
			`INSERT INTO tombstones (path, deleted_at) VALUES (?, ?)
			 ON CONFLICT(path) DO UPDATE SET deleted_at=excluded.deleted_at`,
			path, time.Now().Unix())
	}
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM entries WHERE path = ? OR (path LIKE ? ESCAPE '\' AND path <> ?)`, path, prefix, path)
	return err
}

// Tombstoned 报告 path 是否在近期（maxAge 内）被删除过。
func (s *Store) Tombstoned(ctx context.Context, path string, maxAge time.Duration) bool {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM tombstones WHERE path = ? AND deleted_at > ?`,
		path, time.Now().Add(-maxAge).Unix()).Scan(&n)
	return err == nil && n > 0
}

// ClearDir 清空某目录（含其全部子树）的缓存条目与墓碑：手动刷新强制以
// 云端为准时用，防止墓碑把云端真实存在的条目挡在外面。
func (s *Store) ClearDir(ctx context.Context, dir string) error {
	esc := likeEscape(dir)
	prefix := esc + "/%"
	// 根目录：parent='' 是第一层；parent='.' 不存在（根子项 parent 为 ''）
	if dir == "." || dir == "" {
		if _, err := s.db.ExecContext(ctx,
			`DELETE FROM entries WHERE parent = ?`, ""); err != nil {
			return err
		}
		if _, err := s.db.ExecContext(ctx, `DELETE FROM tombstones`); err != nil {
			return err
		}
		return nil
	}
	if _, err := s.db.ExecContext(ctx,
		`DELETE FROM entries WHERE parent = ? OR path = ? OR (path LIKE ? ESCAPE '\' AND path <> ?)`, dir, dir, prefix, dir); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM tombstones WHERE path = ? OR (path LIKE ? ESCAPE '\' AND path <> ?)`, dir, prefix, dir)
	return err
}

// Rename 重命名：目录时级联更新所有后代路径（parent_id 树下只改受影响行的 path 与 parent）。
func (s *Store) Rename(ctx context.Context, oldPath, newPath string) error {
	oldEsc := likeEscape(oldPath)
	oldPrefix := oldEsc + "/%"
	newPrefix := newPath + "/"
	if oldPath == "." {
		oldPrefix = "/%"
	}
	// 1. 更新后代：path/parent 前缀整段替换（"/old" → "/new"）。substr
	// 偏移按 SQLite 字符语义（UTF-8 码点）计——Go len 是字节数，中文目录
	// 名两者不等，用字节长度会把后代路径截成乱码。substr 从第 skip 个
	// 字符起（1 基），oldPath 加斜杠共 RuneCount+1 个字符，其后第一个
	// 后代字符位于 RuneCount+2。
	skip := utf8.RuneCountInString(oldPath) + 2
	_, err := s.db.ExecContext(ctx, `
UPDATE entries SET
	path = ? || substr(path, ?),
	parent = CASE
		WHEN parent = ? THEN ?
		ELSE ? || substr(parent, ?)
	END
WHERE (path LIKE ? ESCAPE '\' AND path <> ?) OR parent = ? OR (parent LIKE ? ESCAPE '\' AND parent <> ?)`,
		newPrefix, skip, oldPath, newPath,
		newPrefix, skip,
		oldPrefix, oldPath,
		oldPath,
		oldPrefix, oldPath, oldEsc)
	if err != nil {
		return err
	}
	// 2. 更新目标自身
	parent := vfsParent(newPath)
	name := newPath
	if i := lastIndexByte(newPath, '/'); i >= 0 {
		name = newPath[i+1:]
	}
	_, err = s.db.ExecContext(ctx,
		`UPDATE entries SET path=?, parent=?, name=? WHERE path=?`,
		newPath, parent, name, oldPath)
	return err
}

// List 读缓存的目录子项。ok=false 表示缓存无此目录记录（未索引或被清）。
// 注意：空目录与未索引都返回空切片，用 HasDir 区分。
func (s *Store) List(ctx context.Context, dir string) ([]vfs.Info, bool, error) {
	if dir == "." {
		dir = ""
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT path, name, size, is_dir, mod_time, etag FROM entries WHERE parent = ? ORDER BY is_dir DESC, name`, dir)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	var out []vfs.Info
	for rows.Next() {
		var i vfs.Info
		var isDir int
		var mod int64
		if err := rows.Scan(&i.Path, &i.Name, &i.Size, &isDir, &mod, &i.ETag); err != nil {
			return nil, false, err
		}
		i.IsDir = isDir == 1
		i.ModTime = time.Unix(mod, 0)
		out = append(out, i)
	}
	ok, err := s.HasDir(ctx, dir)
	if err != nil {
		return nil, false, err
	}
	return out, ok, nil
}

// HasDir 缓存中是否存在该目录（或根已索引过）。
func (s *Store) HasDir(ctx context.Context, dir string) (bool, error) {
	if dir == "." || dir == "" {
		// 空库视为未索引：根命中以有任何条目为准（空目录云端极罕见，
		// 而误判命中会永远显示空列表）
		var n int
		err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM entries`).Scan(&n)
		return n > 0, err
	}
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM entries WHERE path = ? AND is_dir = 1`, dir).Scan(&n)
	return n > 0, err
}

// Search 按名称模糊搜索（LIKE，含子目录）。
// escapeLike 把用户输入转义成 LIKE 字面量：% 和 _ 在 LIKE 里是通配符，
// 不转义的话搜 "100%" 会命中 "100x" 这类。ESC 指定反斜杠为转义符。
func escapeLike(q string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(q)
}

func (s *Store) Search(ctx context.Context, query string) ([]vfs.Info, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT path, name, size, is_dir, mod_time, etag FROM entries
WHERE name LIKE '%' || ? || '%' ESCAPE '\' COLLATE NOCASE
ORDER BY is_dir DESC, name LIMIT 500`, escapeLike(query))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []vfs.Info
	for rows.Next() {
		var i vfs.Info
		var isDir int
		var mod int64
		if err := rows.Scan(&i.Path, &i.Name, &i.Size, &isDir, &mod, &i.ETag); err != nil {
			return nil, err
		}
		i.IsDir = isDir == 1
		i.ModTime = time.Unix(mod, 0)
		out = append(out, i)
	}
	return out, rows.Err()
}

// Count 总条目数。
func (s *Store) Count(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM entries`).Scan(&n)
	return n, err
}

// ---------- 索引状态 ----------

// setMeta / getMeta 读写 meta 表。
func (s *Store) setMeta(ctx context.Context, key, val string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO meta (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
		key, val)
	return err
}

func (s *Store) getMeta(ctx context.Context, key string) (string, error) {
	var v string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, key).Scan(&v)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return v, err
}

// StartIndexing 标记索引开始（mode: "full"/"incr"）；程序意外退出后标志
// 残留，下次启动据此重索引——且区分中断的是哪种：全量的 SyncAll 单事务
// 中断即未提交，entries 仍是上次完整快照，可增量修补；增量的写入是逐条
// 即时提交的，中断后缓存处于部分状态（半写层 + 已更新的目录 mtime 可能
// 让重跑增量跳过缺失子树），必须全量重建。
func (s *Store) StartIndexing(ctx context.Context, mode string) error {
	if mode != "full" && mode != "incr" {
		mode = "full"
	}
	if err := s.setMeta(ctx, "indexing", "1"); err != nil {
		return err
	}
	return s.setMeta(ctx, "indexing_mode", mode)
}

// IndexInterruptedMode 中断的索引是全量还是增量；未中断返回空。
func (s *Store) IndexInterruptedMode(ctx context.Context) string {
	v, err := s.getMeta(ctx, "indexing_mode")
	if err != nil || (v != "full" && v != "incr") {
		return "full" // 旧库无 mode 记录：保守按全量中断处理
	}
	return v
}

// FinishIndexing 清除进行中标志并记录完成时间与条目数。
func (s *Store) FinishIndexing(ctx context.Context) error {
	if err := s.setMeta(ctx, "indexing", ""); err != nil {
		return err
	}
	if err := s.setMeta(ctx, "indexed_at", fmt.Sprintf("%d", time.Now().Unix())); err != nil {
		return err
	}
	n, err := s.Count(ctx)
	if err != nil {
		return err
	}
	return s.setMeta(ctx, "entry_count", fmt.Sprintf("%d", n))
}

// IndexInterrupted 上次索引是否中途退出（未正常收尾）。
func (s *Store) IndexInterrupted(ctx context.Context) bool {
	v, err := s.getMeta(ctx, "indexing")
	return err == nil && v == "1"
}

// LastIndexed 上次全量索引完成时间；从未索引过返回零值时间。
func (s *Store) LastIndexed(ctx context.Context) time.Time {
	v, _ := s.getMeta(ctx, "indexed_at")
	sec, _ := strconv.ParseInt(v, 10, 64)
	if sec <= 0 {
		return time.Time{}
	}
	return time.Unix(sec, 0)
}

// ---------- 键值元数据 ----------

// accountKey 账号指纹的存取键。重连换账号/密码后云端可读路径改变，旧
// 索引全部失效——指纹变化时启动流程据此清缓存重建。
const accountKey = "account.fingerprint"

// GetAccountFingerprint 读已记录的账号指纹；未记录返回空。
func (s *Store) GetAccountFingerprint(ctx context.Context) string {
	v, _ := s.getMeta(ctx, accountKey)
	return v
}

// ResetForAccount 账号指纹变化时调用：清空全部索引条目与墓碑、写入新
// 指纹（cred.* 凭据行在 meta 表，不受影响）。同指纹为 no-op 返回 false。
// 从未记录过指纹（老版本升级首启）：库由旧版创建，账号未变，直接采纳
// 当前指纹不清缓存——否则所有升级用户的索引被无谓清掉重建。
func (s *Store) ResetForAccount(ctx context.Context, fingerprint string) (bool, error) {
	stored := s.GetAccountFingerprint(ctx)
	if stored == fingerprint {
		return false, nil
	}
	if stored != "" {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM entries; DELETE FROM tombstones;`); err != nil {
			return false, err
		}
		// 索引状态一并清掉：LastIndexed 归零让启动流程判定"需要全量索引"
		if _, err := s.db.ExecContext(ctx, `DELETE FROM meta WHERE key LIKE 'index%' OR key = 'entry_count'`); err != nil {
			return false, err
		}
	}
	if err := s.setMeta(ctx, accountKey, fingerprint); err != nil {
		return false, err
	}
	return stored != "", nil
}

// SetMeta 写入键值元数据（索引状态、加密凭据等）。
func (s *Store) SetMeta(ctx context.Context, key, val string) error {
	return s.setMeta(ctx, key, val)
}

// GetMeta 读键值元数据；键不存在返回空串。
func (s *Store) GetMeta(ctx context.Context, key string) (string, error) {
	return s.getMeta(ctx, key)
}

// CleanTombstones 清理超过 maxAge 的墓碑（防表无限增长），返回删除行数。
func (s *Store) CleanTombstones(ctx context.Context, maxAge time.Duration) (int64, error) {
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM tombstones WHERE deleted_at <= ?`, time.Now().Add(-maxAge).Unix())
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// SyncAll 用云端整树快照做一次差量同步（单事务，防半库）：
// 快照中没有的旧条目删除（留墓碑），其余 upsert。进度按已处理条目数回报。
func (s *Store) SyncAll(ctx context.Context, entries []vfs.Info, progress func(done int)) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	done := 0
	stmt, err := tx.PrepareContext(ctx, upsertStmt())
	if err != nil {
		return err
	}
	defer stmt.Close()
	cutoff := time.Now().Add(-time.Hour).Unix()
	// 墓碑内条目一次取出（事务内不能用 s.tombstoneAt——它走连接池，
	// MaxOpenConns(1) 时被本事务占住会死锁）
	tombstoned := map[string]bool{}
	if rows, err := tx.QueryContext(ctx,
		`SELECT path FROM tombstones WHERE deleted_at > ?`, cutoff); err == nil {
		for rows.Next() {
			var p string
			if rows.Scan(&p) == nil {
				tombstoned[p] = true
			}
		}
		rows.Close()
	}
	for _, e := range entries {
		// 墓碑内的条目：近期删除过，123 盘 PROPFIND 残留窗口里 Walk 仍会
		// 返回它——写回会让已删文件复活（幽灵条目）。跳过；墓碑过期后
		// 自然放行。窗口与调用方 verify 的 tombstoneTTL 一致（1h）。
		if tombstoned[e.Path] {
			continue
		}
		parent := vfsParent(e.Path)
		if _, err := stmt.ExecContext(ctx,
			parent, e.Name, e.Path, e.Size, boolInt(e.IsDir), e.ModTime.Unix(), e.ETag, time.Now().Unix()); err != nil {
			return err
		}
		done++
		if progress != nil {
			progress(done)
		}
	}
	// 删除快照里没有的旧条目（含墓碑，防校验把残留写回）
	del, err := tx.PrepareContext(ctx, `
DELETE FROM entries WHERE path NOT IN (SELECT value FROM json_each(?))`)
	if err != nil {
		return err
	}
	defer del.Close()
	paths := make([]string, len(entries))
	for i, e := range entries {
		paths[i] = e.Path
	}
	b, _ := json.Marshal(paths)
	if _, err := del.ExecContext(ctx, string(b)); err != nil {
		return err
	}
	// 只清已过期墓碑：未过期的还在保护窗口内，全清会让残留条目在下次
	// verify 写回（幽灵条目）
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM tombstones WHERE deleted_at <= ?`, cutoff); err != nil {
		return err
	}
	return tx.Commit()
}

func vfsParent(path string) string {
	if i := lastIndexByte(path, '/'); i >= 0 {
		return path[:i]
	}
	return ""
}

// DumpAll 调试用：返回所有行的 path|parent。
func (s *Store) DumpAll() ([]string, error) {
	rows, err := s.db.Query(`SELECT path, parent, is_dir FROM entries ORDER BY path`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p, pa string
		var d int
		if err := rows.Scan(&p, &pa, &d); err != nil {
			return nil, err
		}
		out = append(out, fmt.Sprintf("%s (parent=%q dir=%d)", p, pa, d))
	}
	return out, rows.Err()
}

func lastIndexByte(s string, b byte) int {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == b {
			return i
		}
	}
	return -1
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// tombstoneAt 读 path 的墓碑时间（无墓碑返回 0）。
func (s *Store) tombstoneAt(ctx context.Context, path string) (int64, error) {
	var t int64
	err := s.db.QueryRowContext(ctx,
		`SELECT deleted_at FROM tombstones WHERE path = ?`, path).Scan(&t)
	return t, err
}
