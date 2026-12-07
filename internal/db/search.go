// 查询与搜索。
//
// 契约 7：长词（≥3 个字符）走 FTS5（trigram 索引要求至少 3 个字符），
// 短词/单个汉字降级 LIKE；两者都只在 content 与 note 上匹配。
// 契约 8：置顶恒排最前，其后按 updated_at 倒序。
package db

import (
	"database/sql"
	"strings"

	"clipnest/internal/model"
)

// FTSMinChars 是走 FTS5 的最短查询长度（字符数）。
const FTSMinChars = 3

// Filter 是过滤条件；字段为零值表示该维度不过滤。
type Filter struct {
	Kinds     []model.ItemKind
	GroupID   *int64
	NoGroup   bool // true = 只要未分组的
	Favorite  *bool
	Pinned    *bool
	Sensitive *bool // nil = 不过滤；false = 排除敏感条目
	// Since / Until 是 updated_at 的区间（时间筛选）：Since 含（>=），Until 不含（<）。
	// 时间戳是固定宽度的 UTC 字符串，字符串比较就等于时间比较。
	Since *string
	Until *string
}

// Page 是分页。
type Page struct {
	Limit  int64
	Offset int64
}

// DefaultPage 是默认分页。
var DefaultPage = Page{Limit: 200}

// Query 是只要条目的老入口（测试与一次性读取用）。
func Query(db *sql.DB, q string, filter Filter, page Page) ([]model.Item, error) {
	where, values := whereClause(q, filter)
	values = append(values, max0(page.Limit), max0(page.Offset))

	sqlText := "SELECT " + ItemColumns + " FROM " + listFrom(q) + where +
		" ORDER BY pinned DESC, updated_at DESC, id DESC LIMIT ? OFFSET ?"
	rows, err := db.Query(sqlText, values...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]model.Item, 0, 32)
	for rows.Next() {
		item, err := scanItem(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// listFrom 返回列表查询的 FROM 子句：走 FTS 时钉死 items_order 索引。
//
// 不钉的话，SQLite 会把 FTS 命中集物化后整段排序（计划里 USE TEMP B-TREE FOR ORDER BY）：
// 5000 条命中要 16.7ms，因为每个命中都要序还要读正文前缀。钉住索引后改成
// 「按 (pinned, updated_at, id) 顺序扫 items，逐行查命中集（BLOOM FILTER）」，
// 常见词整页 201 条 1.3ms，选择性查询（命中 1 条）0.48ms、零命中 0.44ms——都够快。
func listFrom(q string) string {
	if usesFTS(q) {
		return "items INDEXED BY items_order"
	}
	return "items"
}

// usesFTS 判断这个查询词会走 FTS（否则走 LIKE 或不过滤）。
func usesFTS(q string) bool {
	return len([]rune(strings.TrimSpace(q))) >= FTSMinChars
}

// CountQuery 统计条数（分页用）；filter 语义同 Query。
func CountQuery(db *sql.DB, q string, filter Filter) (int64, error) {
	where, values := whereClause(q, filter)
	var n int64
	err := db.QueryRow("SELECT count(*) FROM items"+where, values...).Scan(&n)
	return n, err
}

// whereClause 拼 WHERE 与参数；搜索词为空时不限搜索维度。
func whereClause(q string, filter Filter) (string, []any) {
	needle := strings.TrimSpace(q)
	var parts []string
	var values []any

	if needle != "" {
		if len([]rune(needle)) >= FTSMinChars {
			// 整串当短语查，避免用户输入的 - * ( 被当成 FTS 语法。
			//
			// 这里用 IN 而不是 EXISTS：EXPLAIN 看着更漂亮（不打临时 B 树），但实测差得离谱——
			// EXISTS 是「按排序索引逐行反查 FTS」，命中少时要扫完整张表：5000 条库上
			// 一个只命中 1 条的词 224ms、零命中 103ms（IN 分别 82µs / 47µs）。
			// 常见词下 IN 也只要 5.4ms（命中 5000 条、一页 201 条），故保留 IN。
			parts = append(parts, "id IN (SELECT rowid FROM items_fts WHERE items_fts MATCH ?)")
			values = append(values, ftsPhrase(needle))
		} else {
			like := "%" + likeEscape(needle) + "%"
			parts = append(parts, `(content LIKE ? ESCAPE '\' OR ifnull(note, '') LIKE ? ESCAPE '\' OR ifnull(ocr_text, '') LIKE ? ESCAPE '\')`)
			values = append(values, like, like, like)
		}
	}
	if len(filter.Kinds) > 0 {
		marks := make([]string, len(filter.Kinds))
		for i, k := range filter.Kinds {
			marks[i] = "?"
			values = append(values, string(k))
		}
		parts = append(parts, "kind IN ("+strings.Join(marks, ",")+")")
	}
	if filter.GroupID != nil {
		parts = append(parts, "group_id = ?")
		values = append(values, *filter.GroupID)
	}
	if filter.NoGroup {
		parts = append(parts, "group_id IS NULL")
	}
	if filter.Favorite != nil {
		parts = append(parts, "favorite = ?")
		values = append(values, boolInt(*filter.Favorite))
	}
	if filter.Pinned != nil {
		parts = append(parts, "pinned = ?")
		values = append(values, boolInt(*filter.Pinned))
	}
	if filter.Sensitive != nil {
		parts = append(parts, "sensitive = ?")
		values = append(values, boolInt(*filter.Sensitive))
	}
	if filter.Since != nil {
		parts = append(parts, "updated_at >= ?")
		values = append(values, *filter.Since)
	}
	if filter.Until != nil {
		parts = append(parts, "updated_at < ?")
		values = append(values, *filter.Until)
	}

	if len(parts) == 0 {
		return "", values
	}
	return " WHERE " + strings.Join(parts, " AND "), values
}

// ftsPhrase 把用户输入包成 FTS5 短语：内部双引号翻倍，其余字符全部失去语法含义。
func ftsPhrase(q string) string {
	return `"` + strings.ReplaceAll(q, `"`, `""`) + `"`
}

// likeEscape 是 LIKE 的通配符转义（配合 ESCAPE '\'）。
func likeEscape(q string) string {
	var b strings.Builder
	b.Grow(len(q))
	for _, c := range q {
		switch c {
		case '\\', '%', '_':
			b.WriteByte('\\')
		}
		b.WriteRune(c)
	}
	return b.String()
}

func max0(v int64) int64 {
	if v < 0 {
		return 0
	}
	return v
}
