package store

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"clipnest/internal/db"
	"clipnest/internal/model"
	"clipnest/internal/paths"
)

// newStore 建一个用内存库 + 临时数据根的 Store。
func newStore(t *testing.T) *Store {
	t.Helper()
	database, err := db.OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	p := paths.FromRoot(t.TempDir())
	if err := p.Ensure(); err != nil {
		t.Fatal(err)
	}
	return OpenWithDB(p, database)
}

// pngOf 造一张纯色 PNG，够测落盘与缩略图。
func pngOf(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestTextIsStoredOnceAndDedupedAfter(t *testing.T) {
	s := newStore(t)
	cap := Captured{Text: "接线的第一段文本"}
	first, err := s.Record(cap)
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 1 || !first[0].Result.Inserted || first[0].Kind != model.KindText {
		t.Fatalf("首次入库：%+v", first)
	}
	if !strings.HasPrefix(first[0].Label(), "INSERTED") {
		t.Fatalf("label=%s", first[0].Label())
	}
	for i := 0; i < 2; i++ {
		again, err := s.Record(cap)
		if err != nil {
			t.Fatal(err)
		}
		if again[0].Result.Inserted || !strings.HasPrefix(again[0].Label(), "DEDUPED") {
			t.Fatalf("二次入库：%+v", again)
		}
	}
	if n, _ := s.Count(); n != 1 {
		t.Fatalf("行数 %d", n)
	}
	item, _, _ := db.Get(s.DB, first[0].Result.ID)
	if item.UseCount != 3 {
		t.Fatalf("use_count=%d", item.UseCount)
	}
}

func TestEmptyCaptureWritesNothing(t *testing.T) {
	s := newStore(t)
	out, err := s.Record(Captured{})
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 0 {
		t.Fatalf("空采集不该入库：%+v", out)
	}
	out, err = s.Record(Captured{Text: ""})
	if err != nil || len(out) != 0 {
		t.Fatalf("空文本不该入库：%+v %v", out, err)
	}
	if n, _ := s.Count(); n != 0 {
		t.Fatalf("行数 %d", n)
	}
}

func TestFilesTakePriorityAndRecordTypes(t *testing.T) {
	s := newStore(t)
	dir := t.TempDir()
	file := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	stored, err := s.Record(Captured{
		// 复制文件时系统还会给一段路径文本，不该额外入库
		Text:  file,
		Files: []string{dir, file},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(stored) != 1 {
		t.Fatalf("应只落一条：%+v", stored)
	}
	item, _, _ := db.Get(s.DB, stored[0].Result.ID)
	if item.Kind != model.KindFiles {
		t.Fatalf("kind=%s", item.Kind)
	}
	if item.FileTypes != "df" {
		t.Fatalf("目录 d、文件 f，顺序跟随路径，得 %q", item.FileTypes)
	}
	if strings.Count(item.Content, "\n") != 1 {
		t.Fatalf("content=%q", item.Content)
	}
	hit, err := db.Query(s.DB, "a.txt", db.Filter{}, db.DefaultPage)
	if err != nil || len(hit) != 1 {
		t.Fatalf("文件名要能被搜到：%d %v", len(hit), err)
	}
}

func TestPruneKeepsNewestAndProtectsPinnedAndFavorite(t *testing.T) {
	s := newStore(t)
	var ids []int64
	for i := 0; i < 10; i++ {
		res, err := db.Upsert(s.DB, model.NewText("条目"+itoa(int64(i))))
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, res.ID)
		time.Sleep(2 * time.Millisecond)
	}
	yes := true
	if err := db.UpdateMeta(s.DB, ids[0], db.MetaPatch{Pinned: &yes}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateMeta(s.DB, ids[1], db.MetaPatch{Favorite: &yes}); err != nil {
		t.Fatal(err)
	}

	// 上限 4：两条受保护 + 最新的两条
	deleted, err := s.Prune(4)
	if err != nil {
		t.Fatal(err)
	}
	if deleted != 6 {
		t.Fatalf("删除 %d 条", deleted)
	}
	left, err := db.Query(s.DB, "", db.Filter{}, db.Page{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 4 {
		t.Fatalf("剩余 %d 条", len(left))
	}
	kept := map[int64]bool{}
	for _, item := range left {
		kept[item.ID] = true
	}
	for _, id := range []int64{ids[0], ids[1], ids[8], ids[9]} {
		if !kept[id] {
			t.Fatalf("该留的被删了：id=%d", id)
		}
	}

	// 0 = 不限；超过上限的受保护条目也不会删
	if n, err := s.Prune(0); err != nil || n != 0 {
		t.Fatalf("0 应不限：%d %v", n, err)
	}
	if n, err := s.Prune(1); err != nil || n != 2 {
		t.Fatalf("名额被受保护条目占满时只删其余的：%d %v", n, err)
	}
	if n, _ := s.Count(); n != 2 {
		t.Fatalf("行数 %d", n)
	}
}

func TestImageIsSavedWithThumbnailAndDeduped(t *testing.T) {
	s := newStore(t)
	data := pngOf(t, 640, 480, color.RGBA{255, 0, 0, 255})
	cap := Captured{
		Image: &ImageBytes{PNG: data, Width: 640, Height: 480},
		// 复制截图时系统也给文本 flavor，图片优先
		Text: "不该入库的文本",
	}

	stored, err := s.Record(cap)
	if err != nil {
		t.Fatal(err)
	}
	if len(stored) != 1 || stored[0].Kind != model.KindImage {
		t.Fatalf("图片优先：%+v", stored)
	}
	item, _, _ := db.Get(s.DB, stored[0].Result.ID)
	if item.Width != 640 || item.Height != 480 {
		t.Fatalf("尺寸 %dx%d", item.Width, item.Height)
	}
	hash := strings.TrimSuffix(item.Content, ".png")
	if len(hash) != 64 {
		t.Fatalf("文件名应是图片内容的 blake3：%s", hash)
	}
	if hash != model.HashBytes(data) {
		t.Fatal("文件名与内容哈希不一致")
	}

	origin := s.Paths.ImageOrigin(hash)
	thumb := s.Paths.ImageThumbnail(hash)
	// 原图/缩略图与它们的分片目录都只有本用户可读（整份剪贴板历史不该被别人拿走）
	for _, f := range []string{origin, thumb} {
		fi, err := os.Stat(f)
		if err != nil {
			t.Fatal(err)
		}
		if perm := fi.Mode().Perm(); perm&0o077 != 0 {
			t.Fatalf("%s 权限 %o，应当 0600", f, perm)
		}
	}
	for _, d := range []string{filepath.Dir(origin), filepath.Dir(thumb)} {
		fi, err := os.Stat(d)
		if err != nil {
			t.Fatal(err)
		}
		if perm := fi.Mode().Perm(); perm&0o077 != 0 {
			t.Fatalf("分片目录 %s 权限 %o，应当 0700", d, perm)
		}
	}
	originBytes, err := os.ReadFile(origin)
	if err != nil {
		t.Fatalf("原图没落盘：%v", err)
	}
	if !bytes.Equal(originBytes, data) {
		t.Fatal("原图字节被改过")
	}
	thumbBytes, err := os.ReadFile(thumb)
	if err != nil {
		t.Fatalf("缩略图没落盘：%v", err)
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(thumbBytes))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Width > ThumbnailMax || cfg.Height > ThumbnailMax {
		t.Fatalf("缩略图超过上限：%dx%d", cfg.Width, cfg.Height)
	}
	if cfg.Width <= 1 || cfg.Height <= 1 {
		t.Fatalf("缩略图不能缩成一条线：%dx%d", cfg.Width, cfg.Height)
	}
	if bytes.Equal(originBytes, thumbBytes) {
		t.Fatal("640×480 > 320，缩略图应真缩过")
	}

	// 同一张图再复制：只涨 use_count，不新增行
	again, err := s.Record(cap)
	if err != nil {
		t.Fatal(err)
	}
	if again[0].Result.Inserted {
		t.Fatal("同一张图应去重")
	}
	if n, _ := s.Count(); n != 1 {
		t.Fatalf("行数 %d", n)
	}
}

func TestSmallImageThumbnailIsNotReencoded(t *testing.T) {
	s := newStore(t)
	data := pngOf(t, 64, 64, color.RGBA{0, 128, 255, 255})
	stored, err := s.Record(Captured{Image: &ImageBytes{PNG: data, Width: 64, Height: 64}})
	if err != nil {
		t.Fatal(err)
	}
	item, _, _ := db.Get(s.DB, stored[0].Result.ID)
	hash := strings.TrimSuffix(item.Content, ".png")
	origin, err := os.ReadFile(s.Paths.ImageOrigin(hash))
	if err != nil {
		t.Fatal(err)
	}
	thumb, err := os.ReadFile(s.Paths.ImageThumbnail(hash))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(thumb, origin) {
		t.Fatal("小图不该重编码（会更大）")
	}
}

func TestDeletingAnImageRemovesItsFiles(t *testing.T) {
	s := newStore(t)
	data := pngOf(t, 64, 64, color.RGBA{10, 20, 30, 255})
	stored, err := s.Record(Captured{Image: &ImageBytes{PNG: data, Width: 64, Height: 64}})
	if err != nil {
		t.Fatal(err)
	}
	item, _, _ := db.Get(s.DB, stored[0].Result.ID)
	hash := strings.TrimSuffix(item.Content, ".png")
	if _, err := os.Stat(s.Paths.ImageOrigin(hash)); err != nil {
		t.Fatal("原图应在")
	}

	ok, err := s.Remove(stored[0].Result.ID)
	if err != nil || !ok {
		t.Fatalf("删除失败：%v", err)
	}
	if _, err := os.Stat(s.Paths.ImageOrigin(hash)); !os.IsNotExist(err) {
		t.Fatal("原图要删掉")
	}
	if _, err := os.Stat(s.Paths.ImageThumbnail(hash)); !os.IsNotExist(err) {
		t.Fatal("缩略图也要删")
	}
	if _, ok, _ := db.Get(s.DB, stored[0].Result.ID); ok {
		t.Fatal("行还在")
	}
	// 删第二次返回 false，不报错
	if ok, err := s.Remove(stored[0].Result.ID); ok || err != nil {
		t.Fatalf("重复删：%v %v", ok, err)
	}
}

func TestGarbageCollectorRemovesOrphanImages(t *testing.T) {
	s := newStore(t)
	data := pngOf(t, 32, 32, color.RGBA{1, 2, 3, 255})
	stored, err := s.Record(Captured{Image: &ImageBytes{PNG: data, Width: 32, Height: 32}})
	if err != nil {
		t.Fatal(err)
	}
	orphan := strings.Repeat("ff", 32)
	origin, thumb, err := s.Paths.EnsureImageDirs(orphan)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{origin, thumb} {
		if err := os.WriteFile(p, []byte("stale"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	removed, err := s.CollectGarbage()
	if err != nil {
		t.Fatal(err)
	}
	if removed != 2 {
		t.Fatalf("两个孤儿文件都要清掉，实际 %d", removed)
	}
	if _, err := os.Stat(origin); !os.IsNotExist(err) {
		t.Fatal("孤儿没删掉")
	}
	// 有记录的图要留着
	item, _, _ := db.Get(s.DB, stored[0].Result.ID)
	hash := strings.TrimSuffix(item.Content, ".png")
	if _, err := os.Stat(s.Paths.ImageOrigin(hash)); err != nil {
		t.Fatal("有记录的图被误删")
	}
}

func TestBrokenImageBytesDoNotPanic(t *testing.T) {
	s := newStore(t)
	stored, err := s.Record(Captured{
		Image: &ImageBytes{PNG: []byte("not a png"), Width: 10, Height: 10},
		Text:  "回退到文本",
	})
	if err != nil {
		t.Fatal(err)
	}
	// 原图能落盘（字节不校验），缩略图失败只记日志；条目仍然入库
	if len(stored) != 1 || stored[0].Kind != model.KindImage {
		t.Fatalf("%+v", stored)
	}
}

func TestOpenCreatesDirsAndReopenKeepsRows(t *testing.T) {
	root := filepath.Join(t.TempDir(), "root")
	p := paths.FromRoot(root)
	cap := Captured{Text: "重启后还要在"}
	{
		s, err := Open(p)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Record(cap); err != nil {
			t.Fatal(err)
		}
		s.Close()
	}
	if _, err := os.Stat(p.DB()); err != nil {
		t.Fatalf("库文件没建：%v", err)
	}
	if fi, err := os.Stat(filepath.Join(root, "images", "origin")); err != nil || !fi.IsDir() {
		t.Fatal("images/origin 没建")
	}
	s, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if n, _ := s.Count(); n != 1 {
		t.Fatalf("落盘后重开还在：%d", n)
	}
}

func itoa(v int64) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}

// TestPruneOlderThanAndClearAll 按时间清理（收藏/置顶受保护）与清空全部。
func TestPruneOlderThanAndClearAll(t *testing.T) {
	s := newStore(t)
	var ids []int64
	for i := 0; i < 4; i++ {
		res, err := db.Upsert(s.DB, model.NewText("老条目"+itoa(int64(i))))
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, res.ID)
	}
	yes := true
	if err := db.UpdateMeta(s.DB, ids[0], db.MetaPatch{Pinned: &yes}); err != nil {
		t.Fatal(err)
	}

	// 把 cutoff 放到未来：除了受保护的那条，其余都该被删
	time.Sleep(5 * time.Millisecond)
	future := model.Now()
	deleted, err := s.PruneOlderThan(future)
	if err != nil {
		t.Fatalf("按时间清理失败：%v", err)
	}
	if deleted != 3 {
		t.Fatalf("应当删 3 条，实际 %d", deleted)
	}
	left, _ := db.Query(s.DB, "", db.Filter{}, db.Page{Limit: 10})
	if len(left) != 1 || left[0].ID != ids[0] {
		t.Fatalf("只该剩置顶那条：%+v", left)
	}

	// 清空全部：连置顶的也删
	cleared, err := s.ClearAll()
	if err != nil {
		t.Fatalf("清空失败：%v", err)
	}
	if cleared != 1 {
		t.Fatalf("应当清 1 条，实际 %d", cleared)
	}
	if n, _ := s.Count(); n != 0 {
		t.Fatalf("清空后还剩 %d 条", n)
	}
}

// TestBulkDeleteTx 批量删除走单事务：同一批数据，单事务要明显快于逐条事务。
//
// 别断言绝对毫秒数（机器一忙就翻倍，跑全量测试时最容易误报）：这里比的是**两种写法的比值**，
// 逐条事务每条都要 Begin/Commit，实测慢 3~4 倍。
func TestBulkDeleteTx(t *testing.T) {
	const n = 200
	fill := func(t *testing.T) (*Store, []int64) {
		t.Helper()
		s := newStore(t)
		ids := make([]int64, 0, n)
		for i := 0; i < n; i++ {
			stored, err := s.Record(Captured{Text: "批量删除样本 " + strconv.Itoa(i)})
			if err != nil {
				t.Fatalf("入库失败：%v", err)
			}
			ids = append(ids, stored[0].Result.ID)
		}
		return s, ids
	}

	bulkStore, bulkIDs := fill(t)
	start := time.Now()
	deleted, err := bulkStore.RemoveMany(bulkIDs)
	bulk := time.Since(start)
	if err != nil {
		t.Fatalf("批量删除失败：%v", err)
	}
	if deleted != len(bulkIDs) {
		t.Fatalf("应当删 %d 条，实际 %d", len(bulkIDs), deleted)
	}
	if left, _ := bulkStore.Count(); left != 0 {
		t.Fatalf("删完还剩 %d 条", left)
	}
	// 墓碑要一起写上，否则删除传不到对端（契约：删除靠墓碑传播）
	var tombs int
	if err := bulkStore.DB.QueryRow("SELECT count(*) FROM tombstones").Scan(&tombs); err != nil {
		t.Fatal(err)
	}
	if tombs != len(bulkIDs) {
		t.Fatalf("墓碑 %d 条，应当 %d 条", tombs, len(bulkIDs))
	}

	// 对照：逐条 Remove（每条一个事务）
	rowStore, rowIDs := fill(t)
	start = time.Now()
	for _, id := range rowIDs {
		if _, err := rowStore.Remove(id); err != nil {
			t.Fatal(err)
		}
	}
	perRow := time.Since(start)

	t.Logf("批量 %v / 逐条 %v（%.1f×）", bulk, perRow, float64(perRow)/float64(bulk))
	if bulk > perRow {
		t.Fatalf("单事务（%v）居然不比逐条（%v）快，说明批量路径又退回逐条事务了", bulk, perRow)
	}
}

// TestHistoryMaintenanceLeavesSnippetsAlone 裁剪与清空只动 items：片段条数一条不少。
func TestHistoryMaintenanceLeavesSnippetsAlone(t *testing.T) {
	s := newStore(t)
	if _, err := db.CreateSnippet(s.DB, "会议模板", "今天 {date} 开会"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateSnippet(s.DB, "邮件落款", "此致 敬礼"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if _, err := s.Record(Captured{Text: "历史 " + strconv.Itoa(i)}); err != nil {
			t.Fatal(err)
		}
	}

	items, err := s.Count()
	if err != nil {
		t.Fatalf("Count 出错：%v", err)
	}
	if items != 5 {
		t.Fatalf("前置：应当 5 条历史，实际 %d", items)
	}
	if _, err := s.Prune(2); err != nil {
		t.Fatalf("裁剪失败：%v", err)
	}
	if left, err := s.Count(); err != nil {
		t.Fatalf("Count 出错：%v", err)
	} else if left != 2 {
		t.Fatalf("裁剪后应当剩 2 条，实际 %d", left)
	}
	if n, err := db.CountSnippets(s.DB); err != nil {
		t.Fatalf("CountSnippets 出错：%v", err)
	} else if n != 2 {
		t.Fatalf("裁剪把片段带走了：%d", n)
	}

	// 用「比所有条目都晚」的 cutoff 清干净，为下面的 ClearAll 造出非空前提
	if _, err := s.PruneOlderThan("2999-01-01T00:00:00.000Z"); err != nil {
		t.Fatalf("按天清理失败：%v", err)
	}
	if left, err := s.Count(); err != nil {
		t.Fatalf("Count 出错：%v", err)
	} else if left != 0 {
		t.Fatalf("按天清理后应当清空历史，实际剩 %d", left)
	}
	if n, err := db.CountSnippets(s.DB); err != nil {
		t.Fatalf("CountSnippets 出错：%v", err)
	} else if n != 2 {
		t.Fatalf("按天清理把片段带走了：%d", n)
	}

	// ClearAll 要有东西可删才算被验到：再塞 3 条
	for i := 0; i < 3; i++ {
		if _, err := s.Record(Captured{Text: "清空前 " + strconv.Itoa(i)}); err != nil {
			t.Fatal(err)
		}
	}
	if items, err := s.Count(); err != nil {
		t.Fatalf("Count 出错：%v", err)
	} else if items != 3 {
		t.Fatalf("前置：清空前应当 3 条，实际 %d", items)
	}
	if _, err := s.ClearAll(); err != nil {
		t.Fatalf("清空失败：%v", err)
	}
	if n, err := db.CountSnippets(s.DB); err != nil {
		t.Fatalf("CountSnippets 出错：%v", err)
	} else if n != 2 {
		t.Fatalf("清空历史把片段带走了：%d", n)
	}
	if n, err := s.Count(); err != nil {
		t.Fatalf("Count 出错：%v", err)
	} else if n != 0 {
		t.Fatalf("历史没清干净：%d", n)
	}
}
