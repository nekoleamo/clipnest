// 片段库的面板入口：列表、编辑器与「复制/粘贴时替换占位符」。
//
// 与历史列表共用中间那块地方（左栏列表 + 右栏卡片），但状态独立：
// 片段有自己的选中、搜索词与编辑器草稿，切回历史时不受影响。
package app

import (
	"fmt"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"

	"clipnest/internal/clip"
	"clipnest/internal/db"
	"clipnest/internal/model"
	"clipnest/internal/snippet"
)

// 面板的两种模式。
const (
	modeHistory = iota
	modeSnippets
)

// ModeSnippets 把片段模式暴露给 uishot（同包内的常量在外面用不了）。
const ModeSnippets = modeSnippets

// snippetEdit 是片段编辑器草稿（视图每帧重建，不能绑局部变量）。
type snippetEdit struct {
	on   bool
	id   int64 // 0 = 新建
	name string
	body string
	err  string
}

// snippetView 是右栏选中/编辑状态（面板 Hide 不销毁，切换时 ResetPanelState 清掉）。
func (a *App) mode() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.panelMode
}

// SetMode 切换「历史 / 片段」，切完重查。
func (a *App) SetMode(mode int) {
	a.mu.Lock()
	a.panelMode = mode
	a.snipSel = 0
	a.snipEdit = snippetEdit{}
	a.mu.Unlock()
	if mode == modeSnippets {
		a.loadSnippets()
		return
	}
	a.Refresh()
}

// loadSnippets 重查片段列表（搜索词用同一个搜索框）。
func (a *App) loadSnippets() {
	a.mu.Lock()
	q := a.query
	a.mu.Unlock()

	list, err := db.ListSnippets(a.Store.DB, q)
	if err != nil {
		logf("SNIPPET list failed: %v", err)
		a.SetStatus("❌ 读片段失败：" + err.Error())
		return
	}
	a.mu.Lock()
	a.snippets = list
	if a.snipSel >= len(list) {
		a.snipSel = max(0, len(list)-1)
	}
	a.mu.Unlock()
	a.invalidate()
}

// Snippets 返回片段列表的副本（视图用）。
func (a *App) Snippets() []db.Snippet {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]db.Snippet(nil), a.snippets...)
}

// SnippetSelection 返回当前位置与总数。
func (a *App) SnippetSelection() (int, int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.snipSel, len(a.snippets)
}

// SelectSnippet 选中第 i 条片段。
func (a *App) SelectSnippet(i int) {
	a.mu.Lock()
	if i >= 0 && i < len(a.snippets) {
		a.snipSel = i
	}
	a.mu.Unlock()
	a.invalidate()
}

// SelectedSnippet 取当前选中的片段。
func (a *App) SelectedSnippet() (db.Snippet, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.snipSel < 0 || a.snipSel >= len(a.snippets) {
		return db.Snippet{}, false
	}
	return a.snippets[a.snipSel], true
}

// SnippetEdit 返回编辑器草稿（视图绑定它）。
func (a *App) SnippetEdit() *snippetEdit {
	a.mu.Lock()
	defer a.mu.Unlock()
	return &a.snipEdit
}

// StartSnippetCreate 打开编辑器建一条新的。
func (a *App) StartSnippetCreate() {
	a.mu.Lock()
	a.snipEdit = snippetEdit{on: true}
	a.mu.Unlock()
	a.invalidate()
}

// StartSnippetEdit 编辑选中的那条。
func (a *App) StartSnippetEdit() {
	s, ok := a.SelectedSnippet()
	if !ok {
		return
	}
	a.mu.Lock()
	a.snipEdit = snippetEdit{on: true, id: s.ID, name: s.Name, body: s.Body}
	a.mu.Unlock()
	a.invalidate()
}

// CancelSnippetEdit 关掉编辑器（不保存）。
func (a *App) CancelSnippetEdit() {
	a.mu.Lock()
	a.snipEdit = snippetEdit{}
	a.mu.Unlock()
	a.invalidate()
}

// SaveSnippetEdit 保存编辑器里的内容：id 为 0 就新建，否则改现有的。
func (a *App) SaveSnippetEdit() bool {
	a.mu.Lock()
	edit := a.snipEdit
	a.mu.Unlock()

	var err error
	if edit.id == 0 {
		_, err = db.CreateSnippet(a.Store.DB, edit.name, edit.body)
	} else {
		err = db.UpdateSnippet(a.Store.DB, edit.id, edit.name, edit.body)
	}
	if err != nil {
		a.mu.Lock()
		a.snipEdit.err = err.Error()
		a.mu.Unlock()
		a.invalidate()
		return false
	}
	a.mu.Lock()
	a.snipEdit = snippetEdit{}
	a.mu.Unlock()
	a.loadSnippets()
	a.SetStatus("✅ 片段已保存")
	return true
}

