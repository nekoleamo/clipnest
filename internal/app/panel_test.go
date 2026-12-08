package app

import (
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"clipnest/internal/db"
	"clipnest/internal/model"
)

// TestToggleAction 快捷键三态：不可见就唤出、被盖住就拿到最前、在前面就收起。
func TestToggleAction(t *testing.T) {
	cases := []struct {
		visible, hidden bool
		want            panelAction
	}{
		{false, false, actShow},   // 收着：唤出
		{false, true, actShow},    // 收着且材质停画：仍是唤出
		{true, true, actRaise},    // 在屏上但被别的 app 盖住：拿到最前（这里以前误判成收起）
		{true, false, actDismiss}, // 就在前面：收起
	}
	for _, c := range cases {
		if got := toggleAction(c.visible, c.hidden); got != c.want {
			t.Fatalf("visible=%v hidden=%v：想要 %d，得到 %d", c.visible, c.hidden, c.want, got)
		}
	}
}

// TestSelectionKeepsID 采到新内容后选中行不变：按 ID 锚定，不按旧下标。
// 以前只夹下标，新条目插在最前面时选中就漂到下一条去了。
func TestSelectionKeepsID(t *testing.T) {
	a := newTestApp(t)
	for _, text := range []string{"最早一条", "中间一条", "最新一条"} {
		record(t, a, text)
	}
	tester := ui.NewTester(a.PanelView, 720, 560)
	tester.Frame()

	// 点中间那条，让选中既不在 0（新条目会插到前面）也不在末尾（删了会夹）
	if err := tester.Click("中间一条"); err != nil {
		t.Fatalf("点不到「中间一条」：%v", err)
	}
	tester.Frame()
	before, ok := a.Selected()
	if !ok {
		t.Fatal("点完应该有选中行")
	}

	record(t, a, "采集后新增的一条")
	tester.Frame()
	after, ok := a.Selected()
	if !ok {
		t.Fatal("刷新后选中丢了")
	}
	if after.ID != before.ID {
		t.Fatalf("采到新内容后选中漂了：id %d → %d", before.ID, after.ID)
	}
}

