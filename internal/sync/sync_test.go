package sync

import (
	"bytes"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"clipnest/internal/backup"
	"clipnest/internal/db"
	"clipnest/internal/model"
	"clipnest/internal/paths"
)

// testImageHash 是合法的图片哈希：合并在入口会校验 content，随便写个 "abc.png" 会被拒。
const testImageHash = "a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8f90"

// sqlDB 是 *sql.DB 的别名。
type sqlDB = sql.DB

func openDB(t *testing.T) *sqlDB {
	t.Helper()
	database, err := db.OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	return database
}

func tempPaths(t *testing.T, tag string) paths.Paths {
	t.Helper()
	p := paths.FromRoot(filepath.Join(t.TempDir(), tag))
	if err := p.Ensure(); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestDefaultsAreOffAndEncrypted(t *testing.T) {
	c := DefaultConfig()
	if c.Enabled {
		t.Fatal("默认应关闭")
	}
	if !c.Encryption.Enabled {
		t.Fatal("默认应加密")
	}
	if c.Backend.Kind != BackendOff {
		t.Fatalf("默认后端：%s", c.Backend.Kind)
	}
	if c.IntervalSecs != 1800 {
		t.Fatalf("默认间隔：%d", c.IntervalSecs)
	}
}

func TestNormalizeTrimsAndSanitizes(t *testing.T) {
	c := DefaultConfig()
	c.DeviceName = " 我的 Mac / 二  "
	c.Backend = Backend{Kind: BackendWebDav, URL: " https://nas.local/dav/ ", RemoteDir: "clipnest"}
	c = c.Normalize()
	if c.Backend.URL != "https://nas.local/dav" {
		t.Fatalf("URL 没规范化：%q", c.Backend.URL)
	}
	if c.Backend.RemoteDir != "/clipnest" {
		t.Fatalf("远端目录：%q", c.Backend.RemoteDir)
	}
	for _, r := range c.DeviceName {
		if r == ' ' || r == '/' {
			t.Fatalf("设备名残留不安全字符：%q", c.DeviceName)
		}
	}
	if c.Version != ConfigVersion {
		t.Fatalf("版本：%d", c.Version)
	}
}

func TestReadyReportsWhatIsMissing(t *testing.T) {
	c := DefaultConfig()
	if err := c.Ready(); err == nil {
		t.Fatal("未启用应报错")
	}
	c.Enabled = true
	if err := c.Ready(); err == nil {
		t.Fatal("没选后端应报错")
	}
	c.Backend = Backend{Kind: BackendWebDav}
	if err := c.Ready(); err == nil {
		t.Fatal("缺地址应报错")
	}
	c.Backend.URL = "https://nas.local"
	if err := c.Ready(); err == nil {
		t.Fatal("缺用户名应报错")
	}
	c.Backend.Username = "u"
	if err := c.Ready(); err != nil {
		t.Fatalf("填全了应通过：%v", err)
	}
}

// noopThumb 之后的两台设备交互：A 的记录经远端被 B 拉到。
func TestTwoDevicesExchangeItems(t *testing.T) {
	remote := filepath.Join(t.TempDir(), "remote")
	a, b := openDB(t), openDB(t)
	pa, pb := tempPaths(t, "a"), tempPaths(t, "b")

	res, err := db.Upsert(a, model.NewText("来自 A 的一条"))
	if err != nil {
		t.Fatal(err)
	}
	yes := true
	if err := db.UpdateMeta(a, res.ID, db.MetaPatch{Pinned: &yes}); err != nil {
		t.Fatal(err)
	}

	tA := NewLocalTransport(remote)
	if err := tA.Put("A.json", mustSeal(t, a)); err != nil {
		t.Fatal(err)
	}

	report, err := syncRound(b, tA, "B", pb, backup.Plain, backup.Plain)
	if err != nil {
		t.Fatal(err)
	}
	if report.Pulled != 1 || report.Applied.Inserted != 1 {
		t.Fatalf("拉取报告：%+v", report)
	}
	items, err := db.Query(b, "", db.Filter{}, db.DefaultPage)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Content != "来自 A 的一条" || !items[0].Pinned {
		t.Fatalf("B 上的条目：%+v", items)
	}
	// 对端插入也要算好列表用的正文前缀与字数（v6），否则 B 上面板正文空、字数 0
	lite, err := db.QueryPreview(b, "", db.Filter{}, db.Page{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(lite) != 1 || lite[0].Item.Content != "来自 A 的一条" || lite[0].ContentLen == 0 {
		t.Fatalf("B 上的预览行：%+v", lite)
	}
	_ = pa
}

// 幂等：同一份包重复合并，结果不变。
func TestMergeIsIdempotent(t *testing.T) {
	dbB := openDB(t)
	item := SyncItem{
		ContentHash: model.ContentHash(model.KindText, "重复合并"),
		Kind:        string(model.KindText),
		Content:     "重复合并",
		UseCount:    2,
		CreatedAt:   "2026-01-01T00:00:00.000Z",
		UpdatedAt:   "2026-01-01T00:00:00.000Z",
	}
	changes := []Change{{Op: "upsert", Item: &item}}

	first, err := ApplyChanges(dbB, changes)
	if err != nil {
		t.Fatal(err)
	}
	if first.Inserted != 1 {
		t.Fatalf("首次：%+v", first)
	}
	second, err := ApplyChanges(dbB, changes)
	if err != nil {
		t.Fatal(err)
	}
	if second.Inserted != 0 || second.Skipped != 1 {
		t.Fatalf("重复合并应全部跳过：%+v", second)
	}
	if n, err := db.Count(dbB); err != nil {
		t.Fatal(err)
	} else if n != 1 {
		t.Fatalf("条数：%d", n)
	}
}

// use_count 取两边最大值：多次拉取不会膨胀。
func TestUseCountTakesMaximum(t *testing.T) {
	dbB := openDB(t)
	local, err := db.Upsert(dbB, model.NewText("使用次数"))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Touch(dbB, local.ID); err != nil { // 本地 2 次
		t.Fatal(err)
	}

	remote := SyncItem{
		ContentHash: model.ContentHash(model.KindText, "使用次数"),
		Kind:        string(model.KindText),
		Content:     "使用次数",
		UseCount:    5,
		CreatedAt:   "2026-01-01T00:00:00.000Z",
		UpdatedAt:   "2026-01-01T00:00:00.000Z",
	}
	report, err := ApplyChanges(dbB, []Change{{Op: "upsert", Item: &remote}})
	if err != nil {
		t.Fatal(err)
	}
	if report.Updated != 1 {
		t.Fatalf("应更新 use_count：%+v", report)
	}
	item, _, err := db.Get(dbB, local.ID)
	if err != nil {
		t.Fatal(err)
	}
	if item.UseCount != 5 {
		t.Fatalf("use_count 应为 5，得 %d", item.UseCount)
	}

	// 再来一次不会长到 10
	if _, err := ApplyChanges(dbB, []Change{{Op: "upsert", Item: &remote}}); err != nil {
		t.Fatal(err)
	}
	item, _, err = db.Get(dbB, local.ID)
	if err != nil {
		t.Fatal(err)
	}
	if item.UseCount != 5 {
		t.Fatalf("重复合并后 use_count 应仍是 5，得 %d", item.UseCount)
	}
}

// 墓碑传播：B 上删了，A 拉到后也删；且不会被旧数据复活。
func TestTombstoneDeletesAndBlocksResurrection(t *testing.T) {
	dbA := openDB(t)
	res, err := db.Upsert(dbA, model.NewText("将被删除"))
	if err != nil {
		t.Fatal(err)
	}
	item, _, err := db.Get(dbA, res.ID)
	if err != nil {
		t.Fatal(err)
	}
	hash := item.ContentHash
	updatedAt := item.UpdatedAt

	// 别人的墓碑比本地条目新 → 删除
	report, err := ApplyChanges(dbA, []Change{{Op: "delete", ContentHash: hash, DeletedAt: "2999-01-01T00:00:00.000Z"}})
	if err != nil {
		t.Fatal(err)
	}
	if report.Deleted != 1 {
		t.Fatalf("应删掉：%+v", report)
	}
	if _, ok, err := db.Get(dbA, res.ID); err != nil {
		t.Fatal(err)
	} else if ok {
		t.Fatal("条目还在")
	}

	// 旧数据回来：被墓碑挡住
	stale := SyncItem{
		ContentHash: hash,
		Kind:        string(model.KindText),
		Content:     "将被删除",
		CreatedAt:   updatedAt,
		UpdatedAt:   updatedAt,
	}
	again, err := ApplyChanges(dbA, []Change{{Op: "upsert", Item: &stale}})
	if err != nil {
		t.Fatal(err)
	}
	if again.Inserted != 0 {
		t.Fatalf("墓碑应挡住复活：%+v", again)
	}
	if n, err := db.Count(dbA); err != nil {
		t.Fatal(err)
	} else if n != 0 {
		t.Fatalf("条数：%d", n)
	}
}

// 分组按名字对齐，不照搬 id。
func TestGroupsAlignByName(t *testing.T) {
	dbB := openDB(t)
	if _, err := dbB.Exec("INSERT INTO groups(name) VALUES ('工作')"); err != nil {
		t.Fatal(err)
	}
	name := "工作"
	item := SyncItem{
		ContentHash: model.ContentHash(model.KindText, "分组条目"),
		Kind:        string(model.KindText),
		Content:     "分组条目",
		Group:       &name,
		CreatedAt:   "2026-01-01T00:00:00.000Z",
		UpdatedAt:   "2026-01-01T00:00:00.000Z",
	}
	if _, err := ApplyChanges(dbB, []Change{{Op: "upsert", Item: &item}}); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := dbB.QueryRow("SELECT count(*) FROM groups").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("分组应复用同名的那个，实际 %d 个", count)
	}
}

func TestEncryptedRoundTripThroughTransport(t *testing.T) {
	remote := filepath.Join(t.TempDir(), "remote")
	seal, open := backup.Sealer("口令123")

	pkg := Package{Version: FormatVersion, DeviceID: "A", ExportedAt: model.Now(), Changes: []Change{
		{Op: "delete", ContentHash: "abc", DeletedAt: "2026-01-01T00:00:00.000Z"},
	}}
	plain, err := MarshalPackage(pkg)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := seal(plain)
	if err != nil {
		t.Fatal(err)
	}

	tr := NewLocalTransport(remote)
	if err := tr.Put("A.json", sealed); err != nil {
		t.Fatal(err)
	}
	names, err := tr.List()
	if err != nil || len(names) != 1 || names[0] != "A.json" {
		t.Fatalf("列表：%v %v", names, err)
	}
	got, err := tr.Get("A.json")
	if err != nil {
		t.Fatal(err)
	}
	round, err := open(got)
	if err != nil {
		t.Fatal(err)
	}
	back, err := UnmarshalPackage(round)
	if err != nil {
		t.Fatal(err)
	}
	if len(back.Changes) != 1 || back.Changes[0].ContentHash != "abc" {
		t.Fatalf("载荷：%+v", back)
	}
}

func TestBlobPathShards(t *testing.T) {
	if got := BlobPath("abc123"); got != "blobs/ab/abc123.png" {
		t.Fatalf("blob 路径：%s", got)
	}
	// 不合法的 hash 一律返回空串（调用方跳过）：拼路径前就挡掉，别等落盘才发现
	for _, bad := range []string{"a", "../../etc/passwd", "", "ABCDEF", "zzzzzz"} {
		if got := BlobPath(bad); got != "" {
			t.Fatalf("不合法 hash %q 不该有 blob 路径：%s", bad, got)
		}
	}
}

// mustSeal 把 A 的增量包封好（不加密，测试只关心合并）。
func mustSeal(t *testing.T, database *sqlDB) []byte {
	t.Helper()
	changes, err := ExportChanges(database, nil)
	if err != nil {
		t.Fatal(err)
	}
	pkg := Package{Version: FormatVersion, DeviceID: "A", ExportedAt: model.Now(), Changes: changes}
	data, err := MarshalPackage(pkg)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// TestRemoteNameDecodesHref PROPFIND 的 href 是 URL 编码的：带空格/中文的包名要能认出来。
func TestRemoteNameDecodesHref(t *testing.T) {
	cases := []struct{ href, want string }{
		{"/clipnest/", ""},
		{"/clipnest/A.json", "A.json"},
		{"/clipnest/my%20mac.json", "my mac.json"},
		{"/clipnest/%E5%8F%B0%E5%BC%8F%E6%9C%BA.json", "台式机.json"},
		{"https://nas.local/dav/clipnest/a%20b.json", "a b.json"},
	}
	for _, tc := range cases {
		if got := remoteName(tc.href); got != tc.want {
			t.Fatalf("remoteName(%q) = %q，期望 %q", tc.href, got, tc.want)
		}
	}
}

// TestReadLimitedRejectsOversize 超过上限的远端响应要报错，而不是把内存吃光。
func TestReadLimitedRejectsOversize(t *testing.T) {
	big := bytes.Repeat([]byte("x"), maxRemoteBytes+10)
	if _, err := readLimited(bytes.NewReader(big)); err == nil {
		t.Fatal("超过上限应当报错")
	}
	ok := bytes.Repeat([]byte("x"), 1024)
	if data, err := readLimited(bytes.NewReader(ok)); err != nil || len(data) != 1024 {
		t.Fatalf("正常大小应当读出来：%v len=%d", err, len(data))
	}
}

// TestSnippetSyncPropagates 片段新增/改名/删除都靠独立的那一段增量传播，且 meta_at 新者胜。
func TestSnippetSyncPropagates(t *testing.T) {
	a, b := openDB(t), openDB(t)

	id, err := db.CreateSnippet(a, "会议模板", "今天 {date} 开会")
	if err != nil {
		t.Fatal(err)
	}

	// A -> B：新增
	changes, err := ExportSnippets(a, nil)
	if err != nil {
		t.Fatal(err)
	}
	report, err := ApplySnippets(b, changes)
	if err != nil {
		t.Fatal(err)
	}
	if report.SnippetsInserted != 1 {
		t.Fatalf("B 上没插入：%+v", report)
	}
	list, err := db.ListSnippets(b, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Name != "会议模板" {
		t.Fatalf("B 上的片段：%+v", list)
	}

	// 改名后再增量：只发变化的那一条，B 上应当更新成新名字
	time.Sleep(2 * time.Millisecond) // 时间戳只到毫秒，别让 meta_at 打平
	if err := db.UpdateSnippet(a, id, "会议模板 v2", "改到 {time}"); err != nil {
		t.Fatal(err)
	}
	since := list[0].MetaAt
	changes, err = ExportSnippets(a, &since)
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 1 {
		t.Fatalf("增量应当只有 1 条，实际 %d", len(changes))
	}
	if report, err = ApplySnippets(b, changes); err != nil {
		t.Fatal(err)
	}
	if report.SnippetsUpdated != 1 {
		t.Fatalf("B 上没更新：%+v", report)
	}
	list, err = db.ListSnippets(b, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Name != "会议模板 v2" {
		t.Fatalf("改名没传过去：%+v", list)
	}

	// 删除传播：B 上也看不到，但留墓碑
	time.Sleep(2 * time.Millisecond)
	if err := db.DeleteSnippet(a, id); err != nil {
		t.Fatal(err)
	}
	changes, err = ExportSnippets(a, nil)
	if err != nil {
		t.Fatal(err)
	}
	if report, err = ApplySnippets(b, changes); err != nil {
		t.Fatal(err)
	}
	if report.SnippetsDeleted != 1 {
		t.Fatalf("删除没传播：%+v", report)
	}
	if list, err := db.ListSnippets(b, ""); err != nil {
		t.Fatal(err)
	} else if len(list) != 0 {
		t.Fatalf("B 上还看得到已删片段：%+v", list)
	}
	// 再用旧数据回灌一次：不能复活
	if _, err := ApplySnippets(b, changes[:1]); err != nil {
		t.Fatal(err)
	}
	if list, err := db.ListSnippets(b, ""); err != nil {
		t.Fatal(err)
	} else if len(list) != 0 {
		t.Fatalf("已删的片段被旧数据复活了：%+v", list)
	}
}

// TestOCRTextNotInSyncPackage 识别文字是本机派生数据：同步包 JSON 里不能出现它。
func TestOCRTextNotInSyncPackage(t *testing.T) {
	database := openDB(t)
	res, err := db.Upsert(database, model.NewImage(testImageHash+".png", 800, 600))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetOCRText(database, res.ID, "这段识别文字只留在本机"); err != nil {
		t.Fatal(err)
	}
	changes, err := ExportChanges(database, nil)
	if err != nil {
		t.Fatal(err)
	}
	pkg := Package{Version: FormatVersion, DeviceID: "A", ExportedAt: model.Now(), Changes: changes}
	plain, err := MarshalPackage(pkg)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(plain), "只留在本机") {
		t.Fatalf("识别文字混进了同步包：%s", plain)
	}
}

// TestOCRTextStaysLocalAcrossDevices 双机走一轮真实同步（LocalTransport）：条目过去了，
// 识别文字留在本机（对端 ocr_text 为空），对端自己识别后才会有。
func TestOCRTextStaysLocalAcrossDevices(t *testing.T) {
	remote := filepath.Join(t.TempDir(), "remote")
	a, b := openDB(t), openDB(t)

	res, err := db.Upsert(a, model.NewImage(testImageHash+".png", 800, 600))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetOCRText(a, res.ID, "这张截图里的字只留本机"); err != nil {
		t.Fatal(err)
	}

	tA := NewLocalTransport(remote)
	if err := tA.Put("A.json", mustSeal(t, a)); err != nil {
		t.Fatal(err)
	}
	if _, err := syncRound(b, tA, "B", tempPaths(t, "b"), backup.Plain, backup.Plain); err != nil {
		t.Fatal(err)
	}

	items, err := db.Query(b, "", db.Filter{}, db.DefaultPage)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 {
		t.Fatalf("B 上条目数 %d", len(items))
	}
	if got := db.OCRText(b, items[0].ID); got != "" {
		t.Fatalf("识别文字跟着同步过去了：%q", got)
	}
	// 对端自己识别之后才有，而且只影响本机
	if err := db.SetOCRText(b, items[0].ID, "B 自己认出来的"); err != nil {
		t.Fatal(err)
	}

	// 真正有风险的是**反向合并**：B 的那条比 A 新时，mergeItem 会 UPDATE 整行，
	// 要看它不会把 A 本地的 ocr_text 冲成空。先把 B 顶到更晚，再把 B 的包回灌给 A。
	time.Sleep(2 * time.Millisecond)
	if err := db.Touch(b, items[0].ID); err != nil {
		t.Fatal(err)
	}
	changes, err := ExportChanges(b, nil)
	if err != nil {
		t.Fatal(err)
	}
	report, err := ApplyChanges(a, changes)
	if err != nil {
		t.Fatal(err)
	}
	// 报告要看：这次合并必须真的 UPDATE 了 A 那一行，否则下面「没被冲掉」是因为根本没合并（空断言）
	if report.Updated != 1 {
		t.Fatalf("反向合并应当更新 1 条（才算真跑到 UPDATE 分支）：%+v", report)
	}
	if got := db.OCRText(a, res.ID); got != "这张截图里的字只留本机" {
		t.Fatalf("反向合并把 A 的识别文字冲掉了：%q", got)
	}
	if got := db.OCRText(b, items[0].ID); got != "B 自己认出来的" {
		t.Fatalf("B 的识别文字被 A 的包改动了：%q", got)
	}
}

// TestPathTraversalIsBlocked 外来数据（同步/备份）里的 `../` 不能把路径带出同步目录或数据根目录。
func TestPathTraversalIsBlocked(t *testing.T) {
	// 1) 本地传输：任何跳出同步根目录的名字都拒绝
	root := filepath.Join(t.TempDir(), "remote")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	tr := NewLocalTransport(root)
	for _, name := range []string{"../evil.json", "a/../../evil.json", "/etc/passwd", "x\\..\\y.json"} {
		if err := tr.Put(name, []byte("x")); err == nil {
			t.Fatalf("Put(%q) 应当被拒", name)
		}
		if _, err := tr.Get(name); err == nil {
			t.Fatalf("Get(%q) 应当被拒", name)
		}
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(root), "evil.json")); err == nil {
		t.Fatal("文件被写到同步根目录外面去了")
	}
	// 正常包名仍然可用
	if err := tr.Put("A.json", []byte("{}")); err != nil {
		t.Fatalf("正常名字不该被拒：%v", err)
	}

	// WebDAV 的 Remove 同样要在拼 URL 之前挡掉坏名字（client 为 nil：走到网络就说明校验没生效）
	dav := &WebDavTransport{base: "http://127.0.0.1:1/dav"}
	for _, name := range []string{"../evil.json", "/etc/passwd", "x\\..\\y.json"} {
		if err := dav.Remove(name); err == nil || !strings.Contains(err.Error(), "非法") {
			t.Fatalf("WebDAV Remove(%q) 应当被 checkName 拒：%v", name, err)
		}
	}

	// 2) 合并入口：图片条目的 content 不是合法哈希就整条跳过
	dbB := openDB(t)
	evil := SyncItem{
		ContentHash: model.ContentHash(model.KindImage, "../../etc/passwd.png"),
		Kind:        string(model.KindImage),
		Content:     "../../etc/passwd.png",
		UseCount:    1,
		CreatedAt:   model.Now(),
		UpdatedAt:   model.Now(),
	}
	report, err := ApplyChanges(dbB, []Change{{Op: "upsert", Item: &evil}})
	if err != nil {
		t.Fatal(err)
	}
	if report.Inserted != 0 || report.Rejected != 1 {
		t.Fatalf("恶意条目应当被拒（Rejected=1）：%+v", report)
	}
	if n, err := db.Count(dbB); err != nil {
		t.Fatal(err)
	} else if n != 0 {
		t.Fatalf("恶意条目进库了：%d", n)
	}

	// 3) kind 由对端控制：大小写/空白变体不能绕过枚举白名单，也不能以脏值落库
	// （用合法图片哈希作 content，确保拒收来自 ParseKind 而不是后面的图片校验）
	const validImg = "abcdef012345.png"
	for _, kind := range []string{"Image", "image ", "IMAGE\n", "bogus"} {
		item := SyncItem{
			ContentHash: model.ContentHash(model.KindImage, validImg),
			Kind:        kind,
			Content:     validImg,
			UseCount:    1,
			CreatedAt:   model.Now(),
			UpdatedAt:   model.Now(),
		}
		rep, err := ApplyChanges(dbB, []Change{{Op: "upsert", Item: &item}})
		if err != nil {
			t.Fatal(err)
		}
		if rep.Rejected != 1 || rep.Inserted != 0 {
			t.Fatalf("kind=%q 应当被枚举白名单拒掉：%+v", kind, rep)
		}
	}
	if n, err := db.Count(dbB); err != nil {
		t.Fatal(err)
	} else if n != 0 {
		t.Fatalf("脏 kind 的条目进库了：%d", n)
	}
}

// TestMergeRejectsContentHashMismatch 批 3（2026-12-25）：契约 1 —— content_hash 必须等于
// ContentHash(kind, content)；对端发任意哈希值不能直接落库（否则重复条目、墓碑删不掉）。
func TestMergeRejectsContentHashMismatch(t *testing.T) {
	dbB := openDB(t)
	bad := SyncItem{
		ContentHash: "not-the-real-hash-0001",
		Kind:        string(model.KindText),
		Content:     "hello",
		UseCount:    1,
		CreatedAt:   model.Now(),
		UpdatedAt:   model.Now(),
	}
	rep, err := ApplyChanges(dbB, []Change{{Op: "upsert", Item: &bad}})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Inserted != 0 || rep.Rejected != 1 {
		t.Fatalf("哈希不一致的条目应当被拒：%+v", rep)
	}
	if n, err := db.Count(dbB); err != nil {
		t.Fatal(err)
	} else if n != 0 {
		t.Fatalf("哈希不一致的条目进库了：%d", n)
	}
	good := bad
	good.ContentHash = model.ContentHash(model.KindText, "hello")
	rep2, err := ApplyChanges(dbB, []Change{{Op: "upsert", Item: &good}})
	if err != nil || rep2.Inserted != 1 || rep2.Rejected != 0 {
		t.Fatalf("正常哈希不该被拒：%+v %v", rep2, err)
	}
}

// TestRedactURLHidesCredentials 打日志/上界面的地址不能带口令：
// WebDAV 允许 https://user:pass@nas/dav，原样进 clipnest.log 等于口令明文落盘。
func TestRedactURLHidesCredentials(t *testing.T) {
	got := redactURL("https://user:s3cret@nas.local:5005/dav")
	if strings.Contains(got, "s3cret") || strings.Contains(got, "user") {
		t.Fatalf("地址里的 userinfo 没剥干净：%q", got)
	}
	if !strings.HasPrefix(got, "https://nas.local:5005/dav") {
		t.Fatalf("剥 userinfo 把地址改坏了：%q", got)
	}
	// 不带 userinfo 的原样返回
	if got := redactURL("http://192.168.1.5:5005/dav"); got != "http://192.168.1.5:5005/dav" {
		t.Fatalf("普通地址不该被改：%q", got)
	}
}

// TestCredentialsNeverReachLogs redactURL 只挡住了几条显式日志：真正的主路径是
// Endpoint.String()（→ report.Endpoint → 底栏与 logf）、Config.Summary()，以及
// net/http 的 *url.Error（它把整条 URL 拼进 error 串，而这些 error 一律进日志）。
func TestCredentialsNeverReachLogs(t *testing.T) {
	const secret = "s3cret-pass"
	raw := "https://alice:" + secret + "@nas.local:5005/dav"

	if got := (Endpoint{Label: "局域网", URL: raw}).String(); strings.Contains(got, secret) || strings.Contains(got, "alice") {
		t.Fatalf("Endpoint.String 漏了口令：%q", got)
	}

	cfg := DefaultConfig()
	cfg.Backend = Backend{Kind: BackendWebDav, URL: raw, RemoteDir: "/clipnest"}
	if got := cfg.Summary(); strings.Contains(got, secret) {
		t.Fatalf("Config.Summary 漏了口令：%q", got)
	}

	// 传输层：URL 上的 userinfo 要转成 BasicAuth，且 base 里一点不留
	tr, err := NewWebDavTransport("https://alice:"+secret+"@127.0.0.1:1/dav", "clipnest", "", "", false)
	if err != nil {
		t.Fatalf("正常地址不该被拒：%v", err)
	}
	if strings.Contains(tr.base, secret) || strings.Contains(tr.base, "alice") {
		t.Fatalf("transport.base 里还留着 userinfo：%q", tr.base)
	}
	if tr.user != "alice" || tr.password != secret {
		t.Fatalf("userinfo 没转成 BasicAuth：%q/%q", tr.user, tr.password)
	}
	// 连不上时的错误串（*url.Error）同样不能带口令
	if _, err := tr.List(); err == nil {
		t.Fatal("127.0.0.1:1 不该连上")
	} else if strings.Contains(err.Error(), secret) {
		t.Fatalf("http 错误串漏了口令：%v", err)
	}
}

// TestCheckNameWhitelist checkName 是白名单：黑名单时代 `%2e%2e%2f` 这类编码形式能过后
// 被 WebDAV 服务端解码归一化——下面这些正是黑名单挡不住而白名单挡得住的输入。
func TestCheckNameWhitelist(t *testing.T) {
	bad := []string{
		"%2e%2e%2fpasswd", "a%2F..%2Fb", ".hidden", "x y.json", "a#b.json", "a?b.json",
		strings.Repeat("a", 513), "", "/abs.json", "../x.json", "a//b.json", "a\\b.json",
	}
	for _, n := range bad {
		if err := checkName(n); err == nil {
			t.Fatalf("checkName(%q) 应当被拒", n)
		}
	}
	good := []string{"A.json", "blobs/ab/" + testImageHash + ".png", "dev-1-20261208T101010.json", "a.b_c-d.json"}
	for _, n := range good {
		if err := checkName(n); err != nil {
			t.Fatalf("checkName(%q) 应当放行：%v", n, err)
		}
	}
}

// TestLogSkipOnceKeyedByName 节流 key 必须是包名本身：带 reason 的话
// 调用方成功解析后的 `skipLogged.Delete(name)` 永远命中不了，条目会在进程里只增不减。
func TestLogSkipOnceKeyedByName(t *testing.T) {
	const name = "Dev-1-20261208T101010.json"
	skipLogged.Delete(name)
	logSkipOnce(name, "第一次错")
	if _, ok := skipLogged.Load(name); !ok {
		t.Fatal("节流 key 不是包名（Delete(name) 将永远删不掉）")
	}
	skipLogged.Delete(name)
	if _, ok := skipLogged.Load(name); ok {
		t.Fatal("Delete 没删掉")
	}
}

// TestHostPortErrorHasNoCredentials 解析失败时不能把 *url.Error 原样抛出去：
// 它的文本带着整条 URL（含口令），而这条错误会被 %v 打进 clipnest.log。
func TestHostPortErrorHasNoCredentials(t *testing.T) {
	_, err := hostPort("https://ali ce:s3cret@nas.local/dav")
	if err == nil {
		t.Fatal("这个地址本来应该解析失败（用例前提变了）")
	}
	if strings.Contains(err.Error(), "s3cret") {
		t.Fatalf("hostPort 的错误漏了口令：%v", err)
	}
	// 口令里带 `/`（base64 类口令常有）：解析失败后 `@` 落在第一个 `/` 之后，
	// 手工裁剪也判不出边界——这时必须 fail-closed，不能把原文抛出去
	slashy := "https://alice:abcd/efgh=@nas.local:5005/dav"
	_, err = hostPort(slashy)
	if err == nil {
		t.Fatal("这个地址本来应该解析失败（用例前提变了）")
	}
	if strings.Contains(err.Error(), "abcd") || strings.Contains(err.Error(), "efgh") {
		t.Fatalf("hostPort 的错误漏了带 / 的口令：%v", err)
	}
}

// TestRedactURLFailsClosedOnBadInput 解析不了时也必须剥口令：
// 旧实现「解析失败就原样返回」正是 fail-open，而带空格的地址恰好解析失败。
func TestRedactURLFailsClosedOnBadInput(t *testing.T) {
	raw := "https://ali ce:s3cret@nas.local/dav"
	if _, err := url.Parse(raw); err == nil {
		t.Fatal("这个地址本来应该解析失败（用例前提变了）")
	}
	if got := redactURL(raw); strings.Contains(got, "s3cret") {
		t.Fatalf("解析失败时漏了口令：%q", got)
	}
	// 连协议都没写的写法（解析必失败）同样要剥：口令段在第一个 `/` 之前
	if got := redactURL("alice:s3cret@nas:5005/dav"); strings.Contains(got, "s3cret") {
		t.Fatalf("无协议地址漏了口令：%q", got)
	}
	tr, err := NewWebDavTransport(raw, "clipnest", "", "", false)
	if err != nil && strings.Contains(err.Error(), "s3cret") {
		t.Fatalf("配置错误里漏了口令：%v", err)
	}
	if tr != nil && strings.Contains(tr.base, "s3cret") {
		t.Fatalf("解析失败时 transport.base 带着口令：%q", tr.base)
	}

	// 口令里带 `/`：边界判不出来时返回占位串，而不是原文（fail-closed）
	for _, bad := range []string{
		"https://alice:abcd/efgh=@nas.local:5005/dav",
		// 无协议头的粘贴写法同样会被解析成 opaque URL（err == nil、u.User == nil）：
		// fail-closed 分支不能只看 err（这条是上一版漏掉的）
		"alice:abcd/efgh=@nas.local:5005/dav",
		// 口令同时含 `@` 与 `/`：Go 会把 userinfo 截成 `alice:p`、残余 `ss/w@rd@nas` 当 host+path，
		// 这条曾被判成「解析成功 + 有 userinfo」直接放行，口令尾巴照样进 base 与日志
		"https://alice:p@ss/w@rd@nas:5005/dav",
	} {
		got := redactURL(bad)
		if strings.Contains(got, "abcd") || strings.Contains(got, "efgh") ||
			strings.Contains(got, "p@ss") || strings.Contains(got, "w@rd") || got == bad {
			t.Fatalf("口令被原样返回（fail-open）：%q", got)
		}
		if got != redactedURLPlaceholder {
			t.Fatalf("判不出边界时应当返回占位串，实际 %q", got)
		}
		// 传输层不能把判不准的地址拼进 base：直接报配置错误
		tr, err := NewWebDavTransport(bad, "clipnest", "", "", false)
		if err == nil {
			t.Fatalf("判不准口令边界的地址应当被拒：base=%q", tr.base)
		}
		if strings.Contains(err.Error(), "efgh") || strings.Contains(err.Error(), "abcd") ||
			strings.Contains(err.Error(), "w@rd") || strings.Contains(err.Error(), "p@ss") {
			t.Fatalf("配置错误里漏了口令：%v", err)
		}
	}
}

// TestCheckURLsLabelsFieldAndHint 判不准口令时要指出**哪条**地址（主/备用）与**哪个字符**，
// 既不能只贴占位串，也不能把地址原文（可能含口令）带进文案。
func TestCheckURLsLabelsFieldAndHint(t *testing.T) {
	c := DefaultConfig()
	c.Enabled = true
	c.Backend = Backend{Kind: BackendWebDav, URL: "https://nas:5005/dav", Username: "u"}
	if err := c.CheckURLs(); err != nil {
		t.Fatalf("正常地址不该被拒：%v", err)
	}

	c.Backend.FallbackURL = "alice:abcd/efgh=@nas:5005/dav"
	err := c.CheckURLs()
	if err == nil {
		t.Fatal("判不准的备用地址应当被拒")
	}
	msg := err.Error()
	if !strings.Contains(msg, "备用地址") {
		t.Fatalf("没指出是哪条地址：%q", msg)
	}
	if !strings.Contains(msg, "`@` 出现") {
		t.Fatalf("没给出定位提示（@ 的位置）：%q", msg)
	}
	if strings.Contains(msg, "abcd") || strings.Contains(msg, "efgh") {
		t.Fatalf("文案里带出了口令：%q", msg)
	}
	// Ready 也要带上这条（同步启动时就报，别等底栏 ❌）
	if rerr := c.Ready(); rerr == nil || !strings.Contains(rerr.Error(), "备用地址") {
		t.Fatalf("Ready 没带上地址判定：%v", rerr)
	}

	c.Backend.FallbackURL = ""
	c.Backend.URL = "alice:abcd/efgh=@nas:5005/dav"
	if err := c.CheckURLs(); err == nil || !strings.Contains(err.Error(), "主地址") {
		t.Fatalf("主地址判不准时要指出「主地址」：%v", err)
	}

	// 位置按「字符」数，不是字节：地址里的中文路径（/数据/、/共享/）很常见，
	// 按字节报的话用户数过去对不上，这条提示就白给了
	c.Backend.URL = "alice:abcd/数据=@nas:5005/dav"
	err = c.CheckURLs()
	if err == nil {
		t.Fatal("这条地址应当判不准")
	}
	if !strings.Contains(err.Error(), "第 15 个字符") || !strings.Contains(err.Error(), "地址共 27 字符") {
		t.Fatalf("定位提示按字节算了：%q", err.Error())
	}

	// 同步没启用时不该挡保存：没有请求就没有口令面
	c.Enabled = false
	if err := c.CheckURLs(); err != nil {
		t.Fatalf("同步未启用时不该校验地址：%v", err)
	}
}

// TestNormalUserinfoStillBuilds 正常写法（userinfo + 干净的 path）不能被上面的歧义判定误杀。
func TestNormalUserinfoStillBuilds(t *testing.T) {
	tr, err := NewWebDavTransport("https://alice:pw@nas:5005/dav", "clipnest", "", "", false)
	if err != nil {
		t.Fatalf("正常的 userinfo 写法不该被拒：%v", err)
	}
	if tr.base != "https://nas:5005/dav/clipnest" {
		t.Fatalf("base 不对：%q", tr.base)
	}
	if tr.user != "alice" || tr.password != "pw" {
		t.Fatalf("userinfo 没转成 BasicAuth：%q/%q", tr.user, tr.password)
	}
}

// TestStripUserinfoManualFallback 批 3（2026-12-25）：url.Parse 失败走手工裁剪时必须把
// 被切掉的 user:pass 拆出来返回（口令不能静默丢失），含空白/控制字符 → certain=false；
// 仅用户名或空口令仍可判定 → certain=true。
func TestStripUserinfoManualFallback(t *testing.T) {
	clean, user, pass, ok := stripUserinfo("alice:secret@nas:5005/dav")
	if !ok || clean != "nas:5005/dav" || user != "alice" || pass != "secret" {
		t.Fatalf("手工裁剪分支没保留凭据：clean=%q user=%q pass=%q ok=%v", clean, user, pass, ok)
	}
	if clean, user, pass, ok := stripUserinfo("alice@nas:5005/dav"); !ok || clean != "nas:5005/dav" || user != "alice" || pass != "" {
		t.Fatalf("仅用户名不该被拒：clean=%q user=%q pass=%q ok=%v", clean, user, pass, ok)
	}
	if clean, user, pass, ok := stripUserinfo("alice:@nas:5005/dav"); !ok || clean != "nas:5005/dav" || user != "alice" || pass != "" {
		t.Fatalf("空口令不该被拒：clean=%q user=%q pass=%q ok=%v", clean, user, pass, ok)
	}
	if _, _, _, ok := stripUserinfo("https://ali ce:s3cret@nas.local/dav"); ok {
		t.Fatal("含空格的凭据段应当判不准（certain=false）")
	}
	if _, _, _, ok := stripUserinfo("https://ali\x01ce:s3cret@nas.local/dav"); ok {
		t.Fatal("含控制字符的凭据段应当判不准（certain=false）")
	}
}

// TestHostWithAtInPathBuilds 解析成功、host 合法、没有 userinfo 时，`@` 只可能在 path 里
// （Nextcloud 的 /remote.php/dav/files/me@corp.com 很常见）：这种地址不能被当成「判不准口令」拒掉，
// 否则那个配置的同步直接起不来，而报错里还看不出是哪条地址。
func TestHostWithAtInPathBuilds(t *testing.T) {
	for _, raw := range []string{
		"https://nas:5005/dav/files/me@corp.com",
		"https://cloud.example.com/remote.php/dav/files/me@corp.com",
	} {
		tr, err := NewWebDavTransport(raw, "clipnest", "", "", false)
		if err != nil {
			t.Fatalf("%s 里没有口令，不该被拒：%v", raw, err)
		}
		if want := strings.TrimRight(raw, "/") + "/clipnest"; tr.base != want {
			t.Fatalf("base 被改坏了：%q，应当 %q", tr.base, want)
		}
		// 日志侧也不必遮蔽：这个地址里结构上不可能有口令
		if got := redactURL(raw); got != raw {
			t.Fatalf("没有口令的地址不该被换成占位串：%q", got)
		}
	}
}

// TestLogRemoteOnceListsNewest 远端清单只列**最新**的 20 个（升序 → 取尾部），
// 且每个名字都要削长度（对端可控的超长 href 不能撑爆这一行）。
func TestLogRemoteOnceListsNewest(t *testing.T) {
	oldLogf := Logf
	var got string
	Logf = func(format string, args ...any) { got = fmt.Sprintf(format, args...) }
	oldLast := lastRemoteLog
	t.Cleanup(func() { Logf = oldLogf; lastRemoteLog = oldLast })
	lastRemoteLog = ""

	names := make([]string, 0, 25)
	for i := 0; i < 25; i++ {
		names = append(names, fmt.Sprintf("Dev-1-20261208T10%02d00.json", i))
	}
	sort.Strings(names)
	logRemoteOnce(names)
	if got == "" {
		t.Fatal("清单变了却没记一行")
	}
	if strings.Contains(got, "100000") || strings.Contains(got, "100400") {
		t.Fatalf("列的是最旧的包：%s", got)
	}
	if !strings.Contains(got, "102400") {
		t.Fatalf("最新那一包没出现在日志里：%s", got)
	}
	if !strings.Contains(got, "只列后 20 个") {
		t.Fatalf("截断文案没跟着改：%s", got)
	}

	// 超长 href 要被削短
	lastRemoteLog = ""
	got = ""
	huge := append([]string(nil), names...)
	huge[len(huge)-1] = strings.Repeat("x", 5000) + ".json"
	logRemoteOnce(huge)
	if len(got) > 2000 {
		t.Fatalf("单行日志没削短：%d 字节", len(got))
	}
}

// TestLocalTransportRejectsSymlinkEscape 根目录里的符号链接不能变成逃逸通道。
func TestLocalTransportRejectsSymlinkEscape(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "remote")
	outside := filepath.Join(base, "outside")
	for _, d := range []string{root, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(outside, "secret.json"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, link := range []string{"link", filepath.Join("a", "link")} {
		if err := os.Symlink(outside, filepath.Join(root, link)); err != nil {
			t.Skipf("这个平台建不了符号链接：%v", err)
		}
	}
	tr := NewLocalTransport(root)
	if _, err := tr.Get("link/secret.json"); err == nil {
		t.Fatal("Get 跟着符号链接读到根目录外了")
	}
	if err := tr.Put("link/new.json", []byte("x")); err == nil {
		t.Fatal("Put 跟着符号链接写到根目录外了")
	}
	if err := tr.Remove("link/secret.json"); err == nil {
		t.Fatal("Remove 跟着符号链接删到根目录外了")
	}
	// 嵌套一层（a/link）同样要挡：上面的逐段检查不能只看第一段
	if _, err := tr.Get("a/link/secret.json"); err == nil {
		t.Fatal("Get 跟着嵌套的符号链接读到根目录外了")
	}
	if _, err := os.Stat(filepath.Join(outside, "secret.json")); err != nil {
		t.Fatalf("根目录外的文件被动了：%v", err)
	}
}

// TestSaveConfigKeepsRootPrivate 数据根由 sync 先建出来时（cmd 工具、还没开库）也要 0700。
func TestSaveConfigKeepsRootPrivate(t *testing.T) {
	root := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal(err)
	}
	c := DefaultConfig()
	if err := SaveConfig(c, paths.FromRoot(root)); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(root)
	if err != nil {
		t.Fatal(err)
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		t.Fatalf("数据根权限 %o，应当 0700", perm)
	}
}

// TestTombstoneBoundaryEqualTimestamps 墓碑边界：时间相等也算删（localUpdated <= deletedAt），
// 且相等时间戳的旧数据同样被墓碑挡住（deletedAt >= remote.UpdatedAt）。
func TestTombstoneBoundaryEqualTimestamps(t *testing.T) {
	dbB := openDB(t)
	res, err := db.Upsert(dbB, model.NewText("边界相等"))
	if err != nil {
		t.Fatal(err)
	}
	item, _, err := db.Get(dbB, res.ID)
	if err != nil {
		t.Fatal(err)
	}
	hash := item.ContentHash
	rep, err := ApplyChanges(dbB, []Change{{Op: "delete", ContentHash: hash, DeletedAt: item.UpdatedAt}})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Deleted != 1 {
		t.Fatalf("墓碑时间与本地更新相等应删除: %+v", rep)
	}
	revive := SyncItem{ContentHash: hash, Kind: string(model.KindText), Content: "边界相等",
		CreatedAt: item.UpdatedAt, UpdatedAt: item.UpdatedAt}
	again, err := ApplyChanges(dbB, []Change{{Op: "upsert", Item: &revive}})
	if err != nil {
		t.Fatal(err)
	}
	if again.Inserted != 0 || again.Rejected != 0 || again.Skipped != 1 {
		t.Fatalf("时间相等的墓碑应把复活当 Skipped 挡住（不是被入口闸门拒收）: %+v", again)
	}
	var tn int
	if err := dbB.QueryRow("SELECT count(*) FROM tombstones WHERE content_hash = ?", hash).Scan(&tn); err != nil || tn != 1 {
		t.Fatalf("墓碑应仍在 tombstones 表里: n=%d err=%v", tn, err)
	}
}

// TestMergeRejectsBadTimestamps 对端塞非法时间戳（9999 之类）应按 Rejected 拒收，
// 不能原样落库压住本机更新或永久删不掉。
func TestMergeRejectsBadTimestamps(t *testing.T) {
	dbB := openDB(t)
	bad := SyncItem{
		ContentHash: model.ContentHash(model.KindText, "坏时间戳"),
		Kind:        string(model.KindText),
		Content:     "坏时间戳",
		CreatedAt:   "2026-01-01T00:00:00.000Z",
		UpdatedAt:   "9999",
	}
	rep, err := ApplyChanges(dbB, []Change{{Op: "upsert", Item: &bad}})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Rejected != 1 || rep.Inserted != 0 {
		t.Fatalf("非法 updated_at 应被拒收: %+v", rep)
	}
	if n, err := db.Count(dbB); err != nil {
		t.Fatal(err)
	} else if n != 0 {
		t.Fatalf("非法时间戳条目进库了: %d", n)
	}
	// 片段同样校验 meta_at / created_at / updated_at
	srep, err := ApplySnippets(dbB, []SnippetChange{{SID: "s1", Name: "n", Body: "b",
		CreatedAt: "2026-01-01T00:00:00.000Z", UpdatedAt: "2026-01-01T00:00:00.000Z",
		MetaAt: "2026-12-25 00:00:00"}})
	if err != nil {
		t.Fatal(err)
	}
	if srep.Rejected != 1 {
		t.Fatalf("非法片段 meta_at 应被拒收: %+v", srep)
	}
	// 非删除片段缺 CreatedAt/UpdatedAt → 拒收（不能把本地时间戳清空）
	srep2, err := ApplySnippets(dbB, []SnippetChange{{SID: "s2", Name: "n", Body: "b", MetaAt: "2026-12-25T00:00:00.000Z"}})
	if err != nil {
		t.Fatal(err)
	}
	if srep2.Rejected != 1 {
		t.Fatalf("片段缺 created_at/updated_at 应被拒收: %+v", srep2)
	}
	// 已删除片段带脏 CreatedAt / UpdatedAt → 同样拒收（deleted 分支允许空串，但不允许脏值）
	srep3, err := ApplySnippets(dbB, []SnippetChange{{SID: "s3", Deleted: true,
		MetaAt: "2026-12-25T00:00:00.000Z", CreatedAt: "9999"}})
	if err != nil {
		t.Fatal(err)
	}
	srep4, err := ApplySnippets(dbB, []SnippetChange{{SID: "s4", Deleted: true,
		MetaAt: "2026-12-25T00:00:00.000Z", UpdatedAt: "9999"}})
	if err != nil {
		t.Fatal(err)
	}
	if srep3.Rejected != 1 || srep4.Rejected != 1 {
		t.Fatalf("已删片段脏 created_at/updated_at 应被拒收: %+v / %+v", srep3, srep4)
	}
	// 空 sid 片段 → 拒收
	srep5, err := ApplySnippets(dbB, []SnippetChange{{Name: "n", Body: "b",
		CreatedAt: "2026-12-25T00:00:00.000Z", UpdatedAt: "2026-12-25T00:00:00.000Z",
		MetaAt: "2026-12-25T00:00:00.000Z"}})
	if err != nil {
		t.Fatal(err)
	}
	if srep5.Rejected != 1 {
		t.Fatalf("空 sid 片段应被拒收: %+v", srep5)
	}
	// upsert 缺 Item → 拒收
	nrep, err := ApplyChanges(dbB, []Change{{Op: "upsert"}})
	if err != nil {
		t.Fatal(err)
	}
	if nrep.Rejected != 1 {
		t.Fatalf("缺 item 的 upsert 应被拒收: %+v", nrep)
	}
	if n, err := db.CountSnippets(dbB); err != nil {
		t.Fatal(err)
	} else if n != 0 {
		t.Fatalf("被拒片段进库了: %d", n)
	}
}

// TestDirtyLocalTombstoneIgnored 本地已有脏 deleted_at 墓碑（升级前遗留）：
// 当无墓碑处理（不挡 upsert 复活），导出时也不该传播出去。
func TestDirtyLocalTombstoneIgnored(t *testing.T) {
	dbB := openDB(t)
	hash := model.ContentHash(model.KindText, "脏墓碑条目")
	if _, err := dbB.Exec("INSERT INTO tombstones(content_hash, deleted_at) VALUES (?, ?)", hash, "9999"); err != nil {
		t.Fatal(err)
	}
	item := SyncItem{ContentHash: hash, Kind: string(model.KindText), Content: "脏墓碑条目",
		CreatedAt: "2026-01-01T00:00:00.000Z", UpdatedAt: "2026-01-01T00:00:00.000Z"}
	rep, err := ApplyChanges(dbB, []Change{{Op: "upsert", Item: &item}})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Inserted != 1 {
		t.Fatalf("脏墓碑不该挡住 upsert: %+v", rep)
	}
	ch, err := ExportChanges(dbB, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range ch {
		if c.Op == "delete" && c.ContentHash == hash {
			t.Fatalf("导出不应包含脏 deleted_at 墓碑: %+v", c)
		}
	}
	// 收到合法墓碑时应覆盖脏值（不被 max("9999", 合法值) 保留），且能正常删掉本地条目
	drep, err := ApplyChanges(dbB, []Change{{Op: "delete", ContentHash: hash, DeletedAt: "2026-12-26T00:00:00.000Z"}})
	if err != nil {
		t.Fatal(err)
	}
	if drep.Deleted != 1 {
		t.Fatalf("合法墓碑应删掉本地条目: %+v", drep)
	}
	if n, err := db.Count(dbB); err != nil {
		t.Fatal(err)
	} else if n != 0 {
		t.Fatalf("删除后条目应不存在: %d", n)
	}
	var kept string
	if err := dbB.QueryRow("SELECT deleted_at FROM tombstones WHERE content_hash = ?", hash).Scan(&kept); err != nil {
		t.Fatal(err)
	}
	if kept != "2026-12-26T00:00:00.000Z" {
		t.Fatalf("合法墓碑应覆盖脏 deleted_at，得 %q", kept)
	}
}

// TestDirtyLocalUpdatedAtSanitized 本地 items.updated_at / meta_at 是升级前遗留的脏值（如 "9999"）：
// 不能让远端永远更新不进来、不能挡住合法墓碑删除；导出时归一化但**不回写落库**（只读，见 1257 注释）。
func TestDirtyLocalUpdatedAtSanitized(t *testing.T) {
	dbB := openDB(t)
	res, err := db.Upsert(dbB, model.NewText("脏时间戳条目"))
	if err != nil {
		t.Fatal(err)
	}
	hash := model.ContentHash(model.KindText, "脏时间戳条目")
	var createdAt string
	if err := dbB.QueryRow("SELECT created_at FROM items WHERE id = ?", res.ID).Scan(&createdAt); err != nil {
		t.Fatal(err)
	}
	dirty := func() {
		if _, err := dbB.Exec("UPDATE items SET updated_at = ?, meta_at = ? WHERE id = ?", "9999", "9999", res.ID); err != nil {
			t.Fatal(err)
		}
	}

	// 远端合法值应当胜出（脏本地值按最早处理），并把本地时间戳修好
	dirty()
	remote := SyncItem{ContentHash: hash, Kind: string(model.KindText), Content: "脏时间戳条目",
		UseCount: 3, CreatedAt: "2026-01-01T00:00:00.000Z", UpdatedAt: "2026-01-01T00:00:00.000Z"}
	rep, err := ApplyChanges(dbB, []Change{{Op: "upsert", Item: &remote}})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Updated != 1 {
		t.Fatalf("脏本地时间戳不该挡住远端更新: %+v", rep)
	}
	var gotUpdated, gotMeta string
	if err := dbB.QueryRow("SELECT updated_at, meta_at FROM items WHERE id = ?", res.ID).Scan(&gotUpdated, &gotMeta); err != nil {
		t.Fatal(err)
	}
	if gotUpdated != "2026-01-01T00:00:00.000Z" || gotMeta != "2026-01-01T00:00:00.000Z" {
		t.Fatalf("本地脏 updated_at/meta_at 应被远端合法值覆盖，得 %q / %q", gotUpdated, gotMeta)
	}

	// 再弄脏：导出不丢包，按规则归一化（退回合法 created_at）但不回写落库（只读）
	dirty()
	ch, err := ExportChanges(dbB, nil)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range ch {
		if c.Op != "upsert" || c.Item == nil || c.Item.ContentHash != hash {
			continue
		}
		found = true
		if c.Item.UpdatedAt != createdAt || c.Item.MetaAt != createdAt || c.Item.CreatedAt != createdAt {
			t.Fatalf("导出归一化应退回 created_at=%q，得 updated=%q meta=%q created=%q",
				createdAt, c.Item.UpdatedAt, c.Item.MetaAt, c.Item.CreatedAt)
		}
	}
	if !found {
		t.Fatal("脏时间戳条目应被归一化后导出，不能丢包")
	}
	// 导出是只读的：不回写落库（写回后若推送失败、归一化值又早于 lastExport 就永远发不出去）
	if err := dbB.QueryRow("SELECT updated_at, meta_at FROM items WHERE id = ?", res.ID).Scan(&gotUpdated, &gotMeta); err != nil {
		t.Fatal(err)
	}
	if gotUpdated != "9999" || gotMeta != "9999" {
		t.Fatalf("导出不该改库：updated=%q meta=%q", gotUpdated, gotMeta)
	}

	// 再弄脏一次：合法墓碑必须能删掉（脏值不能永久压住删除）
	dirty()
	drep, err := ApplyChanges(dbB, []Change{{Op: "delete", ContentHash: hash, DeletedAt: "2026-12-26T00:00:00.000Z"}})
	if err != nil {
		t.Fatal(err)
	}
	if drep.Deleted != 1 {
		t.Fatalf("合法墓碑应删掉脏 updated_at 的条目: %+v", drep)
	}
}

// TestDirtyLocalSnippetMetaAtSanitized 本地 snippets.meta_at 脏值同样不挡更新、导出归一化但不回写。
func TestDirtyLocalSnippetMetaAtSanitized(t *testing.T) {
	b := openDB(t)
	id, err := db.CreateSnippet(b, "脏片段", "正文")
	if err != nil {
		t.Fatal(err)
	}
	sid := ""
	if err := b.QueryRow("SELECT sid FROM snippets WHERE id = ?", id).Scan(&sid); err != nil {
		t.Fatal(err)
	}
	dirty := func() {
		if _, err := b.Exec("UPDATE snippets SET meta_at = ? WHERE id = ?", "9999", id); err != nil {
			t.Fatal(err)
		}
	}

	// 脏本地 meta_at 不该挡住远端更新
	dirty()
	rep, err := ApplySnippets(b, []SnippetChange{{SID: sid, Name: "脏片段", Body: "新正文",
		CreatedAt: "2026-01-01T00:00:00.000Z", UpdatedAt: "2026-01-01T00:00:00.000Z",
		MetaAt: "2026-01-01T00:00:00.000Z"}})
	if err != nil {
		t.Fatal(err)
	}
	if rep.SnippetsUpdated != 1 {
		t.Fatalf("脏本地 meta_at 不该挡住片段更新: %+v", rep)
	}
	var gotMeta string
	if err := b.QueryRow("SELECT meta_at FROM snippets WHERE id = ?", id).Scan(&gotMeta); err != nil {
		t.Fatal(err)
	}
	if gotMeta != "2026-01-01T00:00:00.000Z" {
		t.Fatalf("本地脏 meta_at 应被远端合法值覆盖，得 %q", gotMeta)
	}

	// 再弄脏：导出归一化退回 updated_at（只读，不回写落库）
	dirty()
	var updatedAt string
	if err := b.QueryRow("SELECT updated_at FROM snippets WHERE id = ?", id).Scan(&updatedAt); err != nil {
		t.Fatal(err)
	}
	ch, err := ExportSnippets(b, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(ch) != 1 || ch[0].MetaAt != updatedAt {
		t.Fatalf("脏 meta_at 的片段应归一化退回 updated_at=%q，得 %+v", updatedAt, ch)
	}
	// 导出只读，不回写落库
	if err := b.QueryRow("SELECT meta_at FROM snippets WHERE id = ?", id).Scan(&gotMeta); err != nil {
		t.Fatal(err)
	}
	if gotMeta != "9999" {
		t.Fatalf("导出不该改库：meta_at=%q", gotMeta)
	}
}

// TestDirtyTimestampBelowSinceStillExported 脏时间戳字典序可能小于 since（如 "0000"）：
// 只靠 >= 过滤永远选不出来（归一化分支成死代码），SQL 必须带「非合法格式」旁路；
// 导出归一化按规则取具体值（items 退回 created_at，snippets 退回 updated_at）。
func TestDirtyTimestampBelowSinceStillExported(t *testing.T) {
	dbB := openDB(t)
	res, err := db.Upsert(dbB, model.NewText("小于 since 的脏值"))
	if err != nil {
		t.Fatal(err)
	}
	hash := model.ContentHash(model.KindText, "小于 since 的脏值")
	var createdAt string
	if err := dbB.QueryRow("SELECT created_at FROM items WHERE id = ?", res.ID).Scan(&createdAt); err != nil {
		t.Fatal(err)
	}
	if _, err := dbB.Exec("UPDATE items SET updated_at = ?, meta_at = ? WHERE id = ?", "0000", "0000", res.ID); err != nil {
		t.Fatal(err)
	}
	since := "2026-01-01T00:00:00.000Z"
	ch, err := ExportChanges(dbB, &since)
	if err != nil {
		t.Fatal(err)
	}
	hit := false
	for _, c := range ch {
		if c.Op == "upsert" && c.Item != nil && c.Item.ContentHash == hash {
			hit = true
			if c.Item.UpdatedAt != createdAt || c.Item.MetaAt != createdAt {
				t.Fatalf("items 归一化应退回 created_at=%q，得 updated=%q meta=%q",
					createdAt, c.Item.UpdatedAt, c.Item.MetaAt)
			}
		}
	}
	if !hit {
		t.Fatalf("字典序小于 since 的脏时间戳条目应被选出来导出，实际 %+v", ch)
	}

	// 片段同理：meta_at 退回 updated_at
	b := openDB(t)
	id, err := db.CreateSnippet(b, "脏片段", "正文")
	if err != nil {
		t.Fatal(err)
	}
	var snipUpdatedAt string
	if err := b.QueryRow("SELECT updated_at FROM snippets WHERE id = ?", id).Scan(&snipUpdatedAt); err != nil {
		t.Fatal(err)
	}
	// created_at 故意设成与 updated_at 不同的合法值：否则「都改成 Now()」也能过，断言对 created_at 退化
	const snipLegalCreatedAt = "2025-06-01T00:00:00.000Z"
	if _, err := b.Exec("UPDATE snippets SET meta_at = ?, created_at = ? WHERE id = ?", "0000", snipLegalCreatedAt, id); err != nil {
		t.Fatal(err)
	}
	sch, err := ExportSnippets(b, &since)
	if err != nil {
		t.Fatal(err)
	}
	if len(sch) != 1 || sch[0].MetaAt != snipUpdatedAt {
		t.Fatalf("snippets 归一化应退回 updated_at=%q，得 %+v", snipUpdatedAt, sch)
	}
	if sch[0].UpdatedAt != snipUpdatedAt || sch[0].CreatedAt != snipLegalCreatedAt {
		t.Fatalf("合法 updated_at/created_at 不该被改写，得 updated=%q created=%q（原 %q / %q）",
			sch[0].UpdatedAt, sch[0].CreatedAt, snipUpdatedAt, snipLegalCreatedAt)
	}

	// 只脏 created_at（updated_at/meta_at 均为合法值但早于 since）：只能靠 `created_at NOT GLOB` 旁路选中
	// （旧用例只弄脏 created_at、updated_at 仍是 Now() ≥ since，实际走的是首条 `updated_at >= ?`，测不到旁路）
	c := openDB(t)
	cres, err := db.Upsert(c, model.NewText("只脏 created_at"))
	if err != nil {
		t.Fatal(err)
	}
	const legalTS = "2025-01-01T00:00:00.000Z"
	if _, err := c.Exec("UPDATE items SET created_at = ?, updated_at = ?, meta_at = ? WHERE id = ?",
		"0000", legalTS, legalTS, cres.ID); err != nil {
		t.Fatal(err)
	}
	chash := model.ContentHash(model.KindText, "只脏 created_at")
	cch, err := ExportChanges(c, &since)
	if err != nil {
		t.Fatal(err)
	}
	chit := false
	for _, chg := range cch {
		if chg.Op == "upsert" && chg.Item != nil && chg.Item.ContentHash == chash {
			chit = true
			// 合法时间戳不该被归一化改写：否则「都改成 Now()」这种错法也能过 CreatedAt==UpdatedAt
			if chg.Item.UpdatedAt != legalTS || chg.Item.MetaAt != legalTS {
				t.Fatalf("合法 updated_at/meta_at 不该被改写，得 updated=%q meta=%q", chg.Item.UpdatedAt, chg.Item.MetaAt)
			}
			if chg.Item.CreatedAt != legalTS {
				t.Fatalf("created_at 应归一化退回 updated_at=%q，得 %q", legalTS, chg.Item.CreatedAt)
			}
		}
	}
	if !chit {
		t.Fatalf("只脏 created_at 的行应被选出来导出，实际 %+v", cch)
	}

	// 片段：meta_at 合法但 < since，updated_at/created_at 脏 → 靠两条 NOT GLOB 旁路选中，归一化退回 meta_at
	b2 := openDB(t)
	id2, err := db.CreateSnippet(b2, "只脏片段子时间", "正文")
	if err != nil {
		t.Fatal(err)
	}
	var sid2 string
	if err := b2.QueryRow("SELECT sid FROM snippets WHERE id = ?", id2).Scan(&sid2); err != nil {
		t.Fatal(err)
	}
	if _, err := b2.Exec("UPDATE snippets SET meta_at = ?, updated_at = ?, created_at = ? WHERE id = ?",
		"2025-01-01T00:00:00.000Z", "0000", "0000", id2); err != nil {
		t.Fatal(err)
	}
	s2, err := ExportSnippets(b2, &since)
	if err != nil {
		t.Fatal(err)
	}
	hit2 := false
	for _, c := range s2 {
		if c.SID != sid2 {
			continue
		}
		hit2 = true
		if c.MetaAt != "2025-01-01T00:00:00.000Z" || c.UpdatedAt != c.MetaAt || c.CreatedAt != c.MetaAt {
			t.Fatalf("片段子时间戳应归一化退回 meta_at，得 meta=%q created=%q updated=%q", c.MetaAt, c.CreatedAt, c.UpdatedAt)
		}
	}
	if !hit2 {
		t.Fatalf("只脏片段子时间戳的行应被 NOT GLOB 旁路选出，实际 %+v", s2)
	}

	// 片段：只脏 created_at（meta_at/updated_at 合法但 < since）→ 靠 `created_at NOT GLOB` 旁路选中，
	// 归一化只改 CreatedAt（退回 meta_at），其余字段不被改写
	b3 := openDB(t)
	id3, err := db.CreateSnippet(b3, "只脏片段 created_at", "正文")
	if err != nil {
		t.Fatal(err)
	}
	var sid3 string
	if err := b3.QueryRow("SELECT sid FROM snippets WHERE id = ?", id3).Scan(&sid3); err != nil {
		t.Fatal(err)
	}
	const snipMetaAt = "2025-01-01T00:00:00.000Z"
	const snipUpdAt = "2025-02-01T00:00:00.000Z"
	if _, err := b3.Exec("UPDATE snippets SET created_at = ?, updated_at = ?, meta_at = ? WHERE id = ?",
		"0000", snipUpdAt, snipMetaAt, id3); err != nil {
		t.Fatal(err)
	}
	s3, err := ExportSnippets(b3, &since)
	if err != nil {
		t.Fatal(err)
	}
	hit3 := false
	for _, c := range s3 {
		if c.SID != sid3 {
			continue
		}
		hit3 = true
		if c.MetaAt != snipMetaAt || c.UpdatedAt != snipUpdAt {
			t.Fatalf("合法 meta_at/updated_at 不该被改写，得 meta=%q updated=%q", c.MetaAt, c.UpdatedAt)
		}
		if c.CreatedAt != snipMetaAt {
			t.Fatalf("脏 created_at 应归一化退回 meta_at=%q，得 %q", snipMetaAt, c.CreatedAt)
		}
	}
	if !hit3 {
		t.Fatalf("只脏片段 created_at 的行应被 NOT GLOB 旁路选出，实际 %+v", s3)
	}
}

// TestApplyChangesRejectsBadTombstoneHash 对端塞脏 content_hash 进 delete 变更：
// 只收 64 位小写 hex，不合格式按 Rejected 计数（Skipped 留给合法但本地没这条），绝不写进 tombstones。
func TestApplyChangesRejectsBadTombstoneHash(t *testing.T) {
	conn := openDB(t)
	rep, err := ApplyChanges(conn, []Change{
		{Op: "delete", ContentHash: "../not-a-hash", DeletedAt: "2026-12-25T00:00:00.000Z"},
		{Op: "delete", ContentHash: strings.Repeat("A", 64), DeletedAt: "2026-12-25T00:00:00.000Z"},
		{Op: "delete", ContentHash: strings.Repeat("0", 64), DeletedAt: "2026-12-25T00:00:00.000Z"},
		{Op: "delete", ContentHash: strings.Repeat("1", 64), DeletedAt: "9999"},
		{Op: "delete", ContentHash: strings.Repeat("2", 64), DeletedAt: ""},
	})
	if err != nil {
		t.Fatal(err)
	}
	// 2 条脏哈希 + 2 条脏 DeletedAt 被闸门拒（Rejected）+ 1 条合法墓碑但本地无该条目（Skipped）
	if rep.Rejected != 4 || rep.Skipped != 1 {
		t.Fatalf("脏墓碑应计 Rejected、合法无本地条目计 Skipped，得 %+v", rep)
	}
	var n int
	if err := conn.QueryRow("SELECT count(*) FROM tombstones").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("tombstones 应只有 1 条合法墓碑，得 %d", n)
	}
}
