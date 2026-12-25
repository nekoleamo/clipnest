package sync

import (
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"clipnest/internal/db"
	"clipnest/internal/logfile"
	"clipnest/internal/model"
	"clipnest/internal/paths"
)

// FormatVersion 是载荷格式版本。
const FormatVersion = 1

// Coder 是编解码器（加密与否由调用方决定）。
type Coder func([]byte) ([]byte, error)

// Change 是一个设备传给别的设备的变更。
type Change struct {
	Op          string    `json:"op"`
	Item        *SyncItem `json:"item,omitempty"`
	ContentHash string    `json:"content_hash,omitempty"`
	DeletedAt   string    `json:"deleted_at,omitempty"`
}

// SyncItem 是跨设备传输的条目（去掉本地自增 id，分组换成名字）。
type SyncItem struct {
	ContentHash string  `json:"content_hash"`
	Kind        string  `json:"kind"`
	Content     string  `json:"content"`
	FileTypes   *string `json:"file_types"`
	Width       *int64  `json:"width"`
	Height      *int64  `json:"height"`
	UseCount    int64   `json:"use_count"`
	Pinned      bool    `json:"pinned"`
	Favorite    bool    `json:"favorite"`
	Note        *string `json:"note"`
	Group       *string `json:"group"`
	Sensitive   bool    `json:"sensitive"`
	CreatedAt   string  `json:"created_at"`
	UpdatedAt   string  `json:"updated_at"`
	// MetaAt 是元数据（置顶/收藏/敏感/备注/分组）最后一次改动的时间；
	// 契约 6 不刷新 updated_at，所以增量导出要同时看这一列。
	MetaAt string `json:"meta_at,omitempty"`
}

// Package 是一台设备一次导出的增量包。
type Package struct {
	Version    int      `json:"version"`
	DeviceID   string   `json:"device_id"`
	ExportedAt string   `json:"exported_at"`
	Changes    []Change `json:"changes"`
	// Snippets 是片段的增量（独立于 items：片段按 sid 对齐、不走去重、也不进历史裁剪）。
	// 老版本包没有这一段，按空处理。
	Snippets []SnippetChange `json:"snippets,omitempty"`
}

// SnippetChange 是一次片段变更；Deleted 为真时只需要 SID 与 MetaAt。
type SnippetChange struct {
	SID       string `json:"sid"`
	Name      string `json:"name,omitempty"`
	Body      string `json:"body,omitempty"`
	CreatedAt string `json:"created_at,omitempty"`
	UpdatedAt string `json:"updated_at,omitempty"`
	MetaAt    string `json:"meta_at"`
	Deleted   bool   `json:"deleted,omitempty"`
}

// ApplyReport 是合并结果。
type ApplyReport struct {
	Inserted int
	Updated  int
	Skipped  int
	Deleted  int
	// Rejected 是被入口闸门拒掉的条目（kind 不认识、content_hash 与 ContentHash(kind,content)
	// 不一致、图片 content 不是哈希、delete 墓碑 content_hash 非法或 DeletedAt 不是 TimeLayout、
	// upsert 缺 Item、条目/片段 updated_at/created_at/meta_at 非法、片段 SID 为空）：
	// 与 Skipped 分开，否则「同步没报错但图片没了」这种会看不出来
	Rejected int
	// 片段单独计数（它们与条目是两套东西，混在一起看不清到底动了什么）
	SnippetsInserted int
	SnippetsUpdated  int
	SnippetsDeleted  int
}

// Changed 报告这次合并有没有真的改动数据。
func (r ApplyReport) Changed() bool {
	return r.Inserted+r.Updated+r.Deleted+r.SnippetsInserted+r.SnippetsUpdated+r.SnippetsDeleted > 0
}

func (r *ApplyReport) merge(other ApplyReport) {
	r.SnippetsInserted += other.SnippetsInserted
	r.SnippetsUpdated += other.SnippetsUpdated
	r.SnippetsDeleted += other.SnippetsDeleted
	r.Inserted += other.Inserted
	r.Updated += other.Updated
	r.Skipped += other.Skipped
	r.Deleted += other.Deleted
	r.Rejected += other.Rejected
}

