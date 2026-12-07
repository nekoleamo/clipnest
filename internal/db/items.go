// 条目入库与去重。
//
// 契约 5：去重命中只 use_count + 1 并刷新 updated_at。
// 契约 6：收藏/置顶/备注/分组的变更不刷新 updated_at（走 UpdateMeta）。
package db

import (
	"database/sql"
	"errors"
	"fmt"

	"clipnest/internal/model"
)

// ItemColumns 是 items 全列，顺序与 scanItem 一致。
const ItemColumns = "id, content_hash, kind, content, file_types, width, height, " +
	"use_count, pinned, favorite, note, group_id, sensitive, created_at, updated_at"

// HeadRunes 是列表行保留的正文长度：预览最多显示 300 字，「查看全文」只要总字数。
//
// 面板一次取 201 行，把 5KB 级正文整段读回在 modernc 驱动下要 20ms+；只读这个提前算好的
// 前缀就只剩查询本身的 4~5ms（见迁移 v6）。
const HeadRunes = 300

// HeadOf 返回列表用的正文开头；文件条目的正文是路径清单（摘要要数条目数），保留整份。
func HeadOf(kind, content string) string {
	if kind == "files" {
		return content
	}
	runes := []rune(content)
	if len(runes) <= HeadRunes {
		return content
	}
	return string(runes[:HeadRunes])
}

// RuneLen 是正文的字符数（与界面上的「N 字」一致）。
func RuneLen(content string) int64 { return int64(len([]rune(content))) }

// UpsertResult 是入库结果。
type UpsertResult struct {
	ID       int64
	Inserted bool // false = 命中已有条目（去重）
}

// Upsert 入库一条：以 content_hash 为唯一键 upsert。
//
// 命中时只动 use_count 和 updated_at，其余字段（含收藏、备注、分组）保持用户改过的值。
func Upsert(db *sql.DB, item model.NewItem) (UpsertResult, error) {
	hash := item.Hash()
	ts := model.Now()

	// 一条语句搞定「有就 use_count+1、没有就插入」（契约 5）。
	// RETURNING 里用 use_count = 1 判断这次是不是新插入：更新路径一定是 +1 后的值。
	var (
		id       int64
		inserted int64
	)
	err := db.QueryRow(`INSERT INTO items(content_hash, kind, content, file_types, width, height,
			use_count, pinned, favorite, note, group_id, sensitive, created_at, updated_at, meta_at,
			content_head, content_len)
		VALUES (?, ?, ?, ?, ?, ?, 1, 0, 0, NULL, NULL, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(content_hash) DO UPDATE SET
			use_count  = items.use_count + 1,
			updated_at = excluded.updated_at
		RETURNING id, (use_count = 1)`,
		hash, string(item.Kind), item.Content, nullable(item.FileTypes), item.Width, item.Height,
		boolInt(item.Sensitive), ts, ts, ts,
		HeadOf(string(item.Kind), item.Content), RuneLen(item.Content)).Scan(&id, &inserted)
	if err != nil {
		return UpsertResult{}, err
	}
	return UpsertResult{ID: id, Inserted: inserted != 0}, nil
}

// MetaPatch 是元数据补丁：只写出现的字段。
//
// Note / GroupID 用双层指针表达「不改」与「清空」。
type MetaPatch struct {
	Pinned     *bool
	Favorite   *bool
	Note       *string // non-nil = 改成这个值
	ClearNote  bool    // true = 清空 note
	GroupID    *int64
	ClearGroup bool
	Sensitive  *bool
}

// IsEmpty 判断补丁是否有内容。
func (p MetaPatch) IsEmpty() bool {
	return p.Pinned == nil && p.Favorite == nil && p.Note == nil && !p.ClearNote &&
		p.GroupID == nil && !p.ClearGroup && p.Sensitive == nil
}

