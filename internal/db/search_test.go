package db

import (
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"clipnest/internal/model"
)

func seed(t *testing.T, database *sqlDB, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		var item model.NewItem
		switch i % 4 {
		case 0:
			item = model.NewText(fmt.Sprintf("中文条目 第%d号 银河系", i))
		case 1:
			item = model.NewText(fmt.Sprintf("hello world number %d", i))
		case 2:
			item = model.NewFiles([]string{fmt.Sprintf("/tmp/file%d.png", i)}, "f")
		default:
			item = model.NewHTML(fmt.Sprintf("<b>html %d</b>", i))
		}
		if _, err := Upsert(database, item); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestEmptyQueryListsNewestFirst(t *testing.T) {
	database := openTest(t)
	seed(t, database, 10)
	got, err := Query(database, "", Filter{}, DefaultPage)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 10 {
		t.Fatalf("条数 %d", len(got))
	}
	if got[0].UpdatedAt < got[1].UpdatedAt {
		t.Fatal("应按 updated_at 倒序")
	}
}

func TestPinnedAlwaysFirst(t *testing.T) {
	database := openTest(t)
	seed(t, database, 6)
	all, err := Query(database, "", Filter{}, DefaultPage)
	if err != nil {
		t.Fatal(err)
	}
	oldest := all[len(all)-1]
	yes := true
	if err := UpdateMeta(database, oldest.ID, MetaPatch{Pinned: &yes}); err != nil {
		t.Fatal(err)
	}
	got, err := Query(database, "", Filter{}, DefaultPage)
	if err != nil {
		t.Fatal(err)
	}
	if got[0].ID != oldest.ID {
		t.Fatalf("契约 8：置顶要排最前，得 %d", got[0].ID)
	}
	if got[0].UpdatedAt != oldest.UpdatedAt {
		t.Fatal("契约 6：置顶不该刷新 updated_at")
	}
}

func TestSearchLongWordsHitsCJKEnglishAndSubstring(t *testing.T) {
	database := openTest(t)
	seed(t, database, 40)

	zh, _ := Query(database, "银河系", Filter{}, DefaultPage)
	if len(zh) != 10 {
		t.Fatalf("中文命中 %d", len(zh))
	}
	en, _ := Query(database, "hello", Filter{}, DefaultPage)
	if len(en) != 10 {
		t.Fatalf("英文命中 %d", len(en))
	}
	sub, _ := Query(database, "orld num", Filter{}, DefaultPage)
	if len(sub) != 10 {
		t.Fatalf("子串命中 %d", len(sub))
	}
}

func TestSearchShortWordsFallsBackToLike(t *testing.T) {
	database := openTest(t)
	seed(t, database, 12)
	got, err := Query(database, "银河", Filter{}, DefaultPage)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("2 字符应降级 LIKE，得 %d 条", len(got))
	}
	got, err = Query(database, "号", Filter{}, DefaultPage)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("单字应降级 LIKE，得 %d 条", len(got))
	}
	if n, err := CountQuery(database, "银河", Filter{}); err != nil || n != 3 {
		t.Fatalf("count=%d err=%v", n, err)
	}
}

func TestSearchSpecialCharsDoNotError(t *testing.T) {
	database := openTest(t)
	if _, err := Upsert(database, model.NewText("C:\\path\\to \"quoted\" file 100% _done_")); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`"quoted"`, "100%", "_done_", `C:\path`, "-not-", "a AND b"} {
		got, err := Query(database, q, Filter{}, DefaultPage)
		if err != nil {
			t.Fatalf("%q 查询报错：%v", q, err)
		}
		if len(got) > 1 {
			t.Fatalf("%q 命中过多：%d", q, len(got))
		}
	}
	// 字面匹配（转义生效，不是通配）
	for _, q := range []string{"100%", "_done_"} {
		got, _ := Query(database, q, Filter{}, DefaultPage)
		if len(got) != 1 {
			t.Fatalf("%q 应字面命中 1 条，得 %d", q, len(got))
		}
	}
}

