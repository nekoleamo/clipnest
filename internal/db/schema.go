// schema 与迁移。
//
// 约定：
//   - PRAGMA user_version 是唯一的版本源，Migrate 只往前走，永不回滚；
//   - 每步迁移在一个事务里执行，成功后才推进版本号；
//   - items_fts 是外部内容表（content='items'），靠触发器与 items 同步；
//   - tokenize='trigram'：中英文都能按子串命中，代价是查询词至少 3 个字符
//     （短词由查询层降级 LIKE，见契约 7）。
package db

import (
	"database/sql"
	"errors"
	"fmt"
	"time"

	"clipnest/internal/model"
	"github.com/google/uuid"
)

// migrations 按序号排列：第 n 个把库从 n-1 推到 n（在同一个事务里执行）。
//
// 已发布的步骤不可修改（用户库里已经跑过），只能追加新步骤。
// 纯 SQL 的用 sqlMigration 包一层；需要先判断的（比如「加列」）写成函数。
var migrations = []func(*sql.Tx) error{
	sqlMigration(v1),
	sqlMigration(v2),
	migrateV3,
	sqlMigration(v4),
	sqlMigration(v5),
	migrateV6,
	sqlMigration(v7),
	migrateV8,
	migrateV9,
}

// sqlMigration 把一段 SQL 变成一个迁移步骤。
func sqlMigration(text string) func(*sql.Tx) error {
	return func(tx *sql.Tx) error {
		_, err := tx.Exec(text)
		return err
	}
}

// SchemaVersion 是当前 schema 版本，等于 migrations 的长度。
var SchemaVersion = int64(len(migrations))

const v1 = `
CREATE TABLE IF NOT EXISTS groups (
  id    INTEGER PRIMARY KEY,
  name  TEXT NOT NULL UNIQUE,
  sort  INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS items (
  id            INTEGER PRIMARY KEY,
  content_hash  TEXT NOT NULL UNIQUE,
  kind          TEXT NOT NULL CHECK (kind IN ('text','html','rtf','image','files')),
  content       TEXT NOT NULL,
  file_types    TEXT,
  width         INTEGER,
  height        INTEGER,
  use_count     INTEGER NOT NULL DEFAULT 1,
  pinned        INTEGER NOT NULL DEFAULT 0,
  favorite      INTEGER NOT NULL DEFAULT 0,
  note          TEXT,
  group_id      INTEGER REFERENCES groups(id) ON DELETE SET NULL,
  sensitive     INTEGER NOT NULL DEFAULT 0,
  created_at    TEXT NOT NULL,
  updated_at    TEXT NOT NULL
);

-- 契约 8：置顶恒排最前；列表默认按 updated_at 倒序
CREATE INDEX IF NOT EXISTS items_order ON items(pinned DESC, updated_at DESC);
CREATE INDEX IF NOT EXISTS items_group ON items(group_id);

CREATE VIRTUAL TABLE IF NOT EXISTS items_fts USING fts5(
  content,
  note,
  content='items',
  content_rowid='id',
  tokenize='trigram'
);

CREATE TRIGGER IF NOT EXISTS items_fts_ai AFTER INSERT ON items BEGIN
  INSERT INTO items_fts(rowid, content, note) VALUES (new.id, new.content, new.note);
END;

CREATE TRIGGER IF NOT EXISTS items_fts_ad AFTER DELETE ON items BEGIN
  INSERT INTO items_fts(items_fts, rowid, content, note)
    VALUES ('delete', old.id, old.content, old.note);
END;

CREATE TRIGGER IF NOT EXISTS items_fts_au AFTER UPDATE ON items BEGIN
  INSERT INTO items_fts(items_fts, rowid, content, note)
    VALUES ('delete', old.id, old.content, old.note);
  INSERT INTO items_fts(rowid, content, note) VALUES (new.id, new.content, new.note);
END;

CREATE TABLE IF NOT EXISTS meta (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
);
`

// v2：删除留下墓碑，供同步把「删除」传播到其它设备。
const v2 = `
CREATE TABLE IF NOT EXISTS tombstones (
  content_hash  TEXT PRIMARY KEY,
  deleted_at    TEXT NOT NULL,
  device_id     TEXT
);
`