// UpdateMeta 是契约 6：改元数据，不碰 updated_at，避免长期收藏被顶到列表最前。
func UpdateMeta(db *sql.DB, id int64, patch MetaPatch) error {
	if patch.IsEmpty() {
		return nil
	}
	// 动态 SQL 只拼列名（全是代码内的常量），值一律走参数。
	var sets []string
	var values []any
	set := func(col string, v any) {
		sets = append(sets, col+" = ?")
		values = append(values, v)
	}
	if patch.Pinned != nil {
		set("pinned", boolInt(*patch.Pinned))
	}
	if patch.Favorite != nil {
		set("favorite", boolInt(*patch.Favorite))
	}
	if patch.Sensitive != nil {
		set("sensitive", boolInt(*patch.Sensitive))
	}
	if patch.Note != nil {
		set("note", *patch.Note)
	} else if patch.ClearNote {
		set("note", nil)
	}
	if patch.GroupID != nil {
		set("group_id", *patch.GroupID)
	} else if patch.ClearGroup {
		set("group_id", nil)
	}
	// 契约 6：不刷新 updated_at（列表顺序不变）；但要让同步知道这条元数据变了。
	// meta_at 必须严格大于本条的 updated_at / meta_at：同一毫秒里「插入」再「改元数据」
	// 会打平，对端 merge 认作「不比本地新」→ 这次改动永远出不了本机（实测过）。
	set("meta_at", nextMetaAt(db, id))
	values = append(values, id)

	_, err := db.Exec(fmt.Sprintf("UPDATE items SET %s WHERE id = ?", joinComma(sets)), values...)
	return err
}

// Touch 是契约 5 的「使用一次」：use_count + 1 并刷新 updated_at（粘贴成功时调用）。
func Touch(db *sql.DB, id int64) error {
	_, err := db.Exec("UPDATE items SET use_count = use_count + 1, updated_at = ? WHERE id = ?", model.Now(), id)
	return err
}

// Get 按 id 取一条。
func Get(db *sql.DB, id int64) (model.Item, bool, error) {
	row := db.QueryRow("SELECT "+ItemColumns+" FROM items WHERE id = ?", id)
	item, err := scanItem(row)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Item{}, false, nil
	}
	if err != nil {
		return model.Item{}, false, err
	}
	return item, true, nil
}

// Delete 删一条（图片文件等资源由调用方清理）。
//
// 同时留一条墓碑：同步靠它把「删除」传播到别的设备（items 行没了，光看表看不出删过什么）。
func Delete(db *sql.DB, id int64) (bool, error) {
	done, err := DeleteMany(db, []int64{id})
	if err != nil {
		return len(done) > 0, err
	}
	return len(done) > 0, nil
}

// DeleteMany 在一个事务里删一批（删除+墓碑一起提交），返回真正删掉的 id。
//
// 逐条调 Delete 是每条一个事务：500 条实测 71ms，同量单事务 17ms，清空全部时差距更明显。
func DeleteMany(db *sql.DB, ids []int64) ([]int64, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	hashStmt, err := tx.Prepare("SELECT content_hash FROM items WHERE id = ?")
	if err != nil {
		return nil, err
	}
	defer hashStmt.Close()
	delStmt, err := tx.Prepare("DELETE FROM items WHERE id = ?")
	if err != nil {
		return nil, err
	}
	defer delStmt.Close()
	tombStmt, err := tx.Prepare(`INSERT INTO tombstones(content_hash, deleted_at, device_id) VALUES (?, ?, NULL)
		ON CONFLICT(content_hash) DO UPDATE SET deleted_at = excluded.deleted_at`)
	if err != nil {
		return nil, err
	}
	defer tombStmt.Close()

	now := model.Now()
	done := make([]int64, 0, len(ids))
	for _, id := range ids {
		var hash string
		err := hashStmt.QueryRow(id).Scan(&hash)
		if errors.Is(err, sql.ErrNoRows) {
			continue // 已经被别的路径删掉了，不算失败
		}
		if err != nil {
			return done, err
		}
		if _, err := delStmt.Exec(id); err != nil {
			return done, err
		}
		if _, err := tombStmt.Exec(hash, now); err != nil {
			return done, err
		}
		done = append(done, id)
	}
	if err := tx.Commit(); err != nil {
		return done, err
	}
	return done, nil
}

// RowData 是一条条目的完整快照（删除撤销用：恢复时连时间戳与原 id 之外的字段都要原样）。
type RowData struct {
	ID          int64
	ContentHash string
	Kind        string
	Content     string
	FileTypes   *string
	Width       *int64
	Height      *int64
	UseCount    int64
	Pinned      bool
	Favorite    bool
	Sensitive   bool
	Note        *string
	GroupID     *int64
	CreatedAt   string
	UpdatedAt   string
	MetaAt      string
}