func TestFiltersByKindGroupFavoriteAndSensitive(t *testing.T) {
	database := openTest(t)
	seed(t, database, 8)
	got, err := Query(database, "", Filter{Kinds: []model.ItemKind{model.KindFiles}}, DefaultPage)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("文件条目 %d", len(got))
	}
	for _, item := range got {
		if item.Kind != model.KindFiles {
			t.Fatalf("类型过滤失效：%s", item.Kind)
		}
	}

	g, err := database.Exec("INSERT INTO groups(name) VALUES ('工作')")
	if err != nil {
		t.Fatal(err)
	}
	gid, _ := g.LastInsertId()
	target := got[0].ID
	yes := true
	if err := UpdateMeta(database, target, MetaPatch{GroupID: &gid, Favorite: &yes}); err != nil {
		t.Fatal(err)
	}
	hit, err := Query(database, "", Filter{GroupID: &gid, Favorite: &yes}, DefaultPage)
	if err != nil {
		t.Fatal(err)
	}
	if len(hit) != 1 || hit[0].ID != target {
		t.Fatalf("分组+收藏过滤：%+v", hit)
	}

	// 敏感过滤
	sensitive := true
	if _, err := Upsert(database, model.NewText("敏感内容").WithSensitive(true)); err != nil {
		t.Fatal(err)
	}
	no := false
	clean, err := Query(database, "", Filter{Sensitive: &no}, DefaultPage)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range clean {
		if item.Sensitive {
			t.Fatalf("敏感过滤失效：%+v", item)
		}
	}
	only, _ := Query(database, "", Filter{Sensitive: &sensitive}, DefaultPage)
	if len(only) != 1 || !only[0].Sensitive {
		t.Fatalf("只查敏感：%+v", only)
	}
}