// v3：meta_at 记「元数据（置顶/收藏/敏感/备注/分组）最后改动时间」。
//
// 契约 6 规定这些改动不刷新 updated_at（否则改个备注条目就跳到列表最前），
// 但同步的增量是按时间戳挑的——只按 updated_at 挑，元数据改动永远出不了本机。
// 所以单开一列：updated_at 管内容与使用，meta_at 管元数据。
//
// SQLite 没有 ADD COLUMN IF NOT EXISTS，所以先查一遍列再改：这样迁移可以安全重跑
// （比如 user_version 被外部工具退回 0 的情形）。
func migrateV3(tx *sql.Tx) error {
	if has, err := hasColumn(tx, "items", "meta_at"); err != nil {
		return err
	} else if !has {
		if _, err := tx.Exec(`ALTER TABLE items ADD COLUMN meta_at TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	// 老条目：meta_at 补成 updated_at（它们当前状态已经同步过，不会重复推）
	for _, stmt := range []string{
		`UPDATE items SET meta_at = updated_at WHERE meta_at = ''`,
		`CREATE INDEX IF NOT EXISTS items_meta ON items(meta_at)`,
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

// v4：记「这张图片的原图已经在远端了」，免得每次图片条目被改动就整张重传。
//
// 全量重推整段历史（设置窗的「重新推送全部历史」）时，图片是最贵的那部分：
// 有了这张表，重推只走条目元数据，图片不会重上几百兆。
const v4 = `
CREATE TABLE IF NOT EXISTS synced_blobs (
  hash       TEXT PRIMARY KEY,
  synced_at  TEXT NOT NULL
);
`

// v5：列表排序索引补上 id，否则 ORDER BY 的最后一个键（id DESC）只能靠临时 B 树。
//
// 列表固定按 pinned DESC, updated_at DESC, id DESC 排（契约 8，同毫秒时靠 id 定序）。
// v1 里的 items_order 只有前两列，EXPLAIN QUERY PLAN 会报
// USE TEMP B-TREE FOR LAST TERM OF ORDER BY：过滤结果先整表物化再排，LIMIT 提前不了。
const v5 = `
DROP INDEX IF EXISTS items_order;
CREATE INDEX IF NOT EXISTS items_order ON items(pinned DESC, updated_at DESC, id DESC);
`

// v6：给列表查询预存正文前缀与字数，面板就不再整段读 content。
//
// 5000 条 × 7.5KB 的库上，一页 201 行把 content 整段读回要 20ms+（modernc 读 overflow 页）；
// 实测 substr(content,1,400) 依然要 21.6ms（SQLite 还是得把整段值取出来），只有新增列存好前缀才真省下。
// 这是**本机派生数据**：不参与同步包（对端按自己的 content 重算即可），也不算元数据，不碰 meta_at。
func migrateV6(tx *sql.Tx) error {
	for _, col := range []struct{ name, decl string }{
		{"content_head", "TEXT NOT NULL DEFAULT ''"},
		{"content_len", "INTEGER NOT NULL DEFAULT 0"},
	} {
		has, err := hasColumn(tx, "items", col.name)
		if err != nil {
			return err
		}
		if !has {
			if _, err := tx.Exec("ALTER TABLE items ADD COLUMN " + col.name + " " + col.decl); err != nil {
				return err
			}
		}
	}
	// 老库回填：只补还没算过的（content_len = 0），重跑幂等。
	// 文件条目保留整份路径清单（摘要要数条目数），其余只留前 300 字（schema 层写死，与 db.HeadRunes 一致）。
	_, err := tx.Exec(`UPDATE items SET
		content_head = CASE WHEN kind = 'files' THEN content ELSE substr(content, 1, 300) END,
		content_len  = length(content)
		WHERE content_len = 0`)
	return err
}

// v7：片段库。与 items 完全分开的一张表（模板不是历史），同步自己一套增量。
//
// sid 是跨设备稳定标识（uuid）：片段允许改名，"按名字对齐"会把自己改名变成新增+删除。
// deleted_at 是软删墓碑：删除靠它传播，PruneSnippetTombstones 定期清太老的。
const v7 = `
CREATE TABLE IF NOT EXISTS snippets (
  id         INTEGER PRIMARY KEY,
  sid        TEXT NOT NULL UNIQUE,
  name       TEXT NOT NULL,
  body       TEXT NOT NULL,
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL,
  meta_at    TEXT NOT NULL DEFAULT '',
  deleted_at TEXT
);
CREATE INDEX IF NOT EXISTS snippets_meta ON snippets(meta_at);
`

// v8：图片文字识别（OCR）。ocr_text 是本机派生数据，**不进同步包**（各设备自己识别）。
//
// FTS 是外部内容表（content='items'），加一列等于重建表：先删触发器与表，再按三列重建并回灌。
// 老库没有 ocr_text，重建前先加列（SQLite 没有 ADD COLUMN IF NOT EXISTS）。
func migrateV8(tx *sql.Tx) error {
	if has, err := hasColumn(tx, "items", "ocr_text"); err != nil {
		return err
	} else if !has {
		if _, err := tx.Exec(`ALTER TABLE items ADD COLUMN ocr_text TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	for _, stmt := range []string{
		`DROP TRIGGER IF EXISTS items_fts_ai`,
		`DROP TRIGGER IF EXISTS items_fts_ad`,
		`DROP TRIGGER IF EXISTS items_fts_au`,
		`DROP TABLE IF EXISTS items_fts`,
		`CREATE VIRTUAL TABLE items_fts USING fts5(
			content,
			note,
			ocr_text,
			content='items',
			content_rowid='id',
			tokenize='trigram'
		)`,
		`CREATE TRIGGER items_fts_ai AFTER INSERT ON items BEGIN
			INSERT INTO items_fts(rowid, content, note, ocr_text)
				VALUES (new.id, new.content, new.note, new.ocr_text);
		END`,
		`CREATE TRIGGER items_fts_ad AFTER DELETE ON items BEGIN
			INSERT INTO items_fts(items_fts, rowid, content, note, ocr_text)
				VALUES ('delete', old.id, old.content, old.note, old.ocr_text);
		END`,
		`CREATE TRIGGER items_fts_au AFTER UPDATE ON items BEGIN
			INSERT INTO items_fts(items_fts, rowid, content, note, ocr_text)
				VALUES ('delete', old.id, old.content, old.note, old.ocr_text);
			INSERT INTO items_fts(rowid, content, note, ocr_text)
				VALUES (new.id, new.content, new.note, new.ocr_text);
		END`,
		`INSERT INTO items_fts(items_fts) VALUES ('rebuild')`,
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

// v9：修复升级前遗留的脏时间戳（如 "9999"）。脏值会让条目永久压住更新/删除，
// 且每轮都被当成「有变化」重发（对端整条拒收）。
//
// 规则：主时间轴（items.updated_at / snippets.meta_at）非法 → 退回合法 created_at，否则用当前时间；
// 其余时间列非法（非空）→ 退回已归一化的主时间轴；脏墓碑 deleted_at → 归一到纪元（最老墓碑，不误删条目）。
func migrateV9(tx *sql.Tx) error {
	now := model.Now()
	valid := func(s string) bool {
		_, err := time.Parse(model.TimeLayout, s)
		return err == nil
	}
	// fixRow 归一化 (created_at, 主时间轴, meta_at)；返回新三元组与是否改动。
	fixRow := func(ca, axis, ma string) (string, string, string, bool) {
		na, nb, nc := ca, axis, ma
		if !valid(axis) {
			if valid(ca) {
				nb = ca
			} else {
				nb = now
			}
		}
		if ca != "" && !valid(ca) {
			na = nb
		}
		if ma != "" && !valid(ma) {
			nc = nb
		}
		return na, nb, nc, na != ca || nb != axis || nc != ma
	}

	type fix struct {
		id      int64
		a, b, c string
	}
	repair := func(sel, upd string) error {
		rows, err := tx.Query(sel)
		if err != nil {
			return err
		}
		var fixes []fix
		for rows.Next() {
			var id int64
			var ca, axis, ma string
			if err := rows.Scan(&id, &ca, &axis, &ma); err != nil {
				rows.Close()
				return err
			}
			if na, nb, nc, changed := fixRow(ca, axis, ma); changed {
				fixes = append(fixes, fix{id, na, nb, nc})
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, f := range fixes {
			if _, err := tx.Exec(upd, f.a, f.b, f.c, f.id); err != nil {
				return err
			}
		}
		return nil
	}
	if err := repair("SELECT id, created_at, updated_at, meta_at FROM items",
		"UPDATE items SET created_at = ?, updated_at = ?, meta_at = ? WHERE id = ?"); err != nil {
		return err
	}
	if err := repair("SELECT id, created_at, meta_at, updated_at FROM snippets",
		"UPDATE snippets SET created_at = ?, meta_at = ?, updated_at = ? WHERE id = ?"); err != nil {
		return err
	}

	// 墓碑：脏 deleted_at 归一到纪元（保持「比任何合法条目都老」的语义，不误删复活条目）。
	trows, err := tx.Query("SELECT content_hash, deleted_at FROM tombstones")
	if err != nil {
		return err
	}
	var badHashes []string
	for trows.Next() {
		var h, at string
		if err := trows.Scan(&h, &at); err != nil {
			trows.Close()
			return err
		}
		if !valid(at) {
			badHashes = append(badHashes, h)
		}
	}
	trows.Close()
	if err := trows.Err(); err != nil {
		return err
	}
	for _, h := range badHashes {
		if _, err := tx.Exec("UPDATE tombstones SET deleted_at = ? WHERE content_hash = ?",
			"1970-01-01T00:00:00.000Z", h); err != nil {
			return err
		}
	}
	return nil
}

// hasColumn 查表里有没有这一列。
func hasColumn(tx *sql.Tx, table, column string) (bool, error) {
	rows, err := tx.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return false, err
	}
	defer rows.Close()
	// cid | name | type | notnull | dflt_value | pk
	cols, err := rows.Columns()
	if err != nil {
		return false, err
	}
	for rows.Next() {
		values := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range values {
			ptrs[i] = &values[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return false, err
		}
		if name, ok := values[1].(string); ok && name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}

// ErrTooNew 表示库版本比本程序支持的新，不许降级写。
var ErrTooNew = errors.New("数据库版本比本程序支持的更新，请升级 clipnest")

// Version 读当前版本。
func Version(db *sql.DB) (int64, error) {
	var v int64
	err := db.QueryRow("PRAGMA user_version").Scan(&v)
	return v, err
}

// Migrate 把库推进到 SchemaVersion；已经是最新则什么都不做。
func Migrate(db *sql.DB) error {
	current, err := Version(db)
	if err != nil {
		return err
	}
	if current > SchemaVersion {
		return fmt.Errorf("%w：库 %d / 程序 %d", ErrTooNew, current, SchemaVersion)
	}
	for current < SchemaVersion {
		next := current + 1
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		if err := migrations[next-1](tx); err != nil {
			tx.Rollback()
			return fmt.Errorf("迁移 %d -> %d: %w", current, next, err)
		}
		if _, err := tx.Exec(fmt.Sprintf("PRAGMA user_version = %d", next)); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		current = next
	}
	return ensureInstallID(db)
}

// InstallID 是每个库一个的安装标识（同步要拿它当设备身份），缺失时补一个。
func InstallID(db *sql.DB) (string, error) {
	var id string
	err := db.QueryRow("SELECT value FROM meta WHERE key = 'install_id'").Scan(&id)
	return id, err
}

func ensureInstallID(db *sql.DB) error {
	_, err := db.Exec("INSERT INTO meta(key, value) VALUES ('install_id', ?) ON CONFLICT(key) DO NOTHING", uuid.NewString())
	return err
}

// RebuildFTS 重建全文索引（索引与表不同步时的兜底，也用于导入后修复）。
func RebuildFTS(db *sql.DB) error {
	_, err := db.Exec("INSERT INTO items_fts(items_fts) VALUES ('rebuild')")
	return err
}