// DumpRow 把一条拍成快照（含内部列）；不存在返回 false。
func DumpRow(db *sql.DB, id int64) (RowData, bool, error) {
	var (
		r                           RowData
		fileTypes, note             sql.NullString
		width, height, groupID      sql.NullInt64
		pinned, favorite, sensitive int64
	)
	err := db.QueryRow(`SELECT id, content_hash, kind, content, file_types, width, height,
			use_count, pinned, favorite, sensitive, note, group_id, created_at, updated_at, meta_at
		FROM items WHERE id = ?`, id).Scan(&r.ID, &r.ContentHash, &r.Kind, &r.Content, &fileTypes,
		&width, &height, &r.UseCount, &pinned, &favorite, &sensitive, &note, &groupID,
		&r.CreatedAt, &r.UpdatedAt, &r.MetaAt)
	if errors.Is(err, sql.ErrNoRows) {
		return RowData{}, false, nil
	}
	if err != nil {
		return RowData{}, false, err
	}
	if fileTypes.Valid {
		v := fileTypes.String
		r.FileTypes = &v
	}
	if note.Valid {
		v := note.String
		r.Note = &v
	}
	if width.Valid {
		v := width.Int64
		r.Width = &v
	}
	if height.Valid {
		v := height.Int64
		r.Height = &v
	}
	if groupID.Valid {
		v := groupID.Int64
		r.GroupID = &v
	}
	r.Pinned, r.Favorite, r.Sensitive = pinned != 0, favorite != 0, sensitive != 0
	return r, true, nil
}

// RestoreRow 把快照写回库（撤销删除）：同时清掉它对应的墓碑，别让同步再把删除推回来。
//
// updated_at 用「现在」而不是快照里的旧值：撤销也是一次改动，得让别的设备重新拿到它。
func RestoreRow(db *sql.DB, r RowData) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := model.Now()
	if _, err := tx.Exec(`INSERT INTO items(content_hash, kind, content, file_types, width, height,
			use_count, pinned, favorite, note, group_id, sensitive, created_at, updated_at, meta_at,
			content_head, content_len)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(content_hash) DO UPDATE SET
			updated_at = excluded.updated_at, meta_at = excluded.meta_at`,
		r.ContentHash, r.Kind, r.Content, r.FileTypes, r.Width, r.Height, r.UseCount,
		boolInt(r.Pinned), boolInt(r.Favorite), r.Note, r.GroupID, boolInt(r.Sensitive),
		r.CreatedAt, now, now, HeadOf(r.Kind, r.Content), RuneLen(r.Content)); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM tombstones WHERE content_hash = ?", r.ContentHash); err != nil {
		return err
	}
	return tx.Commit()
}

// Count 是总条数。
func Count(db *sql.DB) (int64, error) {
	var n int64
	err := db.QueryRow("SELECT count(*) FROM items").Scan(&n)
	return n, err
}

// PreviewItem 是面板列表用的轻量条目：Item.Content 只是正文开头一段（content_head），
// ContentLen 是完整字符数。**不要把它的 Item 拿去同步/导出**——要全文就用 Get 按 id 取。
type PreviewItem struct {
	Item       model.Item
	ContentLen int64
}

// PreviewColumns 与 ItemColumns 同序，但 content 换成预存的前缀，末尾追加 content_len。
const PreviewColumns = "id, content_hash, kind, content_head, file_types, width, height, " +
	"use_count, pinned, favorite, note, group_id, sensitive, created_at, updated_at, content_len"

// QueryPreview 与 Query 同语义，但正文只取前 HeadRunes 字（见迁移 v6）。
func QueryPreview(db *sql.DB, q string, filter Filter, page Page) ([]PreviewItem, error) {
	where, values := whereClause(q, filter)
	values = append(values, max0(page.Limit), max0(page.Offset))
	sqlText := "SELECT " + PreviewColumns + " FROM " + listFrom(q) + where +
		" ORDER BY pinned DESC, updated_at DESC, id DESC LIMIT ? OFFSET ?"
	rows, err := db.Query(sqlText, values...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]PreviewItem, 0, 32)
	for rows.Next() {
		var (
			item       model.Item
			contentLen int64
		)
		if err := scanPreview(rows, &item, &contentLen); err != nil {
			return nil, err
		}
		out = append(out, PreviewItem{Item: item, ContentLen: contentLen})
	}
	return out, rows.Err()
}