// DeleteSelectedSnippet 删掉选中的片段（软删，删除会同步给对端）。
func (a *App) DeleteSelectedSnippet() bool {
	s, ok := a.SelectedSnippet()
	if !ok {
		return false
	}
	if err := db.DeleteSnippet(a.Store.DB, s.ID); err != nil {
		a.SetStatus("❌ 删除失败：" + err.Error())
		return false
	}
	a.loadSnippets()
	a.SetStatus("已删除片段（对端下次同步会一起删掉）")
	return true
}

// snippetText 是「粘贴/复制时才算」的最终文本：占位符在这里、也只在这里替换。
func snippetText(s db.Snippet) string {
	return snippet.Expand(s.Body, time.Now())
}

// CopySnippet 把片段（替换后）写进剪贴板，不粘贴。
func (a *App) CopySnippet() bool {
	s, ok := a.SelectedSnippet()
	if !ok {
		return false
	}
	text := snippetText(s)
	if a.probe.snippet != nil {
		a.probe.snippet(text)
		return true
	}
	item := model.Item{Kind: model.KindText, Content: text, ContentHash: model.ContentHash(model.KindText, text)}
	hashes, err := clip.WriteBack(item, a.Paths)
	if err != nil {
		a.SetStatus("❌ " + err.Error())
		return false
	}
	a.Guard.Expect(hashes...)
	a.SetStatus("已复制片段「" + s.Name + "」")
	return true
}

// PasteSnippet 把片段（替换后）写进剪贴板并发粘贴键——与历史条目的回车同一个手感。
func (a *App) PasteSnippet() bool {
	s, ok := a.SelectedSnippet()
	if !ok {
		return false
	}
	text := snippetText(s)
	if a.probe.snippet != nil {
		a.probe.snippet(text)
		return true
	}
	item := model.Item{Kind: model.KindText, Content: text, ContentHash: model.ContentHash(model.KindText, text)}
	hashes, err := clip.WriteBack(item, a.Paths)
	if err != nil {
		a.SetStatus("❌ " + err.Error())
		return false
	}
	a.Guard.Expect(hashes...)
	a.Dismiss()
	pasteAfterWriteBack()
	return true
}

// MoveSnippetSel 键盘上下移动片段选中。
func (a *App) MoveSnippetSel(delta int) {
	a.mu.Lock()
	next := a.snipSel + delta
	if next < 0 {
		next = 0
	}
	if next > len(a.snippets)-1 {
		next = len(a.snippets) - 1
	}
	if next >= 0 {
		a.snipSel = next
	}
	a.mu.Unlock()
	a.invalidate()
}

// snippetSummary 是列表里那一行的摘要：压掉换行，截前 N 个字。
func snippetSummary(body string) string {
	flat := strings.Join(strings.Fields(body), " ")
	r := []rune(flat)
	if len(r) > 80 {
		return string(r[:80]) + "…"
	}
	return flat
}

// snippetPlaceholderHint 是编辑器下面那行说明。
const snippetPlaceholderHint = "占位符：" + snippet.Vars

// snippetRowCount 让状态栏能显示「片段 N 条」。
func (a *App) snippetRowCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.snippets)
}

