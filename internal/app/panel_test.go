package app

import (
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"clipnest/internal/db"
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