func TestPaginationIsStable(t *testing.T) {
	database := openTest(t)
	seed(t, database, 20)
	first, err := Query(database, "", Filter{}, Page{Limit: 10, Offset: 0})
	if err != nil {
		t.Fatal(err)
	}
	second, err := Query(database, "", Filter{}, Page{Limit: 10, Offset: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 10 || len(second) != 10 {
		t.Fatalf("分页条数 %d / %d", len(first), len(second))
	}
	var ids []int64
	for _, item := range append(first, second...) {
		ids = append(ids, item.ID)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for i := 1; i < len(ids); i++ {
		if ids[i] == ids[i-1] {
			t.Fatal("两页重叠")
		}
	}
}

// 1000 条假数据下的查询耗时（只打印，不做硬门槛，避免 CI 抖动）。
func TestThousandRowsTiming(t *testing.T) {
	database := openTest(t)
	seed(t, database, 1000)
	for _, q := range []string{"银河系", "hello", "银河"} {
		start := time.Now()
		got, err := Query(database, q, Filter{}, Page{Limit: 50})
		if err != nil {
			t.Fatal(err)
		}
		if len(got) == 0 {
			t.Fatalf("%q 应有命中", q)
		}
		t.Logf("%q → %d 条，%s", q, len(got), time.Since(start))
	}
	start := time.Now()
	if got, err := Query(database, "", Filter{}, Page{Limit: 50}); err != nil || len(got) == 0 {
		t.Fatalf("空查询：%v", err)
	}
	t.Logf("空查询 %s", time.Since(start))
}

// planOf 返回一条查询的 EXPLAIN QUERY PLAN 明细。
func planOf(t *testing.T, database *sqlDB, sqlText string, values ...any) []string {
	t.Helper()
	rows, err := database.Query("EXPLAIN QUERY PLAN "+sqlText, values...)
	if err != nil {
		t.Fatalf("EXPLAIN 失败：%v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		out = append(out, detail)
	}
	return out
}

// searchSQL 拼出与 Query 一模一样的列表查询（含 limit/offset 占位）。
func searchSQL(q string, filter Filter) (string, []any) {
	where, values := whereClause(q, filter)
	sqlText := "SELECT " + ItemColumns + " FROM " + listFrom(q) + where +
		" ORDER BY pinned DESC, updated_at DESC, id DESC LIMIT ? OFFSET ?"
	values = append(values, 201, 0)
	return sqlText, values
}

// TestListPlanHasNoTempBTree 顺序要直接由 items_order 索引给出，不能落回「先取整表再排一遍」。
//
// 两处都验：①不带搜索词（最常见）——v1 的两列索引在这里就会报
// USE TEMP B-TREE FOR LAST TERM OF ORDER BY，v5 把 id 补进索引后消失；
// ②带 FTS 搜索词——不钉索引时 SQLite 会把命中集整段排序，钉住 items_order 后才是顺序扫。
func TestListPlanHasNoTempBTree(t *testing.T) {
	database := openTest(t)
	seed(t, database, 40)
	for _, q := range []string{"", "银河系"} {
		sqlText, values := searchSQL(q, Filter{})
		for _, detail := range planOf(t, database, sqlText, values...) {
			if strings.Contains(detail, "TEMP B-TREE") {
				t.Fatalf("查询 %q 的计划里还有临时 B 树：%s", q, detail)
			}
		}
	}
}

// BenchmarkSearch 5000 条 7.5KB 文本、常见词、一页 201 条——面板最坏的一档查询。
// 走面板真实路径 QueryPreview（正文读预存前缀，见迁移 v6）：整段读 content 要 27ms，
// 只读 content_head 后 ≈5ms，其中 FTS 命中与排序占大头。
func BenchmarkSearch(b *testing.B) {
	database, err := OpenMemory()
	if err != nil {
		b.Fatal(err)
	}
	defer database.Close()
	body := strings.Repeat("这是用来撑大正文的一段中文，模拟复制下来的长文本。", 100) // ≈2.5K 字
	for i := 0; i < 5000; i++ {
		if _, err := Upsert(database, model.NewText(fmt.Sprintf("%s 第%d号 银河系", body, i))); err != nil {
			b.Fatal(err)
		}
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		got, err := QueryPreview(database, "银河系", Filter{}, Page{Limit: 201})
		if err != nil {
			b.Fatal(err)
		}
		if len(got) != 201 {
			b.Fatalf("取回 %d 条", len(got))
		}
	}
}

// TestTimeFilterPlanHasNoTempBTree 时间筛选 + 关键词 + 类型筛选叠加时，顺序仍由 items_order 给出。
func TestTimeFilterPlanHasNoTempBTree(t *testing.T) {
	database := openTest(t)
	seed(t, database, 40)
	since := "2026-01-01T00:00:00.000Z"
	until := "2027-01-01T00:00:00.000Z"
	// 这里用 &false 是为了让 SQL 真的多一条 `sensitive = 0`：app 平时是 nil（不过滤），
	// 只有用户点了「敏感」筛选才带条件，测试要覆盖带条件的那条计划
	no := false
	filter := Filter{Since: &since, Until: &until, Kinds: []model.ItemKind{model.KindText}, Sensitive: &no}
	sqlText, values := searchSQL("银河系", filter)
	for _, detail := range planOf(t, database, sqlText, values...) {
		if strings.Contains(detail, "TEMP B-TREE") {
			t.Fatalf("组合筛选的查询计划里还有临时 B 树：%s", detail)
		}
	}
}

// BenchmarkFilteredSearch 组合筛选（时间 + 类型 + 关键词）：方案卡验收「5000 条下 ≤ 15ms」。
func BenchmarkFilteredSearch(b *testing.B) {
	database, err := OpenMemory()
	if err != nil {
		b.Fatal(err)
	}
	defer database.Close()
	body := strings.Repeat("这是用来撑大正文的一段中文，模拟复制下来的长文本。", 100)
	for i := 0; i < 5000; i++ {
		if _, err := Upsert(database, model.NewText(fmt.Sprintf("%s 第%d号 银河系", body, i))); err != nil {
			b.Fatal(err)
		}
	}
	since := "2020-01-01T00:00:00.000Z"
	until := "2030-01-01T00:00:00.000Z"
	filter := Filter{Since: &since, Until: &until, Kinds: []model.ItemKind{model.KindText}}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		got, err := QueryPreview(database, "银河系", filter, Page{Limit: 201})
		if err != nil {
			b.Fatal(err)
		}
		if len(got) != 201 {
			b.Fatalf("取回 %d 条", len(got))
		}
	}
}