// TestNoteDebounced 备注边打字边落盘要防抖：改一个字不立刻写库，攒到 300ms 或显式 Flush 才写。
func TestNoteDebounced(t *testing.T) {
	a := newTestApp(t)
	id := record(t, a, "带备注防抖的条目")

	a.NoteChanged(id, "写到一半")
	if noteOf(t, a, id) != "" {
		t.Fatal("防抖窗口内不该已经落库")
	}
	if row, ok := a.Selected(); !ok || row.Note != "写到一半" {
		t.Fatal("内存里的行要立刻跟手（列表标与预览都看它）")
	}

	a.FlushNote()
	if got := noteOf(t, a, id); got != "写到一半" {
		t.Fatalf("Flush 后应当落库，实际 %q", got)
	}

	// 防抖到期自己也要落盘
	a.NoteChanged(id, "到期自动写")
	deadline := time.Now().Add(2 * time.Second)
	for noteOf(t, a, id) != "到期自动写" {
		if time.Now().After(deadline) {
			t.Fatal("等了 2 秒备注还没落盘")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestNoteFlushOnSwitch 切到别的条目（或收起面板）之前，上一条没落盘的备注不能丢。
func TestNoteFlushOnSwitch(t *testing.T) {
	a := newTestApp(t)
	first := record(t, a, "第一条")
	second := record(t, a, "第二条")

	a.NoteChanged(first, "第一条的备注")
	// 换条目：NoteValue 会先把上一条 flush 掉
	a.NoteValue(second, "")
	if got := noteOf(t, a, first); got != "第一条的备注" {
		t.Fatalf("切条目后上一条备注丢了：%q", got)
	}

	a.NoteChanged(second, "第二条的备注")
	a.ResetPanelState()
	if got := noteOf(t, a, second); got != "第二条的备注" {
		t.Fatalf("ResetPanelState 前应当 flush，实际 %q", got)
	}
}

// noteOf 读库里那条的备注原文。
func noteOf(t *testing.T, a *App, id int64) string {
	t.Helper()
	item, ok, err := db.Get(a.Store.DB, id)
	if err != nil || !ok {
		return ""
	}
	return item.Note
}

// TestSearchGeneration 连打两次搜索只应用最后一次；过期结果回来时整份丢掉。
func TestSearchGeneration(t *testing.T) {
	a := newTestApp(t)
	record(t, a, "苹果 一条")
	record(t, a, "香蕉 一条")

	a.SetQueryTyped("苹果")
	first := a.SearchGen()
	a.SetQueryTyped("香蕉") // 还没查就又打了字
	if a.SearchGen() == first {
		t.Fatal("打字应当换搜索代号")
	}

	// 第一次的结果姗姗来迟：代已经过期，必须整份丢掉（不能把列表盖回旧词的结果）
	a.applySearchResult(first, "苹果", 0, "", PageSize,
		queryResult{rows: []Row{{ID: 1, Content: "苹果 一条"}}, total: 1})
	if rows := a.Rows(); len(rows) != 2 {
		t.Fatalf("过期结果被应用了：%d 行", len(rows))
	}

	// Flush 是同步路径：回车/收起面板前必须立刻拿到最新一份
	a.FlushTypedQuery()
	if q := a.Query(); q != "香蕉" {
		t.Fatalf("搜索词 %q", q)
	}
	rows := a.Rows()
	if len(rows) != 1 || !strings.Contains(rows[0].Content, "香蕉") {
		t.Fatalf("最新一次搜索的结果不对：%+v", rows)
	}
}

// TestTypedSearchDebounced 打字防抖：停手之后结果自己落到列表上（不需要额外刷新）。
func TestTypedSearchDebounced(t *testing.T) {
	a := newTestApp(t)
	record(t, a, "苹果 一条")
	record(t, a, "香蕉 一条")

	a.SetQueryTyped("香蕉")
	deadline := time.Now().Add(3 * time.Second)
	for {
		rows := a.Rows()
		if len(rows) == 1 && strings.Contains(rows[0].Content, "香蕉") {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("防抖到期后没查到：%+v", rows)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestTimeFilterBoundaries 时间筛选的边界：今天只收 [本地今天 00:00, 明天 00:00)。
// 昨天最后一毫秒那条不能混进来，今天 00:00 整那条必须进来（跨天与夏令时都不留空档）。
func TestTimeFilterBoundaries(t *testing.T) {
	a := newTestApp(t)
	now := time.Now().In(time.Local)
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.Local)

	yesterday := record(t, a, "昨天最后一刻")
	today := record(t, a, "今天零点整")
	setUpdatedAt(t, a, yesterday, day.Add(-time.Millisecond))
	setUpdatedAt(t, a, today, day)

	a.SetTimeFilter(timeToday)
	rows := a.Rows()
	if len(rows) != 1 || rows[0].ID != today {
		t.Fatalf("今天这一档应当只命中今天零点那条：%+v", rows)
	}

	// 自定义区间含首含尾：昨天到今天应当两条都在
	a.SetTimeRange(day.AddDate(0, 0, -1).Format("2006-01-02"), day.Format("2006-01-02"))
	if rows := a.Rows(); len(rows) != 2 {
		t.Fatalf("自定义区间应当两条都在：%d 条", len(rows))
	}
	// 只到昨天：今天那条排在外
	a.SetTimeRange(day.AddDate(0, 0, -1).Format("2006-01-02"), day.AddDate(0, 0, -1).Format("2006-01-02"))
	if rows := a.Rows(); len(rows) != 1 || rows[0].ID != yesterday {
		t.Fatalf("只查昨天应当命中昨天那条：%+v", rows)
	}
	// 回到全部
	a.SetTimeFilter(timeAll)
	if rows := a.Rows(); len(rows) != 2 {
		t.Fatalf("全部时间应当两条都在：%d", len(rows))
	}
}

// setUpdatedAt 直接把某条的 updated_at 挪到指定时刻（测边界用）。
func setUpdatedAt(t *testing.T, a *App, id int64, at time.Time) {
	t.Helper()
	if _, err := a.Store.DB.Exec("UPDATE items SET updated_at = ?, meta_at = ? WHERE id = ?",
		at.UTC().Format(model.TimeLayout), at.UTC().Format(model.TimeLayout), id); err != nil {
		t.Fatal(err)
	}
}

// TestSlotBadgeStaysOnOneLine 「⌘1」/「Ctrl+1」角标要在同一行里显示完整。
// 之前给了 12pt 固定宽度，⌘ 与数字会被折成两行（截图里看得很明显）；
// 宽度只按 macOS 的「⌘1」算也不行——Windows 的「Ctrl+1」要 30pt 以上才不折行。
func TestSlotBadgeStaysOnOneLine(t *testing.T) {
	a := newTestApp(t)
	for i := 0; i < 3; i++ {
		record(t, a, "条目 "+itoa64(int64(i)))
	}
	// 720 走两行式（view.go 的第二行角标），540 走 compactRows 单行式：两处都改过宽度，都要测
	for _, w := range []int{720, 540} {
		tester := ui.NewTester(a.PanelView, w, 560)
		tester.Frame()
		tester.Frame()

		rect, ok := tester.Find(Slot(0))
		if !ok {
			t.Fatalf("%d 宽：没渲染出角标 %q", w, Slot(0))
		}
		// 单行高度：10pt 字 + 行高不会超过 16pt；折成两行会翻倍
		if rect.H > 16 {
			t.Fatalf("%d 宽：角标 %q 折行了：高 %.0f", w, Slot(0), rect.H)
		}
		// ui.Text 的 Width(n) 会把盒子宽度钉成 n，所以这里能真的验到 view.go 传的宽度
		if rect.W != slotWidth() {
			t.Fatalf("%d 宽：角标实际宽 %.0f，与 slotWidth()=%.0f 不一致（是不是又退回硬编码了）", w, rect.W, slotWidth())
		}
	}

	// 非 darwin 的「Ctrl+1」比「⌘1」宽得多：22 会折两行，所以单独渲染一次把宽度钉住
	vt := ui.NewTester(func(c *ui.Context) {
		ui.Row(c).Children(func() {
			ui.Text(c, "Ctrl+1").FontSize(fsTiny).Width(slotWidthFor("Ctrl+1"))
		})
	}, 160, 60)
	vt.Frame()
	r2, ok := vt.Find("Ctrl+1")
	if !ok {
		t.Fatal("没渲染出「Ctrl+1」角标")
	}
	if r2.H > 16 {
		t.Fatalf("「Ctrl+1」角标折行了：高 %.0f（slotWidthFor 给的宽度不够）", r2.H)
	}
}