// snippetListView 是片段列表（左栏）：名字 + 正文摘要，两行式与历史行同款。
func (a *App) snippetListView(c *ui.Context, l panelLayout) {
	th := themeFor(c)
	pal := colorsOf(c)
	list := a.Snippets()
	sel, _ := a.SnippetSelection()

	ui.Column(c).Fill().Children(func() {
		scroll := ui.Scroll(c).Grow(1).TrackScroll(&a.ListScroll)
		scroll.Children(func() {
			ui.Column(c).Fill().Gap(2).Children(func() {
				if len(list) == 0 {
					ui.Column(c).Fill().Justify(ui.Center).AlignItems(ui.Center).Gap(4).Children(func() {
						ui.Text(c, "还没有片段").FontSize(fsBody).TextColor(th.TextMuted)
						ui.Text(c, "点上面的「＋ 新建片段」，把常粘的那几句话存进来").FontSize(fsCaption).TextColor(th.TextMuted)
					})
					return
				}
				for i := range list {
					index := i
					sn := list[i]
					bg := ui.Transparent
					fg := th.Text
					if index == sel {
						bg = th.Accent.Alpha(0.16)
					}
					var el ui.Element
					el = ui.Column(c).Key(fmt.Sprintf("snip-%d", sn.ID)).Radius(rField).
						Padding(sp1, 4).Background(bg).
						OnClick(func() { a.later(func() { a.SelectSnippet(index) }) })
					if el.Hovered() && index != sel {
						el.Background(pal.hover)
					}
					if el.DoubleClicked() {
						a.later(func() {
							a.SelectSnippet(index)
							a.PasteSnippet()
						})
					}
					el.Children(func() {
						ui.Row(c).Fill().Gap(sp2).AlignItems(ui.Center).Children(func() {
							if index == sel {
								ui.Box(c).Size(3, rowMarkLineH+6).Radius(2).Background(th.AccentText)
							}
							ui.Column(c).Grow(1).Gap(2).Children(func() {
								ui.Row(c).FillWidth().Gap(sp1).AlignItems(ui.Center).Children(func() {
									ui.Text(c, sn.Name).FontSize(fsFootnote).TextColor(fg).Grow(1).Ellipsis("…")
								})
								meta := metaColor(fg, th, index == sel)
								ui.Row(c).FillWidth().Gap(sp1).Height(rowMarkLineH).AlignItems(ui.Center).Children(func() {
									ui.Text(c, "片段").FontSize(fsTiny).TextColor(meta)
									if snippet.Template(sn.Body) {
										ui.Text(c, "含占位符").FontSize(fsTiny).TextColor(meta)
									}
									ui.Text(c, model.RelativeTime(sn.UpdatedAt)).FontSize(fsTiny).TextColor(meta)
								})
							})
						})
					})
					if index == 0 && len(list) == 1 {
						_ = l // 窄面板下同样的行结构够用，列表这里不需要额外分档
					}
				}
			})
		})
	})
}

// snippetPreviewView 是片段右栏：模板原文 + 占位符说明 + 复制/粘贴/编辑/删除，编辑态换成表单。
func (a *App) snippetPreviewView(c *ui.Context, l panelLayout) {
	th := themeFor(c)
	pal := colorsOf(c)
	edit := a.SnippetEdit()

	card := ui.Column(c).Width(l.previewW).Fill().Gap(sp2).
		Padding(sp3).Background(pal.panel).Radius(rPanel).Border(1, pal.hairline)

	if edit.on {
		card.Children(func() {
			ui.Text(c, "片段").FontSize(fsCaption).TextColor(th.TextMuted)
			ui.TextInput(c, &edit.name).Placeholder("名字（列表里显示这个）").FontSize(fsBody)
			ui.TextArea(c, &edit.body).Grow(1).MinHeight(120).FontSize(fsFootnote).
				Placeholder("模板正文；{date} {time} {datetime} 会在粘贴时替换")
			ui.Text(c, snippetPlaceholderHint).FontSize(fsTiny).TextColor(th.TextMuted).Wrap()
			if edit.err != "" {
				ui.Text(c, "❌ "+edit.err).FontSize(fsCaption).TextColor(th.Danger)
			}
			ui.Row(c).Gap(sp2).Children(func() {
				if ui.PrimaryButton(c, "保存").Clicked() {
					a.later(func() { a.SaveSnippetEdit() })
				}
				if ui.Button(c, "取消").Clicked() {
					a.later(a.CancelSnippetEdit)
				}
			})
		})
		a.runPending()
		return
	}

	sn, ok := a.SelectedSnippet()
	if !ok {
		card.Children(func() {
			ui.Text(c, "还没有选中片段").FontSize(fsCaption).TextColor(th.TextMuted)
		})
		return
	}
	card.Children(func() {
		ui.Text(c, sn.Name).FontSize(fsTitle).TextColor(th.Text).Wrap()
		ui.Text(c, "更新于 "+model.DateTime(sn.UpdatedAt)).FontSize(fsTiny).TextColor(th.TextMuted)
		ui.Divider(c)
		// 正文按模板原文显示（替换只发生在复制/粘贴那一刻）
		ui.Scroll(c).Grow(1).KeepScrollbars(true).Children(func() {
			ui.Text(c, sn.Body).FontSize(fsFootnote).TextColor(th.Text).Wrap()
		})
		ui.Text(c, snippetPlaceholderHint).FontSize(fsTiny).TextColor(th.TextMuted).Wrap()
		ui.Row(c).Height(hSM).Gap(sp1).AlignItems(ui.Center).Children(func() {
			iconAction(c, th, IconCopy, "复制", func() { a.later(func() { a.CopySnippet() }) })
			if ui.Button(c, "粘贴").Clicked() {
				a.later(func() { a.PasteSnippet() })
			}
			if ui.Button(c, "编辑").Clicked() {
				a.later(a.StartSnippetEdit)
			}
			if ui.Button(c, "删除").Clicked() {
				a.later(func() { a.DeleteSelectedSnippet() })
			}
		})
	})
}
