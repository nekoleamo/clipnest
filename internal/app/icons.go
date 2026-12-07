package app

import (
	"sync"

	"github.com/egoist/mygo/ui"
)

// 右栏动作按钮用的小图标（内联 SVG，随文字色走）。
const (
	svgCopy   = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><rect x="9" y="9" width="12" height="12" rx="2"/><path d="M5 15V5a2 2 0 0 1 2-2h10"/></svg>`
	svgExport = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M12 16V4"/><path d="m7 9 5-5 5 5"/><path d="M4 16v2a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2v-2"/></svg>`

	// 列表行第二行的状态标记（替换 📌★🔒📝：emoji 跨端渲染不一致，与文字基线也对不齐）
	svgPin  = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round"><path d="M12 3v9"/><path d="m7.5 7 9 0"/><path d="m12 12-3.2 5.4A1 1 0 0 0 9.7 19h4.6a1 1 0 0 0 .9-1.6L12 12Z"/></svg>`
	svgStar = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="m12 3.6 2.6 5.3 5.9.9-4.3 4.1 1 5.8-5.2-2.7-5.2 2.7 1-5.8L3.5 9.8l5.9-.9Z"/></svg>`
	svgLock = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><rect x="4.5" y="10.5" width="15" height="9.5" rx="2"/><path d="M8 10.5V7.8a4 4 0 0 1 8 0v2.7"/></svg>`
	svgNote = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M4.5 5.5h15"/><path d="M4.5 10.5h15"/><path d="M4.5 15.5h9"/><path d="M4.5 20h6"/></svg>`
)

var (
	iconOnce   sync.Once
	IconCopy   *ui.SVG
	IconExport *ui.SVG
	IconPin    *ui.SVG
	IconStar   *ui.SVG
	IconLock   *ui.SVG
	IconNote   *ui.SVG
)

func loadIcons() {
	iconOnce.Do(func() {
		IconCopy, _ = ui.ParseSVG([]byte(svgCopy))
		IconExport, _ = ui.ParseSVG([]byte(svgExport))
		IconPin, _ = ui.ParseSVG([]byte(svgPin))
		IconStar, _ = ui.ParseSVG([]byte(svgStar))
		IconLock, _ = ui.ParseSVG([]byte(svgLock))
		IconNote, _ = ui.ParseSVG([]byte(svgNote))
	})
}

// 按钮尺寸统一：高 26、圆角 6、内边距 10、图标 13、文字 11、最小宽度 74。
// 跟设置窗里的 ui.Button 同一套观感（Surface 面 + 1px 边框 + 悬停变亮）。
const (
	actionBtnH   = 26
	actionBtnW   = 74
	actionBtnPad = 10
	actionIconSz = 13
)

// rowMarkSize 是列表行里状态标记图标的边长（跟 10pt 小字同一视觉高度）。
const rowMarkSize = 11

// rowMarks 返回这一行要画的状态标记，顺序固定：置顶 → 收藏 → 敏感 → 备注。
// 抽出来是为了让「哪条要带哪个标记」能被单测到（图标本身不是文本，测不了找字）。
func rowMarks(row Row) []*ui.SVG {
	loadIcons()
	var out []*ui.SVG
	if row.Pinned {
		out = append(out, IconPin)
	}
	if row.Favorite {
		out = append(out, IconStar)
	}
	if row.Sensitive {
		out = append(out, IconLock)
	}
	if row.Note != "" {
		out = append(out, IconNote)
	}
	return out
}

// rowMark 是列表行第二行的一个状态标记图标。
func rowMark(c *ui.Context, icon *ui.SVG, color ui.Color) {
	if icon == nil {
		return
	}
	ui.Icon(c, icon).Size(rowMarkSize, rowMarkSize).TextColor(color)
}

// iconAction 是「图标 + 文字」的小按钮，两个按钮尺寸与配色完全一致。
func iconAction(c *ui.Context, th *ui.Theme, icon *ui.SVG, label string, onClick func()) {
	loadIcons()
	// 图标与文字整体居中：Justify 居中 + 固定最小宽度
	btn := ui.Row(c).Height(actionBtnH).MinWidth(actionBtnW).
		Padding(actionBtnPad, 0).Gap(6).Radius(6).
		Border(1, th.Border).AlignItems(ui.Center).Justify(ui.Center).OnClick(onClick)
	// 悬停/按下反馈：自己按上一帧的状态着色（mygo 的 styleFn 不对外，行为一致即可）
	switch {
	case btn.Pressed():
		btn.Background(th.SurfacePressed)
	case btn.Hovered():
		btn.Background(th.SurfaceHover)
	default:
		btn.Background(th.Surface)
	}
	btn.Children(func() {
		if icon != nil {
			ui.Icon(c, icon).Size(actionIconSz, actionIconSz).TextColor(th.Text)
		}
		ui.Text(c, label).FontSize(fsCaption).TextColor(th.Text)
	})
}
