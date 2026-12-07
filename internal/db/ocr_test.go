package db

import (
	"testing"

	"clipnest/internal/model"
)

// TestOCRTextIsSearchable 识别出来的文字要能被搜索命中，而且不进同步包、不动排序时间。
func TestOCRTextIsSearchable(t *testing.T) {
	database := openTest(t)
	res, err := Upsert(database, model.NewImage("abc.png", 800, 600))
	if err != nil {
		t.Fatal(err)
	}
	before, _, _ := Get(database, res.ID)

	// 先别加：这时搜图里的字应当搜不到
	if got, _ := Query(database, "季度报表", Filter{}, DefaultPage); len(got) != 0 {
		t.Fatalf("还没识别就搜到了：%+v", got)
	}

	if err := SetOCRText(database, res.ID, "第三季度报表 收入增长 12%"); err != nil {
		t.Fatal(err)
	}
	got, err := Query(database, "季度报表", Filter{}, DefaultPage)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != res.ID {
		t.Fatalf("按识别文字搜不到：%+v", got)
	}
	// 短词走 LIKE 降级，也要能命中识别文字
	got, err = Query(database, "12%", Filter{}, DefaultPage)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != res.ID {
		t.Fatalf("短词降级没命中识别文字：%+v", got)
	}

	after, _, _ := Get(database, res.ID)
	if after.UpdatedAt != before.UpdatedAt {
		t.Fatalf("写识别文字不该动 updated_at（会让条目跳到列表最前）：%+v → %+v", before, after)
	}
	var metaAfter string
	if err := database.QueryRow("SELECT meta_at FROM items WHERE id = ?", res.ID).Scan(&metaAfter); err != nil {
		t.Fatal(err)
	}
	if metaAfter != before.UpdatedAt {
		t.Fatalf("写识别文字不该动 meta_at（会触发同步推送）：%q", metaAfter)
	}
	if OCRText(database, res.ID) == "" {
		t.Fatal("识别文字没存下来")
	}
}
