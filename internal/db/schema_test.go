package db

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"clipnest/internal/model"
)

func tableExists(t *testing.T, db *sql.DB, name string) bool {
	t.Helper()
	var n int64
	if err := db.QueryRow("SELECT count(*) FROM sqlite_master WHERE name = ?", name).Scan(&n); err != nil {
		t.Fatalf("查表 %s: %v", name, err)
	}
	return n > 0
}

// T2 验收：建库后所有表都在，版本号到位。
func TestFreshDBHasFullSchema(t *testing.T) {
	db, err := OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	v, err := Version(db)
	if err != nil {
		t.Fatal(err)
	}
	if v != SchemaVersion {
		t.Fatalf("版本 %d，期望 %d", v, SchemaVersion)
	}
	for _, name := range []string{"items", "groups", "meta", "items_fts", "tombstones"} {
		if !tableExists(t, db, name) {
			t.Fatalf("缺表 %s", name)
		}
	}
	if id, err := InstallID(db); err != nil || id == "" {
		t.Fatalf("install_id=%q err=%v", id, err)
	}
	// 再迁一次是空操作
	if err := Migrate(db); err != nil {
		t.Fatal(err)
	}
	if v, _ := Version(db); v != SchemaVersion {
		t.Fatalf("幂等迁移后版本 %d", v)
	}
}

// T2 验收：版本从 0 推进，已有数据不丢。
func TestMigrateAdvancesVersionAndKeepsData(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if err := tune(db); err != nil {
		t.Fatal(err)
	}
	if v, _ := Version(db); v != 0 {
		t.Fatalf("新库版本应为 0，得 %d", v)
	}
	if err := Migrate(db); err != nil {
		t.Fatal(err)
	}
	if v, _ := Version(db); v != SchemaVersion {
		t.Fatalf("版本 %d", v)
	}

	if _, err := db.Exec(`INSERT INTO items(content_hash, kind, content, created_at, updated_at)
		VALUES ('h1','text','老数据','2026-01-01T00:00:00.000Z','2026-01-01T00:00:00.000Z')`); err != nil {
		t.Fatal(err)
	}
	// 模拟旧库：版本号被退回 0 后再迁移，数据仍在
	if _, err := db.Exec("PRAGMA user_version = 0"); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(db); err != nil {
		t.Fatal(err)
	}
	var n int64
	if err := db.QueryRow("SELECT count(*) FROM items").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("数据丢了：%d 行", n)
	}
}

// 未来版本（用户装过更新的 clipnest）必须报错，不许降级写。
func TestRefusesToDowngrade(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.Exec("PRAGMA user_version = " + fmt.Sprint(SchemaVersion+1)); err != nil {
		t.Fatal(err)
	}
	err = Migrate(db)
	if err == nil {
		t.Fatal("应当报错")
	}
	if !errors.Is(err, ErrTooNew) {
		t.Fatalf("错误类型不对：%v", err)
	}
}