// SyncReport 是一轮同步的结果。
type SyncReport struct {
	Pushed      int
	Pulled      int
	BlobsPushed int
	BlobsPulled int
	Applied     ApplyReport
	// Endpoint 是本轮实际用的入口（局域网 / Tailscale / 本地目录）。
	Endpoint string
}

// syncTimeGlob 与 model.TimeLayout 同形状的 GLOB 模式，用来在 SQL 里挑出「时间戳格式非法」的行。
// 脏时间戳字典序可能小于 since（如 "0000"），只靠 >= 永远选不出来，归一化分支就成死代码。
const syncTimeGlob = "[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]T[0-9][0-9]:[0-9][0-9]:[0-9][0-9].[0-9][0-9][0-9]Z"

// timeFix 是导出时归一化后要回写落库的时间戳（id = items.content_hash / snippets.sid）。
type timeFix struct {
	id      string
	a, b, c string // created_at, updated_at, meta_at
}

// ExportChanges 导出「自 since 之后变化」的条目与墓碑；since 为 nil 表示全量。
func ExportChanges(db *sql.DB, since *string) ([]Change, error) {
	sinceAt := ""
	if since != nil {
		sinceAt = *since
	}

	rows, err := db.Query(`SELECT i.content_hash, i.kind, i.content, i.file_types, i.width, i.height,
			i.use_count, i.pinned, i.favorite, i.note, g.name, i.sensitive, i.created_at, i.updated_at, i.meta_at
		FROM items i LEFT JOIN groups g ON g.id = i.group_id
		WHERE i.updated_at >= ? OR i.meta_at >= ?
			OR i.updated_at NOT GLOB ? OR (i.meta_at <> '' AND i.meta_at NOT GLOB ?)
		ORDER BY i.updated_at, i.id`, sinceAt, sinceAt, syncTimeGlob, syncTimeGlob)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Change
	var fixes []timeFix
	for rows.Next() {
		var (
			item                   SyncItem
			fileTypes, note, group sql.NullString
			width, height          sql.NullInt64
			pinned, favorite, sens int64
		)
		if err := rows.Scan(&item.ContentHash, &item.Kind, &item.Content, &fileTypes,
			&width, &height, &item.UseCount, &pinned, &favorite, &note, &group, &sens,
			&item.CreatedAt, &item.UpdatedAt, &item.MetaAt); err != nil {
			return nil, err
		}
		item.FileTypes = nullableStr(fileTypes)
		item.Note = nullableStr(note)
		item.Group = nullableStr(group)
		item.Width = nullableInt(width)
		item.Height = nullableInt(height)
		item.Pinned, item.Favorite, item.Sensitive = pinned != 0, favorite != 0, sens != 0
		if !validSyncTime(item.UpdatedAt) || (item.CreatedAt != "" && !validSyncTime(item.CreatedAt)) ||
			(item.MetaAt != "" && !validSyncTime(item.MetaAt)) {
			// 升级前遗留的脏时间戳（正常已被 v9 迁移修好）：不静默丢包（否则条目永久不可同步），
			// 归一化成合法值再发：updated_at 退回合法 created_at，否则用当前时间；其余退回 updated_at。
			Logf("SYNC export sanitize bad item timestamp updated_len=%d meta_len=%d", len(item.UpdatedAt), len(item.MetaAt))
			if !validSyncTime(item.UpdatedAt) {
				if validSyncTime(item.CreatedAt) {
					item.UpdatedAt = item.CreatedAt
				} else {
					item.UpdatedAt = Now()
				}
			}
			if item.CreatedAt != "" && !validSyncTime(item.CreatedAt) {
				item.CreatedAt = item.UpdatedAt
			}
			if item.MetaAt != "" && !validSyncTime(item.MetaAt) {
				item.MetaAt = item.UpdatedAt
			}
			// 修好的值回写落库：脏行只被修一次，不再每轮命中「非合法格式」旁路重发
			fixes = append(fixes, timeFix{item.ContentHash, item.CreatedAt, item.UpdatedAt, item.MetaAt})
		}
		out = append(out, Change{Op: "upsert", Item: &item})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	for _, f := range fixes {
		if _, err := db.Exec("UPDATE items SET created_at = ?, updated_at = ?, meta_at = ? WHERE content_hash = ?",
			f.a, f.b, f.c, f.id); err != nil {
			return nil, err
		}
	}

	// 用 >= 而不是 >：上界是导出前取的 exportedAt，同一毫秒内的改动会正好落在边界上；
	// 重复发送是幂等的（合并侧按时间戳判新旧），漏发则会永久丢。
	tombs, err := db.Query("SELECT content_hash, deleted_at FROM tombstones WHERE deleted_at >= ?", sinceAt)
	if err != nil {
		return nil, err
	}
	defer tombs.Close()
	for tombs.Next() {
		var hash, deletedAt string
		if err := tombs.Scan(&hash, &deletedAt); err != nil {
			return nil, err
		}
		if !validSyncTime(deletedAt) {
			// 升级前落库的脏时间戳：不导出（否则对端每轮拒收、日志刷屏，且 max() 永远修不回来）
			Logf("SYNC export skip bad tombstone deleted_at len=%d", len(deletedAt))
			continue
		}
		out = append(out, Change{Op: "delete", ContentHash: hash, DeletedAt: deletedAt})
	}
	return out, tombs.Err()
}

// mergedResult 是单条合并的结论。
type mergedResult int

const (
	mergedInserted mergedResult = iota
	mergedUpdated
	mergedSkipped
	mergedRejected // 入口闸门拒掉（不是「本地这份不旧」那种正常跳过）
)

// ExportSnippets 导出「自 since 之后变化」的片段（含墓碑）；since 为 nil 表示全量。
func ExportSnippets(db *sql.DB, since *string) ([]SnippetChange, error) {
	sinceAt := ""
	if since != nil {
		sinceAt = *since
	}
	rows, err := db.Query(`SELECT sid, name, body, created_at, updated_at, meta_at, ifnull(deleted_at, '')
		FROM snippets WHERE meta_at >= ? OR meta_at NOT GLOB ? ORDER BY meta_at, id`, sinceAt, syncTimeGlob)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []SnippetChange
	var sfixes []timeFix
	for rows.Next() {
		var (
			c       SnippetChange
			deleted string
		)
		if err := rows.Scan(&c.SID, &c.Name, &c.Body, &c.CreatedAt, &c.UpdatedAt, &c.MetaAt, &deleted); err != nil {
			return nil, err
		}
		c.Deleted = deleted != ""
		if !validSyncTime(c.MetaAt) || (c.CreatedAt != "" && !validSyncTime(c.CreatedAt)) ||
			(c.UpdatedAt != "" && !validSyncTime(c.UpdatedAt)) {
			// 同条目：脏时间戳归一化再发，不静默丢包。
			Logf("SYNC export sanitize bad snippet timestamp meta_len=%d", len(c.MetaAt))
			if !validSyncTime(c.MetaAt) {
				if validSyncTime(c.UpdatedAt) {
					c.MetaAt = c.UpdatedAt
				} else {
					c.MetaAt = Now()
				}
			}
			if c.CreatedAt != "" && !validSyncTime(c.CreatedAt) {
				c.CreatedAt = c.MetaAt
			}
			if c.UpdatedAt != "" && !validSyncTime(c.UpdatedAt) {
				c.UpdatedAt = c.MetaAt
			}
			sfixes = append(sfixes, timeFix{c.SID, c.CreatedAt, c.UpdatedAt, c.MetaAt})
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	for _, f := range sfixes {
		if _, err := db.Exec("UPDATE snippets SET created_at = ?, updated_at = ?, meta_at = ? WHERE sid = ?",
			f.a, f.b, f.c, f.id); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ApplySnippets 合并对端的片段增量：按 sid 对齐，meta_at 更新的那份说了算。
func ApplySnippets(db *sql.DB, changes []SnippetChange) (ApplyReport, error) {
	tx, err := db.Begin()
	if err != nil {
		return ApplyReport{}, err
	}
	defer tx.Rollback()

	var report ApplyReport
	for _, c := range changes {
		if c.SID == "" {
			Logf("SYNC merge reject snippet with empty sid")
			report.Rejected++
			continue
		}
		if !validSyncTime(c.MetaAt) ||
			(!c.Deleted && (!validSyncTime(c.CreatedAt) || !validSyncTime(c.UpdatedAt))) ||
			(c.Deleted && ((c.CreatedAt != "" && !validSyncTime(c.CreatedAt)) || (c.UpdatedAt != "" && !validSyncTime(c.UpdatedAt)))) {
			Logf("SYNC merge reject bad snippet timestamp meta_len=%d", len(c.MetaAt))
			report.Rejected++
			continue
		}
		var (
			localID int64
			localAt string
		)
		err := tx.QueryRow("SELECT id, meta_at FROM snippets WHERE sid = ?", c.SID).Scan(&localID, &localAt)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			if c.Deleted {
				report.Skipped++
				continue
			}
			if _, err := tx.Exec(`INSERT INTO snippets(sid, name, body, created_at, updated_at, meta_at)
				VALUES (?, ?, ?, ?, ?, ?)`,
				c.SID, c.Name, c.Body, c.CreatedAt, c.UpdatedAt, c.MetaAt); err != nil {
				return report, err
			}
			report.SnippetsInserted++
		case err != nil:
			return report, err
		default:
			// 本地 meta_at 也可能是升级前遗留的脏值（如 "9999"）：不校验直接比会让远端永远更新不进来
			if localAt != "" && !validSyncTime(localAt) {
				Logf("SYNC merge sanitize bad local snippet meta_at len=%d", len(localAt))
				localAt = ""
			}
			if c.MetaAt <= localAt {
				report.Skipped++ // 本地这份不旧，别用旧数据盖回去
				continue
			}
			if c.Deleted {
				if _, err := tx.Exec("UPDATE snippets SET deleted_at = ?, meta_at = ? WHERE id = ?",
					c.MetaAt, c.MetaAt, localID); err != nil {
					return report, err
				}
				report.SnippetsDeleted++
				continue
			}
			if _, err := tx.Exec(`UPDATE snippets SET name = ?, body = ?, updated_at = ?, meta_at = ?
				WHERE id = ?`, c.Name, c.Body, c.UpdatedAt, c.MetaAt, localID); err != nil {
				return report, err
			}
			report.SnippetsUpdated++
		}
	}
	if err := tx.Commit(); err != nil {
		return report, err
	}
	return report, nil
}

// ApplyChanges 把别人的变更合并进本地库（一个事务）。
func ApplyChanges(db *sql.DB, changes []Change) (ApplyReport, error) {
	tx, err := db.Begin()
	if err != nil {
		return ApplyReport{}, err
	}
	defer tx.Rollback()

	var report ApplyReport
	for _, change := range changes {
		switch change.Op {
		case "upsert":
			if change.Item == nil {
				Logf("SYNC merge reject upsert with nil item")
				report.Rejected++
				continue
			}
			switch merged, err := mergeItem(tx, change.Item); {
			case err != nil:
				return report, err
			case merged == mergedInserted:
				report.Inserted++
			case merged == mergedUpdated:
				report.Updated++
			case merged == mergedRejected:
				report.Rejected++
			default:
				report.Skipped++
			}
		case "delete":
			// 墓碑的 content_hash 与条目同一道格式闸门：只收 64 位小写 hex，
			// 避免对端塞脏键进 tombstones（不是自身产出的格式就不是有效墓碑）。
			if !validContentHash(change.ContentHash) {
				Logf("SYNC merge reject bad tombstone content_hash len=%d", len(change.ContentHash))
				report.Rejected++ // 脏数据拒收（与 Skipped=合法但本地无此条目 分账，否则日志/状态看不到）
				continue
			}
			// DeletedAt 同闸门：必须能按 model.TimeLayout 解析，否则 "9999" 之类会永久压住复活，
			// 垃圾时间戳还会经 ExportChanges 回传污染对端。
			if !validSyncTime(change.DeletedAt) {
				Logf("SYNC merge reject bad tombstone deleted_at len=%d", len(change.DeletedAt))
				report.Rejected++
				continue
			}
			ok, err := applyTombstone(tx, change.ContentHash, change.DeletedAt)
			if err != nil {
				return report, err
			}
			if ok {
				report.Deleted++
			} else {
				report.Skipped++
			}
		default:
			// 未知 op 保持 Skipped：前向兼容（新版本对端可能加 op），不按脏包拒收
			report.Skipped++
		}
	}
	if err := tx.Commit(); err != nil {
		return report, err
	}
	return report, nil
}

func mergeItem(tx *sql.Tx, remote *SyncItem) (mergedResult, error) {
	// Kind 完全由对端控制：先按枚举白名单归一化，`"Image"`、`"image\n"` 这种
	// 既不能绕过下面的图片校验，也不会以脏值落库（否则显示/派生逻辑会二次踩雷）。
	kind, ok := model.ParseKind(remote.Kind)
	if !ok {
		Logf("SYNC merge reject unknown kind %q", logfile.Clip(remote.Kind, 32))
		return mergedRejected, nil
	}
	// 批 3（2026-12-25）：远端给的 content_hash 不能直接当唯一键 —— 契约 1 要求
	// content_hash == ContentHash(kind, content)。对端发 kind="text"、content="hello"、
	// content_hash=任意值会插出一行不一致的主键（重复条目、墓碑删不掉）。
	// 日志不带内容明文（剪贴板内容可能是口令）：只记 kind 与长度。
	if h := model.ContentHash(kind, remote.Content); h != remote.ContentHash {
		Logf("SYNC merge reject content_hash mismatch kind=%s content_len=%d",
			string(kind), len(remote.Content))
		return mergedRejected, nil
	}
	// 图片条目的 content 必须是合法哈希：它会拿来拼本地图片路径与远端 blob 路径。
	// 对端/备份带来的 `../../x` 在这里就挡掉，别等落库之后到处再防。
	if kind == model.KindImage {
		if _, ok := paths.ImageHashOf(remote.Content); !ok {
			Logf("SYNC merge reject bad image content len=%d", len(remote.Content))
			return mergedRejected, nil
		}
	}
	// 时间戳必须是 model.TimeLayout：对端塞 "9999-…" 会让条目永压本机更新、永远删不掉。
	// MetaAt 允许空（老版本载荷无此字段），CreatedAt 允许空（老载荷）。
	if !validSyncTime(remote.UpdatedAt) || (remote.CreatedAt != "" && !validSyncTime(remote.CreatedAt)) ||
		(remote.MetaAt != "" && !validSyncTime(remote.MetaAt)) {
		Logf("SYNC merge reject bad timestamp updated_len=%d meta_len=%d", len(remote.UpdatedAt), len(remote.MetaAt))
		return mergedRejected, nil
	}
	// 本地已经删了（墓碑更新的那条）：不要再被旧数据复活。
	if deletedAt, ok, err := tombstoneOf(tx, remote.ContentHash); err != nil {
		return mergedSkipped, err
	} else if ok && deletedAt >= remote.UpdatedAt {
		return mergedSkipped, nil
	}

	var groupID any
	if remote.Group != nil {
		id, err := ensureGroup(tx, *remote.Group)
		if err != nil {
			return mergedSkipped, err
		}
		groupID = id
	}

	var (
		localID      int64
		localUses    int64
		localUpdated string
		localMeta    string
	)
	err := tx.QueryRow("SELECT id, use_count, updated_at, meta_at FROM items WHERE content_hash = ?",
		remote.ContentHash).Scan(&localID, &localUses, &localUpdated, &localMeta)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if _, err := tx.Exec(`INSERT INTO items(content_hash, kind, content, file_types, width, height,
				use_count, pinned, favorite, note, group_id, sensitive, created_at, updated_at, meta_at,
				content_head, content_len)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			remote.ContentHash, string(kind), remote.Content, remote.FileTypes, remote.Width,
			remote.Height, remote.UseCount, boolInt(remote.Pinned), boolInt(remote.Favorite),
			remote.Note, groupID, boolInt(remote.Sensitive), remote.CreatedAt, remote.UpdatedAt,
			freshAt(remote.UpdatedAt, remote.MetaAt),
			db.HeadOf(string(kind), remote.Content), db.RuneLen(remote.Content)); err != nil {
			return mergedSkipped, err
		}
		return mergedInserted, nil
	case err != nil:
		return mergedSkipped, err
	}

	// 使用次数取 max：重复拉取不会膨胀，也不会丢次数。
	uses := localUses
	if remote.UseCount > uses {
		uses = remote.UseCount
	}
	// 本地 updated_at/meta_at 也可能是升级前遗留的脏值（如 "9999"）：不校验直接比会让远端永远
	// 更新不进来（本地永久不可更新）。脏值按「最早」处理（空串），让远端合法值胜出并覆盖。
	if !validSyncTime(localUpdated) {
		Logf("SYNC merge sanitize bad local updated_at len=%d", len(localUpdated))
		localUpdated = ""
	}
	if localMeta != "" && !validSyncTime(localMeta) {
		Logf("SYNC merge sanitize bad local meta_at len=%d", len(localMeta))
		localMeta = ""
	}
	// 谁更新：内容/使用看 updated_at，元数据看 meta_at，取两者里更晚的那个比
	if freshAt(remote.UpdatedAt, remote.MetaAt) <= freshAt(localUpdated, localMeta) {
		if uses != localUses {
			if _, err := tx.Exec("UPDATE items SET use_count = ? WHERE id = ?", uses, localID); err != nil {
				return mergedSkipped, err
			}
			return mergedUpdated, nil
		}
		return mergedSkipped, nil
	}
	if _, err := tx.Exec(`UPDATE items SET kind = ?, content = ?, file_types = ?, width = ?, height = ?,
			use_count = ?, pinned = ?, favorite = ?, note = ?, group_id = ?, sensitive = ?,
			updated_at = ?, meta_at = ?, content_head = ?, content_len = ?
		WHERE id = ?`,
		string(kind), remote.Content, remote.FileTypes, remote.Width, remote.Height, uses,
		boolInt(remote.Pinned), boolInt(remote.Favorite), remote.Note, groupID,
		boolInt(remote.Sensitive), remote.UpdatedAt, freshAt(remote.UpdatedAt, remote.MetaAt),
		db.HeadOf(string(kind), remote.Content), db.RuneLen(remote.Content), localID); err != nil {
		return mergedSkipped, err
	}
	return mergedUpdated, nil
}

func tombstoneOf(tx *sql.Tx, hash string) (string, bool, error) {
	var deletedAt string
	err := tx.QueryRow("SELECT deleted_at FROM tombstones WHERE content_hash = ?", hash).Scan(&deletedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if !validSyncTime(deletedAt) {
		// 升级前落库的脏时间戳（如 "9999"）：当无墓碑处理，否则会永久压住复活并被继续导出
		Logf("SYNC merge ignore bad tombstone deleted_at len=%d", len(deletedAt))
		return "", false, nil
	}
	return deletedAt, true, nil
}

// validSyncTime 对端传入的时间戳必须是 model.TimeLayout（UTC 毫秒精度）。
func validSyncTime(s string) bool {
	_, err := time.Parse(model.TimeLayout, s)
	return err == nil
}

// validContentHash 与系统自己产出的 content_hash 同格式：64 位小写十六进制（blake3 32B）。
func validContentHash(h string) bool {
	if len(h) != 64 {
		return false
	}
	for i := 0; i < len(h); i++ {
		c := h[i]
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') {
			continue
		}
		return false
	}
	return true
}

// applyTombstone 墓碑时间不早于（>=）本地条目的更新时间就删（相等边界也删）；返回是否真删了。
// 调用方 ApplyChanges 已前置 validSyncTime(deletedAt)；这里再守一道，任何非法时间戳都不落库。
func applyTombstone(tx *sql.Tx, hash, deletedAt string) (bool, error) {
	if !validSyncTime(deletedAt) {
		return false, errors.New("applyTombstone: invalid deleted_at")
	}
	var localUpdated string
	err := tx.QueryRow("SELECT updated_at FROM items WHERE content_hash = ?", hash).Scan(&localUpdated)
	hasLocal := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}

	// 墓碑照收（幂等，也防止之后再被旧数据复活）。已有脏 deleted_at（升级前遗留）不参与 max，
	// 直接用本次的合法值覆盖——否则 max("9999", 新值) 永远保留脏值。
	var prev string
	perr := tx.QueryRow("SELECT deleted_at FROM tombstones WHERE content_hash = ?", hash).Scan(&prev)
	switch {
	case errors.Is(perr, sql.ErrNoRows):
		if _, err := tx.Exec("INSERT INTO tombstones(content_hash, deleted_at, device_id) VALUES (?, ?, NULL)",
			hash, deletedAt); err != nil {
			return false, err
		}
	case perr != nil:
		return false, perr
	default:
		keep := prev
		if !validSyncTime(prev) || deletedAt > prev {
			keep = deletedAt
		}
		if keep != prev {
			if _, err := tx.Exec("UPDATE tombstones SET deleted_at = ? WHERE content_hash = ?", keep, hash); err != nil {
				return false, err
			}
		}
	}
	// 本地 updated_at 是脏值（升级前遗留）不能挡住合法墓碑，否则条目永久不可删。
	if hasLocal && (!validSyncTime(localUpdated) || localUpdated <= deletedAt) {
		if _, err := tx.Exec("DELETE FROM items WHERE content_hash = ?", hash); err != nil {
			return false, err
		}
		return true, nil
	}
	return false, nil
}

func ensureGroup(tx *sql.Tx, name string) (int64, error) {
	if _, err := tx.Exec("INSERT INTO groups(name) VALUES (?) ON CONFLICT(name) DO NOTHING", name); err != nil {
		return 0, err
	}
	var id int64
	err := tx.QueryRow("SELECT id FROM groups WHERE name = ?", name).Scan(&id)
	return id, err
}

// MarshalPackage 编码增量包（测试与传输复用）。
func MarshalPackage(p Package) ([]byte, error) { return json.Marshal(p) }

// UnmarshalPackage 解码增量包。
func UnmarshalPackage(data []byte) (Package, error) {
	var p Package
	err := json.Unmarshal(data, &p)
	return p, err
}

// Now 是当前时间戳（与 model.Now 一致）。
func Now() string { return model.Now() }

func nullableStr(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	s := v.String
	return &s
}

func nullableInt(v sql.NullInt64) *int64 {
	if !v.Valid {
		return nil
	}
	n := v.Int64
	return &n
}

func boolInt(v bool) int64 {
	if v {
		return 1
	}
	return 0
}

var _ = time.Now

// freshAt 是「这条数据最后一次变」的时间：内容/使用看 updated_at，元数据看 meta_at。
//
// 老版本载荷没有 meta_at（空串），此时退回 updated_at，保持向后兼容。
func freshAt(updatedAt, metaAt string) string {
	if metaAt > updatedAt {
		return metaAt
	}
	return updatedAt
}