// scanPreview 与 scanItem 同序，只是正文来自 content_head，末尾多一列 content_len。
func scanPreview(row rowScanner, out *model.Item, contentLen *int64) error {
	var (
		kind                        string
		fileTypes, note             sql.NullString
		width, height               sql.NullInt64
		groupID                     sql.NullInt64
		pinned, favorite, sensitive int64
	)
	item := out
	if err := row.Scan(&item.ID, &item.ContentHash, &kind, &item.Content, &fileTypes,
		&width, &height, &item.UseCount, &pinned, &favorite, &note, &groupID,
		&sensitive, &item.CreatedAt, &item.UpdatedAt, contentLen); err != nil {
		return err
	}
	parsed, ok := model.ParseKind(kind)
	if !ok {
		return fmt.Errorf("未知的 kind: %s", kind)
	}
	item.Kind = parsed
	item.FileTypes = fileTypes.String
	item.Width, item.Height = width.Int64, height.Int64
	item.Pinned, item.Favorite = pinned != 0, favorite != 0
	item.Sensitive = sensitive != 0
	item.Note = note.String
	if groupID.Valid {
		gid := groupID.Int64
		item.GroupID = &gid
	}
	return nil
}

// rowScanner 是 *sql.Row 与 *sql.Rows 的公共部分。
type rowScanner interface {
	Scan(dest ...any) error
}

// scanItem 把数据库行转成 model.Item。
func scanItem(row rowScanner) (model.Item, error) {
	var (
		item                        model.Item
		kind                        string
		fileTypes, note             sql.NullString
		width, height               sql.NullInt64
		groupID                     sql.NullInt64
		pinned, favorite, sensitive int64
	)
	if err := row.Scan(&item.ID, &item.ContentHash, &kind, &item.Content, &fileTypes,
		&width, &height, &item.UseCount, &pinned, &favorite, &note, &groupID,
		&sensitive, &item.CreatedAt, &item.UpdatedAt); err != nil {
		return model.Item{}, err
	}
	parsed, ok := model.ParseKind(kind)
	if !ok {
		return model.Item{}, fmt.Errorf("未知的 kind: %s", kind)
	}
	item.Kind = parsed
	item.FileTypes = fileTypes.String
	item.Width, item.Height = width.Int64, height.Int64
	item.Pinned, item.Favorite = pinned != 0, favorite != 0
	item.Sensitive = sensitive != 0
	item.Note = note.String
	if groupID.Valid {
		gid := groupID.Int64
		item.GroupID = &gid
	}
	return item, nil
}

func boolInt(v bool) int64 {
	if v {
		return 1
	}
	return 0
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func joinComma(parts []string) string {
	out := ""
	for i, p := range parts {
		if i > 0 {
			out += ", "
		}
		out += p
	}
	return out
}

// nextMetaAt 是这次元数据改动要写的时间戳：一定严格晚于本条现存的
// updated_at 与 meta_at（时间戳只到毫秒，打平就等于丢改动）。
func nextMetaAt(db *sql.DB, id int64) string {
	var floor string
	if err := db.QueryRow("SELECT COALESCE(max(updated_at, meta_at), '') FROM items WHERE id = ?", id).Scan(&floor); err != nil {
		return model.Now()
	}
	now := model.Now()
	if floor != "" && now <= floor {
		return model.After(floor)
	}
	return now
}

// OCRText 读某条识别出来的文字（没有识别过就是空串）。
//
// ocr_text 是本机派生数据：不进同步包、不碰 updated_at/meta_at（不该影响排序，也不该触发重推）。
func OCRText(db *sql.DB, id int64) string {
	var text string
	if err := db.QueryRow("SELECT ifnull(ocr_text, '') FROM items WHERE id = ?", id).Scan(&text); err != nil {
		return ""
	}
	return text
}

// SetOCRText 写识别结果；只动 ocr_text，其余列保持不变（FTS 触发器会把索引一起更新）。
func SetOCRText(db *sql.DB, id int64, text string) error {
	_, err := db.Exec("UPDATE items SET ocr_text = ? WHERE id = ?", text, id)
	return err
}

// BlobSynced 报告这张图片的原图是否已经推到过远端。
func BlobSynced(db *sql.DB, hash string) (bool, error) {
	var one int
	err := db.QueryRow("SELECT 1 FROM synced_blobs WHERE hash = ?", hash).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// MarkBlobSynced 记下「这张图片的原图在远端已经有了」。
func MarkBlobSynced(db *sql.DB, hash string) error {
	_, err := db.Exec(`INSERT INTO synced_blobs(hash, synced_at) VALUES (?, ?)
		ON CONFLICT(hash) DO UPDATE SET synced_at = excluded.synced_at`, hash, model.Now())
	return err
}
