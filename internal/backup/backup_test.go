package backup

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"clipnest/internal/db"
	"clipnest/internal/model"
)

// testImageHash 是合法的图片哈希（导入/合并入口会校验 content）。
const testImageHash = "a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8f90"

func openDB(t *testing.T) *sql.DB {
	t.Helper()
	database, err := db.OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	return database
}

func TestContainerStartsWithMagic(t *testing.T) {
	blob, err := Seal([]byte("hello"), "pw")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(blob, Magic) {
		t.Fatalf("容器头：%q", blob[:5])
	}
	if len(blob) <= len(Magic)+SaltLen+NonceLen {
		t.Fatalf("容器太短：%d", len(blob))
	}
}

func TestSealOpenRoundTripAndWrongPassphrase(t *testing.T) {
	plain := []byte(`{"a":1}`)
	blob, err := Seal(plain, "correct horse")
	if err != nil {
		t.Fatal(err)
	}
	got, err := Open(blob, "correct horse")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, plain) {
		t.Fatalf("往返失败：%q", got)
	}
	if _, err := Open(blob, "wrong"); !errors.Is(err, ErrCrypto) {
		t.Fatalf("错口令应返回 ErrCrypto：%v", err)
	}
}

func TestTamperedHeaderIsRejected(t *testing.T) {
	blob, err := Seal([]byte("x"), "pw")
	if err != nil {
		t.Fatal(err)
	}
	bad := append([]byte(nil), blob...)
	bad[0] = 'X'
	if _, err := Open(bad, "pw"); !errors.Is(err, ErrFormat) {
		t.Fatalf("改 magic 应报格式错误：%v", err)
	}
	// 改密文：AEAD 认证失败
	bad = append([]byte(nil), blob...)
	bad[len(bad)-1] ^= 0xFF
	if _, err := Open(bad, "pw"); !errors.Is(err, ErrCrypto) {
		t.Fatalf("改密文应报 ErrCrypto：%v", err)
	}
}