// T2 验收：触发器让 FTS 跟着 items 增/改/删同步。
func TestFTSTracksInsertUpdateDelete(t *testing.T) {
	db, err := OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	hit := func(q string) int64 {
		var n int64
		if err := db.QueryRow("SELECT count(*) FROM items_fts WHERE items_fts MATCH ?", q).Scan(&n); err != nil {
			t.Fatalf("查 %q: %v", q, err)
		}
		return n
	}
	insert := func(content string) int64 {
		res, err := db.Exec(`INSERT INTO items(content_hash, kind, content, created_at, updated_at)
			VALUES (?, 'text', ?, '2026-01-01T00:00:00.000Z', '2026-01-01T00:00:00.000Z')`, content, content)
		if err != nil {
			t.Fatal(err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			t.Fatal(err)
		}
		return id
	}

	// 增
	id := insert("hello clipnest 银河系")
	if got := hit("clipnest"); got != 1 {
		t.Fatalf("英文命中 %d", got)
	}
	if got := hit("银河系"); got != 1 {
		t.Fatalf("trigram 应支持中文子串（3 字符起），得 %d", got)
	}
	if got := hit("银河"); got != 0 {
		t.Fatalf("2 字符短词 trigram 命中不了，得 %d", got)
	}

	// 改
	if _, err := db.Exec("UPDATE items SET content = 'goodbye world' WHERE id = ?", id); err != nil {
		t.Fatal(err)
	}
	if got := hit("clipnest"); got != 0 {
		t.Fatalf("旧内容必须从索引里消失，得 %d", got)
	}
	if got := hit("goodbye"); got != 1 {
		t.Fatalf("新内容未入索引 %d", got)
	}

	// 删
	if _, err := db.Exec("DELETE FROM items WHERE id = ?", id); err != nil {
		t.Fatal(err)
	}
	if got := hit("goodbye"); got != 0 {
		t.Fatalf("删除后仍在索引 %d", got)
	}

	// 备注也进索引
	id = insert("正文")
	if _, err := db.Exec("UPDATE items SET note = 'tag-银河系' WHERE id = ?", id); err != nil {
		t.Fatal(err)
	}
	if got := hit("银河系"); got != 1 {
		t.Fatalf("备注未进索引 %d", got)
	}
}

// 库若被外部工具改坏索引，rebuild 能救回来。
func TestRebuildRepairsFTS(t *testing.T) {
	db, err := OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	if _, err := db.Exec(`INSERT INTO items(content_hash, kind, content, created_at, updated_at)
		VALUES ('h','text','孤岛数据之岛','2026-01-01T00:00:00.000Z','2026-01-01T00:00:00.000Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO items_fts(items_fts) VALUES ('delete-all')"); err != nil {
		t.Fatal(err)
	}
	count := func() int64 {
		var n int64
		if err := db.QueryRow("SELECT count(*) FROM items_fts WHERE items_fts MATCH '孤岛数'").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := count(); n != 0 {
		t.Fatalf("清空后应为 0，得 %d", n)
	}
	if err := RebuildFTS(db); err != nil {
		t.Fatal(err)
	}
	if n := count(); n != 1 {
		t.Fatalf("重建后应为 1，得 %d", n)
	}
}

// TestMigrateBackfillsContentHead 老库升级后，列表用的正文前缀与字数要补齐（v6）。
// 不补的话老条目在面板里正文为空、总字数显示 0；重跑迁移要幂等（只补 content_len = 0 的）。
func TestMigrateBackfillsContentHead(t *testing.T) {
	database, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	database.SetMaxOpenConns(1)
	if err := tune(database); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(database); err != nil {
		t.Fatal(err)
	}
	// 造一条「v6 之前」的老数据：前缀与字数都是默认值
	long := strings.Repeat("长", 800)
	if _, err := database.Exec(`INSERT INTO items(content_hash, kind, content, created_at, updated_at, meta_at)
		VALUES ('h1','text',?,'2026-01-01T00:00:00.000Z','2026-01-01T00:00:00.000Z','2026-01-01T00:00:00.000Z')`, long); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec("PRAGMA user_version = 0"); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(database); err != nil {
		t.Fatalf("重跑迁移失败：%v", err)
	}
	var head string
	var n int64
	if err := database.QueryRow("SELECT content_head, content_len FROM items WHERE content_hash = 'h1'").Scan(&head, &n); err != nil {
		t.Fatal(err)
	}
	if got := []rune(head); len(got) != HeadRunes {
		t.Fatalf("前缀 %d 字，期望 %d 字", len(got), HeadRunes)
	}
	if n != int64(len([]rune(long))) {
		t.Fatalf("字数 %d，期望 %d", n, len([]rune(long)))
	}
}

// TestUpgradeFromV6AddsSnippetsAndOCR 老库（v6：没有片段表、没有 ocr_text、FTS 只有两列）逐步升上来：
// 片段表出现、历史条数不变、识别文字能被搜到。
func TestUpgradeFromV6AddsSnippetsAndOCR(t *testing.T) {
	database, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	database.SetMaxOpenConns(1)
	if err := tune(database); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(database); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`INSERT INTO items(content_hash, kind, content, created_at, updated_at, meta_at)
		VALUES ('h1','text','升级前就在的历史','2026-01-01T00:00:00.000Z','2026-01-01T00:00:00.000Z','2026-01-01T00:00:00.000Z')`); err != nil {
		t.Fatal(err)
	}

	// 模拟 v6 的库：片段表与 ocr_text 都不存在，FTS 只有 (content, note)
	for _, stmt := range []string{
		`DROP TABLE IF EXISTS snippets`,
		`DROP TRIGGER IF EXISTS items_fts_ai`,
		`DROP TRIGGER IF EXISTS items_fts_ad`,
		`DROP TRIGGER IF EXISTS items_fts_au`,
		`DROP TABLE IF EXISTS items_fts`,
		`ALTER TABLE items DROP COLUMN ocr_text`,
		`CREATE VIRTUAL TABLE items_fts USING fts5(content, note, content='items', content_rowid='id', tokenize='trigram')`,
		`PRAGMA user_version = 6`,
	} {
		if _, err := database.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}

	if err := Migrate(database); err != nil {
		t.Fatalf("升级失败：%v", err)
	}
	if v, _ := Version(database); v != SchemaVersion {
		t.Fatalf("版本 %d，期望 %d", v, SchemaVersion)
	}
	if !tableExists(t, database, "snippets") {
		t.Fatal("升级后没有片段表")
	}
	var n int64
	if err := database.QueryRow("SELECT count(*) FROM items").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("升级后历史条数变了：%d", n)
	}

	// 升级后写识别文字，FTS（三列）要能搜到
	var id int64
	if err := database.QueryRow("SELECT id FROM items").Scan(&id); err != nil {
		t.Fatal(err)
	}
	if err := SetOCRText(database, id, "升级之后才有的识别文字"); err != nil {
		t.Fatal(err)
	}
	got, err := Query(database, "识别文字", Filter{}, DefaultPage)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != id {
		t.Fatalf("升级后按识别文字搜不到：%+v", got)
	}
}

// TestOpenKeepsDatabasePrivate 库与 WAL/SHM 必须是 0600：里面是整份剪贴板历史，
// 而且驱动自己建的 WAL 走 umask，升级前留下的文件还可能是 0644。
// TestMigrateV9RepairsDirtyTimestamps v9：升级前落库的脏时间戳（如 "9999"）一次性修成合法值，
// 否则条目会永久压住更新/删除且每轮被当「有变化」重发。
func TestMigrateV9RepairsDirtyTimestamps(t *testing.T) {
	database, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	database.SetMaxOpenConns(1)
	if err := tune(database); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(database); err != nil {
		t.Fatal(err)
	}
	// 条目 1：updated_at/meta_at 脏，created_at 合法 → 退回 created_at
	if _, err := database.Exec(`INSERT INTO items(content_hash, kind, content, created_at, updated_at, meta_at)
		VALUES ('h1','text','a','2026-01-01T00:00:00.000Z','9999','9999')`); err != nil {
		t.Fatal(err)
	}
	// 条目 2：三个时间全脏 → 用修复时刻
	if _, err := database.Exec(`INSERT INTO items(content_hash, kind, content, created_at, updated_at, meta_at)
		VALUES ('h2','text','b','x','9999','9999')`); err != nil {
		t.Fatal(err)
	}
	// 片段：meta_at 脏、created_at 合法 → 退回 created_at
	if _, err := database.Exec(`INSERT INTO snippets(sid, name, body, created_at, updated_at, meta_at)
		VALUES ('s1','n','b','2026-01-01T00:00:00.000Z','2026-02-01T00:00:00.000Z','9999')`); err != nil {
		t.Fatal(err)
	}
	// 墓碑：deleted_at 脏 → 归一到纪元
	if _, err := database.Exec(`INSERT INTO tombstones(content_hash, deleted_at) VALUES ('h3','9999')`); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec("PRAGMA user_version = 8"); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(database); err != nil {
		t.Fatalf("v9 迁移失败：%v", err)
	}
	valid := func(s string) bool {
		_, err := time.Parse(model.TimeLayout, s)
		return err == nil
	}
	for _, h := range []string{"h1", "h2"} {
		var ca, ua, ma string
		if err := database.QueryRow("SELECT created_at, updated_at, meta_at FROM items WHERE content_hash = ?", h).Scan(&ca, &ua, &ma); err != nil {
			t.Fatal(err)
		}
		if !valid(ca) || !valid(ua) || !valid(ma) {
			t.Fatalf("%s 时间戳应全部合法：%q %q %q", h, ca, ua, ma)
		}
	}
	var ua1 string
	if err := database.QueryRow("SELECT updated_at FROM items WHERE content_hash = 'h1'").Scan(&ua1); err != nil {
		t.Fatal(err)
	}
	if ua1 != "2026-01-01T00:00:00.000Z" {
		t.Fatalf("h1.updated_at 应退回 created_at，得 %q", ua1)
	}
	var ca2, ua2, ma2 string
	if err := database.QueryRow("SELECT created_at, updated_at, meta_at FROM items WHERE content_hash = 'h2'").Scan(&ca2, &ua2, &ma2); err != nil {
		t.Fatal(err)
	}
	if ca2 != ua2 || ua2 != ma2 {
		t.Fatalf("全脏条目应统一成同一个修复时刻：%q %q %q", ca2, ua2, ma2)
	}
	var sm string
	if err := database.QueryRow("SELECT meta_at FROM snippets WHERE sid = 's1'").Scan(&sm); err != nil {
		t.Fatal(err)
	}
	if sm != "2026-01-01T00:00:00.000Z" {
		t.Fatalf("片段 meta_at 应退回 created_at，得 %q", sm)
	}
	var td string
	if err := database.QueryRow("SELECT deleted_at FROM tombstones WHERE content_hash = 'h3'").Scan(&td); err != nil {
		t.Fatal(err)
	}
	if td != "1970-01-01T00:00:00.000Z" {
		t.Fatalf("脏墓碑应归一到纪元，得 %q", td)
	}
}

func TestOpenKeepsDatabasePrivate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "clipnest.db")
	// 模拟「升级前就存在的 0644 库」：先正常建一个，再把权限改回 0644 重新打开
	first, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := first.Exec("INSERT INTO groups(name, sort) VALUES('g', 1)"); err != nil {
		t.Fatal(err)
	}
	first.Close()
	for _, f := range []string{path, path + "-wal", path + "-shm"} {
		if _, err := os.Stat(f); err != nil {
			continue
		}
		if err := os.Chmod(f, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	database, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	// 再写一笔，确保 WAL 在收紧之后确实存在
	if _, err := database.Exec("INSERT INTO groups(name, sort) VALUES('g2', 2)"); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{path, path + "-wal", path + "-shm"} {
		fi, err := os.Stat(f)
		if err != nil {
			continue // 这个平台/模式可能没有 SHM
		}
		if perm := fi.Mode().Perm(); perm&0o077 != 0 {
			t.Fatalf("%s 权限 %o，应当 0600", f, perm)
		}
	}
}
