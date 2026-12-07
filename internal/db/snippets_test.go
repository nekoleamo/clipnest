package db

import (
	"testing"

	"clipnest/internal/model"
)

// TestSnippetCRUD 新建/改/软删/列表：软删之后列表里看不到，但墓碑还在（同步要用）。
func TestSnippetCRUD(t *testing.T) {
	database := openTest(t)
	id, err := CreateSnippet(database, "  会议模板  ", "  今天 {date} 开会  ")
	if err != nil {
		t.Fatal(err)
	}
	list, err := ListSnippets(database, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 {
		t.Fatalf("条数 %d", len(list))
	}
	if list[0].Name != "会议模板" || list[0].Body != "今天 {date} 开会" {
		t.Fatalf("首尾空白没清掉：%+v", list[0])
	}
	if list[0].SID == "" {
		t.Fatal("新建的片段要有 sid（跨设备稳定标识）")
	}

	// 改名 + 改正文：meta_at 必须往前走，否则对端会当成「不比本地新」
	before := list[0].MetaAt
	if err := UpdateSnippet(database, id, "会议模板 v2", "改到 {time}"); err != nil {
		t.Fatal(err)
	}
	got, ok, err := GetSnippet(database, id)
	if err != nil || !ok {
		t.Fatalf("读不回来：%v", err)
	}
	if got.Name != "会议模板 v2" || got.Body != "改到 {time}" {
		t.Fatalf("没改成功：%+v", got)
	}
	if got.MetaAt <= before {
		t.Fatalf("meta_at 没往前走：%q → %q", before, got.MetaAt)
	}

	// 空名字不许建
	if _, err := CreateSnippet(database, "   ", "正文"); err == nil {
		t.Fatal("空名字应当报错")
	}

	// 软删：列表看不到，墓碑还在
	if err := DeleteSnippet(database, id); err != nil {
		t.Fatal(err)
	}
	if list, _ := ListSnippets(database, ""); len(list) != 0 {
		t.Fatalf("删掉之后列表里还有 %d 条", len(list))
	}
	if n, _ := CountSnippets(database); n != 0 {
		t.Fatalf("现存条数 %d", n)
	}
	tomb, ok, err := GetSnippet(database, id)
	if err != nil || !ok {
		t.Fatal(err)
	}
	if tomb.DeletedAt == "" {
		t.Fatal("软删要保持墓碑（deleted_at）")
	}
}

// TestSnippetSearchAndOrder 搜索按名字/正文子串，列表按 updated_at 倒序。
func TestSnippetSearchAndOrder(t *testing.T) {
	database := openTest(t)
	if _, err := CreateSnippet(database, "邮件签名", "此致 敬礼"); err != nil {
		t.Fatal(err)
	}
	if _, err := CreateSnippet(database, "值班表", "今天 {date} 值班"); err != nil {
		t.Fatal(err)
	}
	got, err := ListSnippets(database, "值班")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Name != "值班表" {
		t.Fatalf("按名字搜不到：%+v", got)
	}
	got, err = ListSnippets(database, "敬礼")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Name != "邮件签名" {
		t.Fatalf("按正文搜不到：%+v", got)
	}
}

// TestSnippetTombstonePrune 太老的墓碑可以清（对端早该收到了）。
func TestSnippetTombstonePrune(t *testing.T) {
	database := openTest(t)
	id, err := CreateSnippet(database, "临时", "正文")
	if err != nil {
		t.Fatal(err)
	}
	if err := DeleteSnippet(database, id); err != nil {
		t.Fatal(err)
	}
	n, err := PruneSnippetTombstones(database, "2999-01-01T00:00:00.000Z")
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("清了 %d 条，期望 1 条", n)
	}
	if _, ok, _ := GetSnippet(database, id); ok {
		t.Fatal("墓碑没清掉")
	}
}

// TestSnippetNotTouchedByHistoryMaintenance 裁剪/清空历史都不该碰片段。
func TestSnippetNotTouchedByHistoryMaintenance(t *testing.T) {
	database := openTest(t)
	if _, err := CreateSnippet(database, "片段", "正文"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := Upsert(database, model.NewText("历史 "+itoa(i))); err != nil {
			t.Fatal(err)
		}
	}
	// 清空历史（db 层按表清，片段是另一张表，天然不受影响——这条断言防的是以后有人图省事并表）
	if _, err := database.Exec("DELETE FROM items"); err != nil {
		t.Fatal(err)
	}
	if n, _ := CountSnippets(database); n != 1 {
		t.Fatalf("片段被历史维护带走了：%d", n)
	}
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for i > 0 {
		b = append([]byte{byte('0' + i%10)}, b...)
		i /= 10
	}
	return string(b)
}