func TestExportImportRoundTripsItemsAndGroups(t *testing.T) {
	src := openDB(t)
	group, err := src.Exec("INSERT INTO groups(name, sort) VALUES ('工作', 3)")
	if err != nil {
		t.Fatal(err)
	}
	gid, err := group.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	res, err := db.Upsert(src, model.NewText("要备份的文本"))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateMeta(src, res.ID, db.MetaPatch{GroupID: &gid}); err != nil {
		t.Fatal(err)
	}
	// 图片 content 必须是真哈希（与 app 落盘一致）：导入闸门会拒非哈希的图片条目
	if _, err := db.Upsert(src, model.NewImage(testImageHash+".png", 80, 60)); err != nil {
		t.Fatal(err)
	}

	blob, err := ExportBytes(src, "pw")
	if err != nil {
		t.Fatal(err)
	}

	dst := openDB(t)
	report, err := ImportBytes(dst, blob, "pw")
	if err != nil {
		t.Fatal(err)
	}
	if report.Inserted != 2 || report.Skipped != 0 || report.GroupsInserted != 1 {
		t.Fatalf("导入报告：%+v", report)
	}
	if n, err := db.Count(dst); err != nil {
		t.Fatal(err)
	} else if n != 2 {
		t.Fatalf("导入后条数：%d", n)
	}
	// 列表用的正文前缀与字数要在导入路径上也补上（否则面板里正文空、字数 0）
	lite, err := db.QueryPreview(dst, "", db.Filter{}, db.Page{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range lite {
		if p.Item.Content == "" || p.ContentLen == 0 {
			t.Fatalf("导入后的条目没算正文前缀/字数：%+v", p)
		}
	}

	// 再导入一次：全部跳过（幂等）
	again, err := ImportBytes(dst, blob, "pw")
	if err != nil {
		t.Fatal(err)
	}
	if again.Inserted != 0 || again.Skipped != 2 {
		t.Fatalf("重复导入：%+v", again)
	}
}

func TestImportKeepsLocalStateForExistingHash(t *testing.T) {
	src := openDB(t)
	res, err := db.Upsert(src, model.NewText("同一个内容"))
	if err != nil {
		t.Fatal(err)
	}
	yes := true
	if err := db.UpdateMeta(src, res.ID, db.MetaPatch{Pinned: &yes}); err != nil {
		t.Fatal(err)
	}
	blob, err := ExportBytes(src, "pw")
	if err != nil {
		t.Fatal(err)
	}

	dst := openDB(t)
	local, err := db.Upsert(dst, model.NewText("同一个内容"))
	if err != nil {
		t.Fatal(err)
	}
	report, err := ImportBytes(dst, blob, "pw")
	if err != nil {
		t.Fatal(err)
	}
	if report.Skipped != 1 {
		t.Fatalf("应跳过已有条目：%+v", report)
	}
	item, _, err := db.Get(dst, local.ID)
	if err != nil {
		t.Fatal(err)
	}
	if item.Pinned {
		t.Fatal("导入不该覆盖本地元数据")
	}
}

// TestImportSkipsDirtyEntries 备份与同步走同一套入口闸门：kind 不认识、content_hash 与
// ContentHash(kind,content) 不一致、图片 content 不是合法哈希的条目逐条跳过并计数，
// 不能让整份导入回滚（schema 的 CHECK 会拒脏 kind）。
func TestImportSkipsDirtyEntries(t *testing.T) {
	dst := openDB(t)
	payload := Payload{
		Format:    FormatVersion,
		App:       "clipnest",
		CreatedAt: now(),
		Items: []Item{
			{ContentHash: model.ContentHash(model.KindText, "正常一条"), Kind: "text", Content: "正常一条"},
			{ContentHash: model.ContentHash(model.KindImage, "../../x.png"), Kind: "Image",
				Content: "../../x.png"}, // 大小写变体被 ParseKind 直接拒
			{ContentHash: model.ContentHash(model.KindImage, "shot.png"), Kind: "image",
				Content: "shot.png"}, // 哈希闸门已过，图片 content 不是哈希
			{ContentHash: "feedface00", Kind: "bogus", Content: "kind 不在枚举里"},
			{ContentHash: "ffffffff00", Kind: "text", Content: "哈希与内容不一致"}, // 契约 1
		},
	}
	plain, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	blob, err := Seal(plain, "pw")
	if err != nil {
		t.Fatal(err)
	}
	report, err := ImportBytes(dst, blob, "pw")
	if err != nil {
		t.Fatalf("脏条目不该让整份导入失败：%v", err)
	}
	if report.Inserted != 1 || report.Skipped != 0 || report.Rejected != 4 {
		t.Fatalf("应当只进正常那条、其余 4 条拒收：%+v", report)
	}
	if n, err := db.Count(dst); err != nil {
		t.Fatal(err)
	} else if n != 1 {
		t.Fatalf("库里条目数 %d", n)
	}
}

func TestDefaultNameHasTimestampAndSuffix(t *testing.T) {
	before := time.Now().Add(-2 * time.Second)
	name := DefaultName()
	after := time.Now().Add(2 * time.Second)
	m := regexp.MustCompile(`^clipnest-(\d{8}-\d{6})\.cnbak$`).FindStringSubmatch(name)
	if m == nil {
		t.Fatalf("文件名格式：%s", name)
	}
	// DefaultName 用本地时区格式化（time.Now().Format），所以按 Local 解析再比
	ts, err := time.ParseInLocation("20060102-150405", m[1], time.Local)
	if err != nil {
		t.Fatalf("时间戳段不可解析（%s）：%v", m[1], err)
	}
	// 2026-12-31：不只校验格式——时间戳得是「这一刻」生成的（固定日期/零值仍能过旧断言）
	if ts.Before(before) || ts.After(after) {
		t.Fatalf("时间戳 %s 不在当前时间附近（%s ~ %s）", ts, before, after)
	}
}

// TestBackupRoundtripWithSnippets 含片段的包往返一致；老包（没有 snippets 段）导入不报错。
func TestBackupRoundtripWithSnippets(t *testing.T) {
	src := openDB(t)
	if _, err := db.Upsert(src, model.NewText("一条历史")); err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateSnippet(src, "会议模板", "今天 {date} 的会改到 {time}"); err != nil {
		t.Fatal(err)
	}

	blob, err := ExportBytes(src, "pw")
	if err != nil {
		t.Fatal(err)
	}

	dst := openDB(t)
	report, err := ImportBytes(dst, blob, "pw")
	if err != nil {
		t.Fatalf("导入失败：%v", err)
	}
	if report.SnippetsAdded != 1 {
		t.Fatalf("片段没导进去：%+v", report)
	}
	list, err := db.ListSnippets(dst, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Name != "会议模板" || list[0].Body != "今天 {date} 的会改到 {time}" {
		t.Fatalf("片段往返不一致：%+v", list)
	}
	// 模板原文要原样存着（替换只发生在粘贴路径）
	if list[0].Body == "今天 2026-12-07 的会改到 09:00" {
		t.Fatal("库里不该存替换后的文本")
	}

	// 老包：没有 snippets 段 → 按空处理，不报错
	var legacy Payload
	if err := json.Unmarshal([]byte(`{"format":1,"app":"clipnest","created_at":"2026-01-01T00:00:00.000Z","items":[],"groups":[]}`), &legacy); err != nil {
		t.Fatal(err)
	}
	plain, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := Seal(plain, "pw")
	if err != nil {
		t.Fatal(err)
	}
	dst2 := openDB(t)
	if _, err := ImportBytes(dst2, sealed, "pw"); err != nil {
		t.Fatalf("老包导入应当成功：%v", err)
	}
	if n, err := db.CountSnippets(dst2); err != nil {
		t.Fatal(err)
	} else if n != 0 {
		t.Fatalf("老包不该带出片段：%d", n)
	}
}

// TestExportExcludesOCRText 备份里不能有识别文字：它是本机派生数据，
// 而且可能是从敏感应用截图里认出来的明文（口令/验证码），不该跟着 .cnbak 走。
func TestExportExcludesOCRText(t *testing.T) {
	src := openDB(t)
	res, err := db.Upsert(src, model.NewImage("abc.png", 800, 600))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetOCRText(src, res.ID, "这段识别文字不该进备份"); err != nil {
		t.Fatal(err)
	}
	blob, err := ExportBytes(src, "pw")
	if err != nil {
		t.Fatal(err)
	}
	plain, err := Open(blob, "pw")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(plain), "这段识别文字不该进备份") {
		t.Fatal("识别文字被写进备份了")
	}
}
