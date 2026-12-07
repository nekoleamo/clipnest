// 片段库：模板文本（snippets）。
//
// 与历史条目完全分开：片段是用户自己建的模板，不参与去重、不计使用次数、不裁剪。
// 同步靠 sid（跨设备稳定） + meta_at（最后一次改动时间） + deleted_at（墓碑，软删）。
package db

import (
	"database/sql"
	"errors"
	"strings"

	"github.com/google/uuid"

	"clipnest/internal/model"
)

// Snippet 是一条片段模板。
type Snippet struct {
	ID        int64
	SID       string // 跨设备稳定标识（uuid）
	Name      string
	Body      string // 模板原文（占位符在粘贴/复制时才替换）
	CreatedAt string
	UpdatedAt string
	MetaAt    string
	DeletedAt string // 非空 = 已删（墓碑，留着把删除传播给对端）
}

// maxSnippetRunes 是片段正文的上限：片段是手写模板，不是历史条目，给宽一点但不无限。
const maxSnippetRunes = 20000

// maxSnippetName 是片段名字的上限。
const maxSnippetName = 80

// SnippetTombstoneKeep 是墓碑保留天数：超过这个时间已删片段的墓碑可以清掉（对端早该收到了）。
const SnippetTombstoneKeep = 90

// ListSnippets 列出片段（不含墓碑），q 非空时按名字与正文做子串匹配。
func ListSnippets(db *sql.DB, q string) ([]Snippet, error) {
	needle := strings.TrimSpace(q)
	sqlText := `SELECT id, sid, name, body, created_at, updated_at, meta_at, ifnull(deleted_at, '')
		FROM snippets WHERE deleted_at IS NULL`
	var args []any
	if needle != "" {
		like := "%" + likeEscape(needle) + "%"
		sqlText += ` AND (name LIKE ? ESCAPE '\' OR body LIKE ? ESCAPE '\')`
		args = append(args, like, like)
	}
	sqlText += " ORDER BY updated_at DESC, id DESC"

	rows, err := db.Query(sqlText, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Snippet, 0, 16)
	for rows.Next() {
		s, err := scanSnippet(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func scanSnippet(row rowScanner) (Snippet, error) {
	var s Snippet
	err := row.Scan(&s.ID, &s.SID, &s.Name, &s.Body, &s.CreatedAt, &s.UpdatedAt, &s.MetaAt, &s.DeletedAt)
	return s, err
}

// GetSnippet 按本地 id 取一条（含已删的）。
func GetSnippet(db *sql.DB, id int64) (Snippet, bool, error) {
	row := db.QueryRow(`SELECT id, sid, name, body, created_at, updated_at, meta_at, ifnull(deleted_at, '')
		FROM snippets WHERE id = ?`, id)
	s, err := scanSnippet(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Snippet{}, false, nil
	}
	return s, err == nil, err
}

// CreateSnippet 新建一条：名字与正文都做长度与空白清理，sid 现生成。
func CreateSnippet(db *sql.DB, name, body string) (int64, error) {
	name, body = cleanSnippet(name, body)
	if name == "" {
		return 0, errors.New("片段名字不能为空")
	}
	now := model.Now()
	res, err := db.Exec(`INSERT INTO snippets(sid, name, body, created_at, updated_at, meta_at)
		VALUES (?, ?, ?, ?, ?, ?)`, uuid.NewString(), name, body, now, now, now)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// UpdateSnippet 改名字与正文。
//
// meta_at 必须严格大于原来的 updated_at/meta_at，否则同一毫秒里改两次会被对端当成「不新」而丢掉。
func UpdateSnippet(db *sql.DB, id int64, name, body string) error {
	name, body = cleanSnippet(name, body)
	if name == "" {
		return errors.New("片段名字不能为空")
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	at, err := nextSnippetMetaAt(tx, id)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE snippets SET name = ?, body = ?, updated_at = ?, meta_at = ? WHERE id = ?`,
		name, body, model.Now(), at, id); err != nil {
		return err
	}
	return tx.Commit()
}

// DeleteSnippet 软删一条：留墓碑（deleted_at + meta_at），同步靠它把删除传到对端。
func DeleteSnippet(db *sql.DB, id int64) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	at, err := nextSnippetMetaAt(tx, id)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE snippets SET deleted_at = ?, meta_at = ? WHERE id = ? AND deleted_at IS NULL`,
		model.Now(), at, id); err != nil {
		return err
	}
	return tx.Commit()
}

// PruneSnippetTombstones 清掉太老的墓碑（对端早就该收到了）。
func PruneSnippetTombstones(db *sql.DB, cutoff string) (int, error) {
	res, err := db.Exec(`DELETE FROM snippets WHERE deleted_at IS NOT NULL AND deleted_at < ?`, cutoff)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// CountSnippets 是现存片段数（不含墓碑）。
func CountSnippets(db *sql.DB) (int64, error) {
	var n int64
	err := db.QueryRow("SELECT count(*) FROM snippets WHERE deleted_at IS NULL").Scan(&n)
	return n, err
}

// nextSnippetMetaAt 是片段版的 nextMetaAt：保证 meta_at 严格大于这一行原来的
// updated_at/meta_at（同一毫秒里改两次，对端 merge 会当成「不比本地新」而丢掉）。
func nextSnippetMetaAt(tx *sql.Tx, id int64) (string, error) {
	var floor string
	if err := tx.QueryRow("SELECT COALESCE(max(updated_at, meta_at), '') FROM snippets WHERE id = ?", id).
		Scan(&floor); err != nil {
		return "", err
	}
	now := model.Now()
	if floor != "" && now <= floor {
		return model.After(floor), nil
	}
	return now, nil
}

// cleanSnippet 去掉首尾空白、截断超长部分。
func cleanSnippet(name, body string) (string, string) {
	name = strings.TrimSpace(name)
	body = strings.TrimSpace(body)
	if r := []rune(name); len(r) > maxSnippetName {
		name = string(r[:maxSnippetName])
	}
	if r := []rune(body); len(r) > maxSnippetRunes {
		body = string(r[:maxSnippetRunes])
	}
	return name, body
}
