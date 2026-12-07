package app

import (
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"

	"clipnest/internal/db"
)

// TestSnippetPlaceholderOnPaste 占位符只在粘贴/复制那一刻替换，库里与列表里永远是模板原文。
func TestSnippetPlaceholderOnPaste(t *testing.T) {
	a := newTestApp(t)
	if _, err := db.CreateSnippet(a.Store.DB, "会议模板", "今天 {date} 开会"); err != nil {
		t.Fatal(err)
	}
	a.SetMode(modeSnippets)
	if got := a.snippetRowCount(); got != 1 {
		t.Fatalf("片段列表 %d 条", got)
	}

	var copied string
	a.probe.snippet = func(text string) { copied = text }
	if !a.CopySnippet() {
		t.Fatal("复制失败")
	}
	if strings.Contains(copied, "{date}") {
		t.Fatalf("复制出来的还是模板：%q", copied)
	}
	if !strings.Contains(copied, "今天 ") {
		t.Fatalf("复制内容不对：%q", copied)
	}

	// 库里仍然是模板原文
	list, err := db.ListSnippets(a.Store.DB, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Body != "今天 {date} 开会" {
		t.Fatalf("库里被写成了替换后的文本：%+v", list)
	}
}

// TestSnippetEditorSaves 新建/编辑走同一套草稿：保存后回列表，空名字报错。
func TestSnippetEditorSaves(t *testing.T) {
	a := newTestApp(t)
	a.SetMode(modeSnippets)

	a.StartSnippetCreate()
	edit := a.SnippetEdit()
	edit.name = "邮件签名"
	edit.body = "此致\n敬礼"
	if !a.SaveSnippetEdit() {
		t.Fatalf("保存失败：%s", edit.err)
	}
	if got := a.snippetRowCount(); got != 1 {
		t.Fatalf("保存后片段数 %d", got)
	}

	// 编辑现有的
	a.SelectSnippet(0)
	a.StartSnippetEdit()
	edit = a.SnippetEdit()
	if edit.name != "邮件签名" {
		t.Fatalf("编辑器没带出原文：%+v", edit)
	}
	edit.body = "此致 敬礼（改）"
	if !a.SaveSnippetEdit() {
		t.Fatal("改完保存失败")
	}
	list, _ := db.ListSnippets(a.Store.DB, "")
	if len(list) != 1 || list[0].Body != "此致 敬礼（改）" {
		t.Fatalf("没改成功：%+v", list)
	}

	// 空名字：不保存、报错
	a.StartSnippetCreate()
	a.SnippetEdit().name = "   "
	a.SnippetEdit().body = "正文"
	if a.SaveSnippetEdit() {
		t.Fatal("空名字不该保存成功")
	}
	if a.SnippetEdit().err == "" {
		t.Fatal("空名字要给出错误提示")
	}
}

// TestSnippetModeSwitchAndDelete 模式切换、删除（软删后列表里就没了）。
func TestSnippetModeSwitchAndDelete(t *testing.T) {
	a := newTestApp(t)
	record(t, a, "一条历史")
	if _, err := db.CreateSnippet(a.Store.DB, "要删的片段", "正文"); err != nil {
		t.Fatal(err)
	}

	a.SetMode(modeSnippets)
	if a.mode() != modeSnippets {
		t.Fatal("没切到片段模式")
	}
	if !a.DeleteSelectedSnippet() {
		t.Fatal("删除失败")
	}
	if got := a.snippetRowCount(); got != 0 {
		t.Fatalf("删完还剩 %d 条", got)
	}

	// 切回历史：历史条目还在（片段是另一张表，互不影响）
	a.SetMode(modeHistory)
	if rows := a.Rows(); len(rows) != 1 {
		t.Fatalf("历史条目被带走了：%d", len(rows))
	}
}

// TestSnippetListRenders 片段列表与右栏都渲染得出来（不裁切、能看到编辑入口）。
func TestSnippetListRenders(t *testing.T) {
	a := newTestApp(t)
	if _, err := db.CreateSnippet(a.Store.DB, "值班表", "今天 {date} 值班"); err != nil {
		t.Fatal(err)
	}
	a.SetMode(modeSnippets)

	tester := ui.NewTester(a.PanelView, 720, 560)
	tester.Frame()
	tester.Frame()
	for _, want := range []string{"值班表", "复制", "粘贴", "编辑", "删除"} {
		if _, ok := tester.Find(want); !ok {
			t.Fatalf("片段面板里找不到「%s」", want)
		}
	}
	if _, ok := tester.Find("含占位符"); !ok {
		t.Fatal("含占位符的片段要在列表里标出来")
	}
}
