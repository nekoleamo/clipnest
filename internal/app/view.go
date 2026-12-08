package app

import (
	"fmt"
	"os"
	"strings"
	"sync"

	"github.com/egoist/mygo/transfer"
	"github.com/egoist/mygo/ui"

	"clipnest/internal/model"
	"clipnest/internal/paste"
)

// 预览区宽度（点）与图片边界。
const (
	previewWidth = 260
	thumbSize    = 26
)

// bitmap 缓存：图片条目按文件路径缓存 GPU 位图（每帧解码会卡）。
//
// 淘汰用先进先出：满了就丢最早进来的那几张，而不是整表清空——
// 整表清空会让「滚大图列表」每 128 张就把可见的图全部重新解码一遍。
const bitmapCacheLimit = 128

var (
	bitmapMu    sync.Mutex
	bitmapMap   = map[string]*ui.Bitmap{}
	bitmapOrder []string
)

// bitmapFor 读并缓存一张位图；读不到就是 nil。
func bitmapFor(path string) *ui.Bitmap {
	bitmapMu.Lock()
	if b, ok := bitmapMap[path]; ok {
		bitmapMu.Unlock()
		return b
	}
	bitmapMu.Unlock()

	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	b, err := ui.DecodeBitmap(data)
	if err != nil {
		return nil
	}
	bitmapMu.Lock()
	if _, ok := bitmapMap[path]; !ok {
		for len(bitmapMap) >= bitmapCacheLimit && len(bitmapOrder) > 0 {
			oldest := bitmapOrder[0]
			bitmapOrder = bitmapOrder[1:]
			delete(bitmapMap, oldest)
		}
		bitmapMap[path] = b
		bitmapOrder = append(bitmapOrder, path)
	}
	bitmapMu.Unlock()
	return b
}

// bitmapCacheLen 是当前缓存条数（测试用）。
func bitmapCacheLen() int {
	bitmapMu.Lock()
	defer bitmapMu.Unlock()
	return len(bitmapMap)
}

// 右栏预览/大图窗用的另一套缓存：按**显示尺寸**解码（4K 原图整张解码 ≈44MB，
// 128 张就是几个 G），所以单独成池、池子也小得多。
//
// 为什么分池：预览池按窗口尺寸分档，拖动窗口会换档；把它们塞进缩略图那个 128 张的池子里，
// 每换一档就把缩略图全挤出去，列表跟着反复重解码。
const (
	previewCacheLimit = 8  // 一屏最多看得到几张预览，8 张够翻十来屏
	previewSideStep   = 64 // 档位粒度：窗口拖动时不至于每一像素都重解码
	previewScale      = 2  // Retina：显示尺寸（pt）要按 2 倍像素解码，不然发虚
)

var (
	previewMu    sync.Mutex
	previewMap   = map[string]*ui.Bitmap{}
	previewOrder []string
)

// previewBitmap 按显示边长解码并缓存一张位图；读不到就是 nil。
//
// maxSidePoints 是显示尺寸的较长边（pt）。实际按 2 倍像素、向上取整到 64 的倍数再去重，
// 同一张图在不同窗口宽度下最多只会多解一两次。
func previewBitmap(path string, maxSidePoints float32) *ui.Bitmap {
	side := bucketPreviewSide(maxSidePoints)
	key := fmt.Sprintf("%s@%d", path, side)

	previewMu.Lock()
	if b, ok := previewMap[key]; ok {
		previewMu.Unlock()
		return b
	}
	previewMu.Unlock()

	// 缩略图池里有就直接用（小图本来就不需要缩放）
	if b := bitmapFor(path); b != nil {
		if w, h := b.Size(); w <= side && h <= side {
			return b
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	b, err := ui.DecodeBitmapScaled(data, side)
	if err != nil {
		return nil
	}
	previewMu.Lock()
	if _, ok := previewMap[key]; !ok {
		for len(previewMap) >= previewCacheLimit && len(previewOrder) > 0 {
			oldest := previewOrder[0]
			previewOrder = previewOrder[1:]
			delete(previewMap, oldest)
		}
		previewMap[key] = b
		previewOrder = append(previewOrder, key)
	}
	previewMu.Unlock()
	return b
}

// bucketPreviewSide 把显示边长换成解码档位（2 倍像素、64 的倍数）。
func bucketPreviewSide(points float32) int {
	px := int(points)*previewScale + previewScale
	if px < previewSideStep {
		return previewSideStep
	}
	return (px + previewSideStep - 1) / previewSideStep * previewSideStep
}

// previewCacheLen 是预览池条数（测试用）。
func previewCacheLen() int {
	previewMu.Lock()
	defer previewMu.Unlock()
	return len(previewMap)
}

// panelView 是面板的视图函数。
func (a *App) panelView(c *ui.Context) {
	// 面板是否被别的窗口完全盖住：TogglePanel 靠它区分「在前面（该收起）」与
	// 「被盖住了（该拿到最前）」。框架只在视图问过 WindowHidden 之后才在
	// 「被盖住 / 重新露出」时各构建一帧，所以这里必须无条件问一次。
	a.panelHidden.Store(c.WindowHidden())
	th := themeFor(c)
	pal := colorsOf(c)
	// 面板是自绘的浮动窗：菜单也用窗口内画的那种，跟整体观感一致，
	// 而且不依赖 app 是否在前台（系统菜单在非激活的 accessory app 里弹不出来）
	// c.SetMenuPresentation(ui.PopoverMenus)

	root := ui.Column(c).Fill().Gap(sp2).Padding(sp3).Background(pal.canvas)
	root.Children(func() {
		// 顶部这条空白就是标题栏：按住拖可以移动面板（DragWindow 只认「最深命中元素」）
		// 顶部居中的小把手：按住可以拖面板（没有标题栏，靠它移动）
		ui.Row(c).Fill().Height(8).Justify(ui.Center).Children(func() {
			grip := ui.Box(c).Size(80, 14).Radius(7).Background(pal.hairlineStrong)
			if b := grip.Bounds(); b.W > 0 && os.Getenv("CLIPNEST_DEBUG_RECTS") != "" {
				px, py := 0, 0
				if w := a.panelWindow(); w != nil {
					px, py = w.Position()
				}
				logf("RECT grip win=(%d,%d) x=%.0f y=%.0f w=%.0f h=%.0f", px, py, b.X, b.Y, b.W, b.H)
			}
			grip.DragWindow()
		})
		if !paste.Trusted() && !a.Settings.HideAccessibilityHint {
			// FillWidth 而不是 Fill：在 Column 里 Fill 会连高度一起吃掉，
			// 把下面的搜索框/列表全顶到窗口外（测试里没 AX 授权就会踩到）
			ui.Row(c).FillWidth().Gap(6).Children(func() {
				ui.Text(c, "⚠️ 没有辅助功能授权，回车只复制不粘贴").
					FontSize(fsCaption).TextColor(th.Warning).Grow(1)
				grantBtn := ui.Button(c, "去授权")
				if b := grantBtn.Bounds(); b.W > 0 && os.Getenv("CLIPNEST_DEBUG_RECTS") != "" {
					logf("RECT grant x=%.0f y=%.0f w=%.0f h=%.0f", b.X, b.Y, b.W, b.H)
				}
				if grantBtn.Clicked() {
					a.Dismiss() // 面板是 layer=3 的浮动窗，先收起来别抢镜头
					a.RequestAccessibility()
				}
				if ui.Button(c, "忽略").Clicked() {
					a.HideAXHint()
				}
			})
		}
		// 布局跟着面板宽度走：窄了先去掉条数、再收窄预览、最后只留列表
		l := layoutFor(c.Root().Bounds().W)

		if sb := a.searchField(c).Bounds(); os.Getenv("CLIPNEST_DEBUG_RECTS") != "" {
			logf("DBG search=(%.1f,%.1f,%.1fx%.1f)", sb.X, sb.Y, sb.W, sb.H)
		}
		if fb := a.filterBar(c, l).Bounds(); os.Getenv("CLIPNEST_DEBUG_RECTS") != "" {
			logf("DBG filter=(%.1f,%.1f,%.1fx%.1f)", fb.X, fb.Y, fb.W, fb.H)
		}
		a.bindKeys(root, c)

		ui.Row(c).Grow(1).Gap(8).Children(func() {
			if a.mode() == modeSnippets {
				a.snippetListView(c, l)
				if l.showPreview {
					a.snippetPreviewView(c, l)
				}
				return
			}
			a.listView(c, l)
			if l.showPreview {
				a.previewView(c, l)
			}
		})

		sel, total := a.Selection()
		// 计数只在底栏右侧出现一次：以前挤在筛选栏右边（类型/时间/分组/全选都在那儿），
		// 窄面板第一个牺牲的就是它；底栏本来就有横贯整条的空白。
		countLabel := ""
		if a.mode() == modeSnippets {
			sel, total = a.SnippetSelection()
			if total > 0 {
				countLabel = fmt.Sprintf("%d/%d 个片段", min(sel, total-1)+1, total)
			}
		} else if dbTotal := a.Total(); dbTotal > 0 {
			loaded := len(a.Rows())
			countLabel = fmt.Sprintf("%d/%d 条", min(sel, int(dbTotal)-1)+1, dbTotal)
			if int64(loaded) < dbTotal {
				countLabel += fmt.Sprintf(" · 已加载 %d", loaded)
			}
		}
		hints := Hints()
		if l.compactHints {
			hints = CompactHints()
		}
		footer := hints
		if n := len(a.Marked()); n > 0 {
			footer = fmt.Sprintf("已选 %d 条 · %sD 删除 · Esc 取消 · ", n, ModPrefix()) + footer
		}
		if a.Paused() {
			footer = "⏸ 已暂停记录 · " + footer
		}
		if status := a.Status(); status != "" {
			footer = status + " · " + footer
		}
		// 底栏：只压一档中性叠色 + 顶边发丝线，别用实白底（深色背景下像贴了一条胶带）。
		// 文字用正文色 —— 之前用 TextMuted 时，画布一透就跟着糊。
		info := ui.Row(c).FillWidth().Gap(sp2).Padding(sp1, 4).Background(pal.hover).
			BorderWidth(1, 0, 0, 0).BorderColor(pal.hairline)
		info.Children(func() {
			ui.Text(c, footer).FontSize(fsCaption).TextColor(th.Text).Grow(1).Ellipsis("…")
			if countLabel != "" {
				ui.Text(c, countLabel).FontSize(fsTiny).TextColor(th.Text)
			}
		})
	})

	a.runPending()
}

// searchField 是搜索框（首次显示自动聚焦）；有内容时右侧出现清除按钮。
func (a *App) searchField(c *ui.Context) ui.Element {
	th := c.Theme()
	pal := colorsOf(c)
	q := a.Query()
	row := ui.Row(c).FillWidth().Gap(sp1)
	row.Children(func() {
		in := ui.TextInput(c, &q).
			Placeholder("搜索剪贴板历史…").
			FontSize(fsBody).
			Height(hMD).
			Padding(0, sp3). // 垂直 0、水平 12：文字、占位符与光标都从这条内边距之后开始
			Radius(rField).
			Grow(1).
			Background(pal.field).
			Border(1, pal.hairline).
			TextColor(th.Text).
			PlaceholderColor(pal.textMuted).
			CaretColor(th.Text).
			AutoFocus().
			Bind(&a.searchInput)
		if a.takeFocusSearchNext() {
			in.Focus() // 刚唤出：焦点放回搜索框，可以直接打字
		}
		a.bindSearchInput(&a.searchInput, c)
		if in.Changed() {
			typed := q
			a.later(func() { a.SetQueryTyped(typed) })
		}
		if in.Submitted() {
			a.later(func() {
				a.FlushTypedQuery() // 先把还没跑完的搜索落地，粘贴的必须是眼前这份列表里选中的
				if a.mode() == modeSnippets {
					a.PasteSnippet()
					return
				}
				if row, ok := a.Selected(); ok {
					a.Paste(row)
				}
			})
		}
		if q != "" {
			// 清空搜索：比「全选 + 删除」快，也比 Esc（会收起面板）温和
			if ui.Button(c, "✕").Clicked() {
				a.later(func() { a.ClearQuery() })
			}
		}
	})
	return row
}

// panelLayout 是依面板宽度算出来的布局取舍。
type panelLayout struct {
	showPreview   bool    // 右栏预览
	previewW      float32 // 预览栏宽度
	compactFilter bool    // 筛选标签用短文案
	compactHints  bool    // 底部提示用短文案
	compactRows   bool    // 列表行回落到单行（面板太窄时省纵向空间）
	filterWrap    bool    // 筛选栏拆两行（一行塞不下）
}

// layoutFor 按宽度决定放得下什么：720（默认）全给；窄了先省条数、再收预览，最后只留列表。
func layoutFor(w float32) panelLayout {
	l := panelLayout{showPreview: true, previewW: previewWidth}
	switch {
	case w < 560: // 只剩列表（类型分段 + 时间 + 分组一行放不下）
		l.showPreview = false
		l.compactFilter = true
		l.compactHints = true
		l.filterWrap = true
		l.compactRows = true // 两行式一行要 44pt，没预览栏时纵向很紧，回落单行
		l.filterWrap = true
	case w < 620: // 预览很窄，筛选与提示都用短文案
		l.previewW = 180
		l.compactFilter = true
		l.compactHints = true
		l.filterWrap = true
	case w < 700: // 预览收窄
		l.previewW = 220
		l.compactHints = true
	case w < 780: // 默认宽度：只把底栏提示缩短
		l.compactHints = true
	}
	return l
}

// filterBar 是搜索框下面那排筛选：类型分段 + 分组下拉。
func (a *App) filterBar(c *ui.Context, l panelLayout) ui.Element {
	th := c.Theme()
	kind, groupNow := a.FilterState()

	kindNow := kind
	labels := []string{"全部", "收藏", "置顶", "图片", "文件", "敏感"}
	if l.compactFilter {
		labels = []string{"全部", "收藏", "置顶", "图", "件", "敏感"} // 窄档用单字，emoji 跨端不一致
	}
	// 太窄时一行塞不下（6 个类型分段 + 时间 + 分组 ≈ 500pt），拆两行
	if l.filterWrap {
		col := ui.Column(c).Gap(6).DragWindow()
		col.Children(func() {
			a.filterFirst(c, l, kindNow, labels)
			if a.mode() != modeSnippets {
				a.filterSecond(c, l, groupNow, th)
			}
		})
		return col
	}
	// 这一行留白处可以拖着走（frameless 面板没有标题栏）
	bar := ui.Row(c).Height(26).Gap(8).AlignItems(ui.Center).DragWindow()
	bar.Children(func() {
		a.filterFirst(c, l, kindNow, labels)
		if a.mode() == modeSnippets {
			return
		}
		a.filterSecond(c, l, groupNow, th)
	})
	return bar
}

// filterFirst 是筛选栏的第一组：历史/片段开关 + 类型分段（片段模式下换成「新建片段」）。
func (a *App) filterFirst(c *ui.Context, l panelLayout, kindNow int, labels []string) {
	mode := a.mode()
	modeNow := mode
	if ui.Segmented(c, &modeNow, "历史", "片段").Changed() {
		m := modeNow
		a.later(func() { a.SetMode(m) })
	}
	if mode == modeSnippets {
		if ui.Button(c, "＋ 新建片段").Clicked() {
			a.later(a.StartSnippetCreate)
		}
		return
	}
	if ui.Segmented(c, &kindNow, labels...).Changed() {
		k := kindNow
		a.later(func() { a.SetKindFilter(k) })
	}
}

// filterSecond 是筛选栏的第二组：时间筛选 + 分组 + 撤销/全选/条数。
func (a *App) filterSecond(c *ui.Context, l panelLayout, groupNow string, th *ui.Theme) {
	{
		// 时间筛选：全部 / 今天 / 近 7 天 / 近 30 天 / 自定义
		timeNow, fromNow, toNow := a.TimeFilterState()
		choice := timeFilterLabels[timeNow]
		timeW := float32(112)
		if l.compactFilter {
			timeW = 88
		}
		ui.Select(c, &choice, timeFilterLabels).Width(timeW)
		if choice != timeFilterLabels[timeNow] {
			mode := TimeFilterOf(choice)
			a.later(func() {
				if mode == timeCustom {
					a.StartTimeCustom()
					return
				}
				a.SetTimeFilter(mode)
			})
		}
		if timeNow == timeCustom {
			// 自定义区间：两个日期输入（不弹日历：frameless 面板里的 popover 没实测过）
			df := ui.Row(c).Gap(4).AlignItems(ui.Center)
			df.Children(func() {
				ui.TextInput(c, &fromNow).Placeholder("起 2026-12-01").Width(96).FontSize(fsTiny)
				ui.Text(c, "→").FontSize(fsTiny).TextColor(th.TextMuted)
				ui.TextInput(c, &toNow).Placeholder("止 2026-12-07").Width(96).FontSize(fsTiny)
			})
			if fromNow != a.TimeFrom() || toNow != a.TimeTo() {
				f, t := fromNow, toNow
				a.later(func() { a.SetTimeRange(f, t) })
			}
		}
		groups := a.Groups()
		if len(groups) > 0 {
			names := make([]string, 0, len(groups)+2)
			names = append(names, "全部分组", "未分组")
			for _, g := range groups {
				names = append(names, g.Name)
			}
			current := "全部分组"
			switch groupNow {
			case "":
			case groupNone:
				current = "未分组"
			default:
				current = groupNow
			}
			choice := current
			selW := float32(140)
			if l.compactFilter {
				selW = 100
			}
			ui.Select(c, &choice, names).Width(selW)
			if choice != current {
				pick := choice
				a.later(func() {
					switch pick {
					case "全部分组":
						a.SetGroupFilter("")
					case "未分组":
						a.SetGroupFilter(groupNone)
					default:
						a.SetGroupFilter(pick)
					}
				})
			}
		}
		// 撤销删除：删完 10 秒内出现（⌘Z 在输入框里会被吃掉，所以必须有个看得见的按钮）
		if a.CanUndo() {
			if ui.Button(c, "撤销删除").Clicked() {
				a.later(func() { a.UndoDelete() })
			}
		}
		// 全选：⌘A 被搜索框吃掉了，这里给一个看得见的入口（有勾选时变成取消）
		if marked := len(a.Marked()); marked > 0 {
			if ui.Button(c, fmt.Sprintf("取消全选 (%d)", marked)).Clicked() {
				a.later(func() { a.ClearMarks() })
			}
		} else if len(a.Rows()) > 0 {
			if ui.Button(c, "全选").Clicked() {
				a.later(func() { a.MarkAllLoaded() })
			}
		}
		// 剩下的空白当窗口拖拽把手（比手指还好用，且点不到任何控件）
		ui.Box(c).Grow(1).FillHeight().DragWindow()
	}
}

// bindKeys 绑定面板的键盘动作（焦点在搜索框里也要能生效）。
func (a *App) bindKeys(root ui.Element, c *ui.Context) {
	rowAction := func(fn func(Row) bool) func() {
		return func() {
			if row, ok := a.Selected(); ok {
				fn(row)
			}
		}
	}

	root.OnShortcut(0, ui.KeyEscape, func() {
		if !a.ClearMarks() { // 有勾选的先取消勾选，再按一次才收起
			a.Dismiss()
		}
	})
	move := func(delta int) {
		if a.mode() == modeSnippets {
			a.MoveSnippetSel(delta)
			return
		}
		a.Move(delta)
	}
	root.OnShortcut(0, ui.KeyDown, func() { move(1) })
	root.OnShortcut(0, ui.KeyUp, func() { move(-1) })
	root.OnShortcut(0, ui.KeyRight, func() { move(1) })
	root.OnShortcut(0, ui.KeyLeft, func() { move(-1) })
	// ⌘N / ⌘C 在片段模式下是「新建 / 复制片段」
	root.OnShortcut(ui.Cmd, ui.KeyN, func() {
		if a.mode() == modeSnippets {
			a.StartSnippetCreate()
		}
	})
	root.OnShortcut(ui.Cmd, ui.KeyC, func() {
		if a.mode() == modeSnippets {
			a.CopySnippet()
			return
		}
		if row, ok := a.Selected(); ok {
			a.Copy(row)
		}
	})
	// Home/End 不绑：焦点几乎总在搜索框里，单行输入框会把这两个键当「光标到行首/行尾」吃掉，
	// root 上的绑定永远收不到（实测过）。翻页用 PgUp/PgDn，它们能穿过输入框。
	root.OnShortcut(0, ui.KeyPageUp, func() { a.MovePage(-1) })
	root.OnShortcut(0, ui.KeyPageDown, func() { a.MovePage(1) })
	root.OnShortcut(ui.Cmd, ui.KeyF, func() { a.FocusSearch() })
	// ⌘Z 不绑：焦点在搜索框里时它被输入框当作「撤销输入」吃掉（实测），
	// 撤销删除只走筛选栏那个「撤销删除」按钮（删完 10 秒内出现）。

	root.OnShortcut(ui.Cmd, ui.KeyD, func() {
		if a.mode() == modeSnippets {
			a.DeleteSelectedSnippet()
			return
		}
		if row, ok := a.Selected(); ok {
			a.DeleteMarked(row, true) // 有勾选就删勾选的，否则删当前这条
		}
	})
	// ⌘A 不绑：焦点在搜索框里时它被输入框当成「全选文本」吃掉（⇧⌘A 也一样），
	// 全选走右键菜单。勾选单靠 ⌘/Ctrl 点击。
	root.OnShortcut(ui.Cmd, ui.KeyP, rowAction(func(r Row) bool { return a.ToggleFlag(r, FlagPinned) }))
	root.OnShortcut(ui.Cmd, ui.KeyS, rowAction(func(r Row) bool { return a.ToggleFlag(r, FlagFavorite) }))
	root.OnShortcut(ui.Cmd, ui.KeyE, rowAction(func(r Row) bool { return a.ToggleFlag(r, FlagSensitive) }))
	root.OnShortcut(ui.Cmd, ui.KeyY, rowAction(func(r Row) bool { return a.Copy(r) }))
	// ⌥⏎：纯文本粘贴（富文本条目的降级入口）
	root.OnShortcut(ui.Alt, ui.KeyEnter, rowAction(func(r Row) bool { return a.PastePlain(r) }))
	root.OnShortcut(ui.Cmd, ui.KeyO, rowAction(func(r Row) bool {
		a.ExportTo(r) // 先选保存位置（与右键菜单「导出为文件…」一致）
		return true
	}))

	for i := 0; i < 9; i++ {
		slot := i
		key := digitKey(i + 1)
		if key == ui.KeyUnknown {
			continue
		}
		root.OnShortcut(ui.Cmd, key, func() {
			if a.SelectSlot(slot) {
				if row, ok := a.RowAt(slot); ok {
					a.Paste(row)
				}
			}
		})
	}
}

// slotWidthFor 是行内序号角标的宽度（10pt 字）。
//
// macOS 的「⌘1」约 16pt，22 够；Windows/Linux 的「Ctrl+1」有 6 个字符（约 28pt），
// 给 22 会折成两行——而两行式的第二行高度是固定的（rowMarkLineH），折行直接被裁掉。
func slotWidthFor(label string) float32 {
	if len([]rune(label)) > 2 {
		return 32
	}
	return 22
}

// slotWidth 是当前平台上序号角标的宽度。
func slotWidth() float32 { return slotWidthFor(Slot(0)) }

// rowMarkLineH 是列表行第二行的固定高度：两行式靠它稳住行高（图标与 10pt 小字都放进这条线里）。
const rowMarkLineH = 15

// metaColor 是列表行第二行的文字色：选中行用正文色，未选中用正文色的 72%——
// 毛玻璃合成到深色窗口上之后 62% 会糊，72% 还压得住「降噪」的目的（真机 + headless 合成各看过一次）。
func metaColor(fg ui.Color, th *ui.Theme, selected bool) ui.Color {
	if selected {
		return th.Text
	}
	return th.Text.Alpha(0.72)
}

// listView 是左栏列表。
func (a *App) listView(c *ui.Context, l panelLayout) {
	th := c.Theme()
	pal := colorsOf(c)
	q := a.Query()
	rows := a.Rows()
	sel, _ := a.Selection()

	var accY float32
	var selTop, selH float32
	// 标记集合一帧取一次：原来每行都 a.IsMarked(id)，200 行就是 200 次加锁
	markedSet := a.MarkedSet()
	ui.Column(c).Fill().Children(func() {
		scroll := ui.Scroll(c).Grow(1).TrackScroll(&a.ListScroll)
		b := scroll.Bounds()
		if b.H > 0 {
			// 窗口被拖动放大/缩小时视口会变：重新保证选中行露出来
			if a.listViewH != 0 && b.H != a.listViewH {
				a.requestScrollToSelection()
			}
			a.listViewH = b.H
		}
		if os.Getenv("CLIPNEST_DEBUG_RECTS") != "" {
			_, wh := 0, 0
			if w := a.panelWindow(); w != nil {
				_, wh = w.Size()
			}
			logf("DBG bounds scroll=(%.1f,%.1f,%.1fx%.1f) winH=%d viewH=%.1f",
				b.X, b.Y, b.W, b.H, wh, a.listViewH)
		}
		scroll.Children(func() {
			ui.Column(c).Fill().Gap(2).Children(func() {
				for i := range rows {
					index := i
					row := rows[i]
					// 行底透明：画布（以及它背后的毛玻璃材质）透上来，层次靠选中/勾选叠色
					bg := ui.Transparent
					if index == sel {
						// 整行铺满强调色对毛玻璃太压（材质全被盖住），改成淡色底 + 左侧强调条
						bg = th.Accent.Alpha(0.16)
					}
					fg := th.Text

					rowID := row.ID
					marked := markedSet[row.ID]
					if marked && index != sel {
						bg = pal.hover // 勾上的行给个底色，与选中区分
					}
					// 点击/回调都在下一帧跑，所以先声明元素变量，回调里回头读它的 ClickModifiers
					clicked := func(mods ui.Modifiers) {
						if mods&ui.Cmd != 0 {
							a.ToggleMark(rowID)
						} else {
							a.Select(index)
						}
						a.refocusSearch()
					}
					// 双击 = 直接粘贴（剪贴板管理器最自然的手势）；单击仍是选中
					dblPaste := func() {
						if row, ok := a.RowAt(index); ok {
							a.Paste(row)
						}
					}
					var rowEl ui.Element
					rowEl = ui.Column(c).Key(fmt.Sprintf("row-%d", row.ID)).
						Radius(rField).
						Padding(sp1, 4).
						Background(bg).
						OnClick(func() {
							// ⌘/Ctrl 点击 = 勾选（批量删除用）；普通点击 = 选中
							mods := rowEl.ClickModifiers()
							a.later(func() { clicked(mods) })
						}).
						// 按住往窗口外拖 = 拖拽导出（文本给纯文本，图片/文件给文件）
						DragDataFrom(func() transfer.Data { return a.DragData(rowID) })
					// 悬停反馈：鼠标扫过时给一档叠色（选中/勾选行已有自己的底色）
					if rowEl.Hovered() && index != sel && !marked {
						rowEl.Background(pal.hover)
					}
					// 双击 = 粘贴。必须在构建期问：点击回调跑在下一帧，那时连击状态已经清了
					if rowEl.DoubleClicked() {
						a.later(dblPaste)
					}
					rowH := rowEl.Bounds().H
					if rowH <= 0 {
						rowH = 28 // 首帧还没有高度，用估的
					}
					if index == sel {
						selTop = accY
						selH = rowH
					}
					accY += rowH + 2
					if index == 0 && os.Getenv("CLIPNEST_DEBUG_RECTS") != "" {
						if b := rowEl.Bounds(); b.W > 0 {
							logf("RECT row0 x=%.0f y=%.0f w=%.0f h=%.0f", b.X, b.Y, b.W, b.H)
						}
					}
					rowEl.Children(func() {
						// 面板很窄（没有预览栏）时回落单行：两行式一行 44pt，纵向不够用
						if l.compactRows {
							ui.Row(c).FillWidth().Gap(sp1).AlignItems(ui.Center).Children(func() {
								if index == sel {
									ui.Box(c).Size(3, 18).Radius(2).Background(th.AccentText)
								}
								if row.ThumbPath != "" {
									if b := bitmapFor(row.ThumbPath); b != nil {
										ui.Image(c, b).Size(thumbSize, thumbSize).Fit(ui.Contain).Radius(4)
									}
								}
								meta := metaColor(fg, th, index == sel)
								if index < 9 {
									// 宽度要放得下「⌘1」：定 12 时会在 ⌘ 与数字之间折行（实测）
									ui.Text(c, Slot(index)).FontSize(fsTiny).TextColor(meta).Width(slotWidth())
								}
								var sumEl ui.Element
								sumEl = a.summaryText(c, row.Summary, q, fg, th).FontSize(fsCaption).TextColor(fg).Grow(1).Ellipsis("…").
									OnClick(func() {
										mods := sumEl.ClickModifiers()
										a.later(func() { clicked(mods) })
									}).
									ContextMenu(func(m *ui.Menu) { a.rowMenu(m, row) })
								if sumEl.DoubleClicked() {
									a.later(dblPaste)
								}
								for _, icon := range rowMarks(row) {
									rowMark(c, icon, meta)
								}
							})
							return
						}
						ui.Row(c).Fill().Gap(sp2).AlignItems(ui.Center).Children(func() {
							// 选中行左侧的强调条：填色之外再给一条，扫视时更容易锁定当前行
							if index == sel {
								ui.Box(c).Size(3, rowMarkLineH+6).Radius(2).Background(th.AccentText)
							}
							if row.ThumbPath != "" {
								if b := bitmapFor(row.ThumbPath); b != nil {
									ui.Image(c, b).Size(thumbSize, thumbSize).Fit(ui.Contain).Radius(4)
								}
							}
							ui.Column(c).Grow(1).Gap(2).Children(func() {
								// 第一行：摘要为主（勾选标记放最前，一眼能看出这行被批量选上了）
								ui.Row(c).FillWidth().Gap(sp1).AlignItems(ui.Center).Children(func() {
									if marked {
										ui.Text(c, "✓").FontSize(fsCaption).TextColor(fg)
									}
									var sumEl ui.Element
									sumEl = a.summaryText(c, row.Summary, q, fg, th).FontSize(fsFootnote).TextColor(fg).Grow(1).Ellipsis("…").
										OnClick(func() {
											mods := sumEl.ClickModifiers()
											a.later(func() { clicked(mods) })
										}).
										ContextMenu(func(m *ui.Menu) { a.rowMenu(m, row) })
									if sumEl.DoubleClicked() {
										a.later(dblPaste)
									}
								})
								// 第二行：标签 / 分组 / 时间 / 次数 / 状态标记，统一 fsTiny 降噪色
								ui.Row(c).FillWidth().Gap(sp1).Height(rowMarkLineH).AlignItems(ui.Center).Children(func() {
									meta := metaColor(fg, th, index == sel)
									if index < 9 {
										ui.Text(c, Slot(index)).FontSize(fsTiny).TextColor(meta).Width(slotWidth())
									}
									ui.Text(c, row.Tag).FontSize(fsTiny).TextColor(meta)
									if row.GroupName != "" {
										ui.Text(c, "#"+row.GroupName).FontSize(fsTiny).TextColor(meta)
									}
									ui.Text(c, row.Time).FontSize(fsTiny).TextColor(meta)
									if row.UseCount > 1 {
										ui.Text(c, fmt.Sprintf("×%d", row.UseCount)).FontSize(fsTiny).TextColor(meta)
									}
									for _, icon := range rowMarks(row) {
										rowMark(c, icon, meta)
									}
								})
							})
						})
					})
				}
				// 滚到底就再取一页：hasMore 由 Refresh 多取一条判断，取完自动停
				if a.HasMore() && a.listViewH > 0 && a.ListScroll.MaxY > 0 &&
					a.ListScroll.Y >= a.ListScroll.MaxY-8 {
					a.later(func() { a.LoadMore() })
				}
				if len(rows) > 0 && a.takeScrollToSelection() {
					a.scrollSelectionIntoView(selTop, selH)
					if os.Getenv("CLIPNEST_DEBUG_RECTS") != "" {
						logf("DBG scroll sel=%d top=%.1f h=%.1f view=%.1f y=%.1f maxY=%.1f",
							sel, selTop, selH, a.listViewH, a.ListScroll.Y, a.ListScroll.MaxY)
					}
				}
				if len(rows) == 0 {
					title, hint := emptyState(a.Query())
					ui.Column(c).Fill().Justify(ui.Center).AlignItems(ui.Center).Gap(4).Children(func() {
						ui.Text(c, title).FontSize(fsBody).TextColor(th.TextMuted)
						ui.Text(c, hint).FontSize(fsCaption).TextColor(th.TextMuted)
					})
				}
			})
		})
	})
}

// previewView 是右栏：一张卡片，从上到下是头部、内容、属性、备注、动作。
//
// 排版原则：卡片底色与列表行区分层次；头部一行给出类型/时间/次数；
// 内容区限高，备注吃掉剩余高度——列再高也不会显得空。
func (a *App) previewView(c *ui.Context, l panelLayout) {
	th := c.Theme()
	pal := colorsOf(c)
	row, ok := a.Selected()

	card := liftCard(ui.Column(c).Width(l.previewW).FillHeight().Gap(sp2).
		Padding(sp3).Radius(rPanel).Background(pal.panel).Border(1, pal.hairline).Justify(ui.Start), th.Dark).
		// 点右栏空白/图片/卡片背景后把焦点还给搜索框，方向键继续选列表
		OnClick(func() { a.later(a.refocusSearch) })
	if b := card.Bounds(); b.H > 0 {
		a.previewH = b.H
		a.previewCard = b
	}
	card.Children(func() {
		if !ok {
			ui.Column(c).Fill().Justify(ui.Center).AlignItems(ui.Center).Gap(4).Children(func() {
				ui.Text(c, "没有选中条目").FontSize(fsFootnote).TextColor(th.TextMuted)
				ui.Text(c, "用 ↑↓ 或点击左侧列表").FontSize(fsCaption).TextColor(th.TextMuted)
			})
			return
		}

		if os.Getenv("CLIPNEST_DEBUG_RECTS") != "" {
			hb := a.previewHeader(c, row, th).Bounds()
			logf("DBG pv header=(%.1f,%.1f,%.1fx%.1f) card=(%.1fx%.1f)", hb.X, hb.Y, hb.W, hb.H, card.Bounds().W, card.Bounds().H)
		} else {
			a.previewHeader(c, row, th)
		}

		// 内容：图片整张看，文本限高滚动看
		switch {
		case row.Kind == model.KindImage:
			a.previewImage(c, row, l, th)
		case row.Kind == model.KindText || row.Kind == model.KindHtml || row.Kind == model.KindRtf:
			// 只看个大概：截断显示；长文本给「查看全文」进详情窗（内嵌滚动没人爱用）
			if content := excerpt(row.Content, 220); content != "" {
				a.summaryText(c, content, a.Query(), th.Text, th).FontSize(fsFootnote).Wrap().
					MaxHeight(previewContentBudget(a.previewH))
			}
			if row.ContentLen > 220 {
				shot := row
				if ui.Button(c, "查看全文（"+itoa64(row.ContentLen)+" 字）").Clicked() {
					a.later(func() { a.ShowDetail(shot) })
				}
			}
		case row.Kind == model.KindFiles:
			ui.Text(c, excerpt(row.Content, 300)).FontSize(fsCaption).TextColor(th.TextMuted).Wrap()
		}

		ui.Divider(c)
		a.previewGroup(c, row, th)

		// 备注吃掉剩下的高度，卡片自然填满
		ui.Row(c).Height(16).Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Text(c, "备注").FontSize(fsCaption).TextColor(th.TextMuted).Width(40)
			n := len([]rune(row.Note))
			counter := fmt.Sprintf("%d / %d", n, noteMaxRunes)
			if n > noteMaxRunes {
				counter = fmt.Sprintf("%d / %d（超出部分不会保存）", n, noteMaxRunes)
			}
			ui.Text(c, counter).FontSize(fsTiny).TextColor(th.TextMuted)
		})
		note := a.NoteValue(row.ID, row.Note)
		if ui.TextArea(c, note).Grow(1).MinHeight(72).FontSize(fsCaption).
			Placeholder("写点什么，比如这条以后怎么找…").Changed() {
			text := *note
			id := row.ID
			a.later(func() { a.NoteChanged(id, text) })
		}

		// 动作：和键盘快捷键对应，省得去记
		ui.Row(c).Height(hSM).Gap(sp1).Children(func() {
			iconAction(c, th, IconCopy, "复制", func() {
				r := row
				a.later(func() { a.Copy(r) })
			})
			iconAction(c, th, IconExport, "导出", func() {
				r := row
				a.later(func() { a.ExportTo(r) }) // 先选保存位置，不静默写到导出目录
			})
			ui.Box(c).Grow(1)
			ui.Text(c, ModPrefix()+"Y / "+ModPrefix()+"O").FontSize(fsTiny).TextColor(th.TextMuted)
		})
	})
}

// previewHeader 是卡片顶部：类型胶囊 + 时间/次数 + 标记。
func (a *App) previewHeader(c *ui.Context, row Row, th *ui.Theme) ui.Element {
	pal := colorsOf(c)
	head := ui.Row(c).Fill().Height(20).Gap(sp1).AlignItems(ui.Center)
	head.Children(func() {
		ui.Badge(c, row.Tag).Background(pal.hover).TextColor(pal.textMuted).FontSize(fsTiny)
		meta := row.Time
		if row.UseCount > 1 {
			meta += fmt.Sprintf(" · 用过 %d 次", row.UseCount)
		}
		ui.Text(c, meta).FontSize(fsCaption).TextColor(th.TextMuted)
		if row.CreatedAt != "" {
			ui.Text(c, "· 创建 "+row.CreatedAt).FontSize(fsTiny).TextColor(th.TextMuted)
		}
		ui.Box(c).Grow(1)
		for _, icon := range rowMarks(row) {
			rowMark(c, icon, th.Accent)
		}
	})
	return head
}

// previewChromeH 是卡片里除内容区与备注以外的固定高度：
// 内边距 24 + 头部 20 + 分隔线 1 + 分组 28 + 备注标签 16 + 动作 30 + 6 个间距 48。
const previewChromeH = 167

// previewNoteReserve 是留给备注的最小高度。
const previewNoteReserve = 84

// noteMaxRunes 是备注的字数上限（超出的部分不保存）。
const noteMaxRunes = 500

// previewContentBudget 是内容区能用多高：卡片实际高度减去固定块，再给备注留位置。
func previewContentBudget(cardH float32) float32 {
	if cardH <= 0 {
		cardH = 432 // 首帧还没量到，用默认面板高度估
	}
	budget := cardH - previewChromeH - previewNoteReserve
	if budget < 80 {
		budget = 80
	}
	if budget > 320 {
		budget = 320
	}
	return budget
}

// previewImage 在固定高度的框里居中显示原图，尺寸字也在框内——高图不会压到下面的控件。
func (a *App) previewImage(c *ui.Context, row Row, l panelLayout, th *ui.Theme) {
	pal := colorsOf(c)
	if row.OriginPath == "" {
		ui.Text(c, "⚠️ 原图文件缺失").FontSize(fsCaption).TextColor(th.Warning)
		return
	}
	box := previewContentBudget(a.previewH)
	maxW := l.previewW - 24
	side := maxW
	if box-18 > side {
		side = box - 18
	}
	b := previewBitmap(row.OriginPath, side)
	if b == nil {
		ui.Text(c, "⚠️ 原图读不出来（文件可能已被清理）").FontSize(fsCaption).TextColor(th.Warning)
		return
	}
	// 小图按栏宽放大（最多 2.4 倍），大图等比缩到框内
	w, h := fitSizeUp(row.Width, row.Height, maxW, box-18, 2.4)

	// 容器要有底色才进命中链（裸 Image 摸不到点击）；点它 = 看大图
	shot := row
	area := ui.Column(c).Height(box).Background(pal.field).Radius(rCtl).
		Justify(ui.Center).AlignItems(ui.Center).Gap(6).Cursor(ui.CursorPointer).
		OnClick(func() { a.later(func() { a.ShowDetail(shot) }) })
	a.imageRect = area.Bounds()
	if os.Getenv("CLIPNEST_DEBUG_RECTS") != "" {
		b := a.imageRect
		logf("DBG imgrect=(%.0f,%.0f) %.0fx%.0f", b.X, b.Y, b.W, b.H)
	}
	area.Children(func() {
		ui.Image(c, b).Size(w, h).Fit(ui.Contain).Radius(8)
		if row.Width > 0 && row.Height > 0 {
			pct := 100
			if row.Width > 0 {
				pct = int(100 * w / float32(row.Width))
			}
			ui.Text(c, fmt.Sprintf("%d × %d · 显示 %d%% · 点击看大图", row.Width, row.Height, pct)).
				FontSize(fsTiny).TextColor(th.TextMuted)
		}
	})
	// 识别出来的文字：能搜到，也允许单独复制（ocr_text 是本机派生数据，不同步）
	if text := a.OCRTextOf(row.ID); text != "" {
		ui.Row(c).FillWidth().Height(rowMarkLineH).Gap(sp1).AlignItems(ui.Center).Children(func() {
			ui.Text(c, "识别文字").FontSize(fsTiny).TextColor(th.TextMuted)
			if ui.Button(c, "复制").Clicked() {
				id := row.ID
				a.later(func() { a.CopyOCRText(id) })
			}
		})
		ui.Text(c, excerpt(text, 120)).FontSize(fsTiny).TextColor(th.TextMuted).Wrap()
	}
}

// previewGroup 是「分组」一行：标签固定宽度，下拉占满剩余。
func (a *App) previewGroup(c *ui.Context, row Row, th *ui.Theme) {
	groups := a.Groups()
	names := make([]string, 0, len(groups)+1)
	names = append(names, "未分组")
	for _, g := range groups {
		names = append(names, g.Name)
	}
	current := "未分组"
	if row.GroupName != "" {
		current = row.GroupName
	}
	choice := current
	ui.Row(c).Fill().Height(28).Gap(8).AlignItems(ui.Center).Children(func() {
		ui.Text(c, "分组").FontSize(fsCaption).TextColor(th.TextMuted).Width(40)
		ui.Select(c, &choice, names).Grow(1)
	})
	if choice != current {
		pick := choice
		a.later(func() {
			defer a.refocusSearch()
			var gid *int64
			for _, g := range groups {
				if g.Name == pick {
					id := g.ID
					gid = &id
					break
				}
			}
			a.MoveToGroup(row.ID, gid)
		})
	}
}

// summaryText 是带搜索高亮的文本：命中 query 的片段用强调色 + 加粗。
//
// 没查询词或者没命中时就是普通 Text；命中时切成 RichText 分段。
func (a *App) summaryText(c *ui.Context, text, query string, base ui.Color, th *ui.Theme) ui.Element {
	spans := highlightSpans(text, query, base, th.Accent)
	if len(spans) == 0 {
		return ui.Text(c, text)
	}
	return ui.RichText(c, spans...).TextColor(base)
}

// highlightSpans 把 text 里所有命中 query 的片段切出来（大小写不敏感）。
// 没命中返回 nil，调用方退回普通文本。
func highlightSpans(text, query string, base, hi ui.Color) []ui.Span {
	q := []rune(strings.ToLower(strings.TrimSpace(query)))
	if len(q) == 0 {
		return nil
	}
	runes := []rune(text)
	lower := []rune(strings.ToLower(text))

	var spans []ui.Span
	hit := false
	start := 0
	for i := 0; i+len(q) <= len(lower); {
		match := true
		for j := range q {
			if lower[i+j] != q[j] {
				match = false
				break
			}
		}
		if !match {
			i++
			continue
		}
		hit = true
		if i > start {
			spans = append(spans, ui.Span{Text: string(runes[start:i]), Color: base})
		}
		spans = append(spans, ui.Span{Text: string(runes[i : i+len(q)]), Color: hi, Weight: 600})
		i += len(q)
		start = i
	}
	if !hit {
		return nil
	}
	if start < len(runes) {
		spans = append(spans, ui.Span{Text: string(runes[start:]), Color: base})
	}
	return spans
}

// excerpt 把内容压平换行并按字符截断。
func excerpt(text string, maxChars int) string {
	flat := strings.NewReplacer("\n", " ", "\r", " ").Replace(text)
	runes := []rune(flat)
	if len(runes) <= maxChars {
		return flat
	}
	return string(runes[:maxChars]) + "…"
}

// emptyState 是列表空态文案：区分「搜不到」与「还没有历史」。
func emptyState(q string) (title, hint string) {
	if q != "" {
		return fmt.Sprintf("没有匹配「%s」的条目", q), "换个更短的关键词试试"
	}
	return "还没有历史记录", "复制文字、图片或文件，会自动收进这里"
}

// fitSizeUp 同 fitSize，但允许放大到 maxUpscale 倍（小图按栏宽放大，不显得小）。
func fitSizeUp(w, h int64, maxW, maxH, maxUpscale float32) (float32, float32) {
	if w <= 0 || h <= 0 {
		return maxW, maxH
	}
	scale := maxW / float32(w)
	if s := maxH / float32(h); s < scale {
		scale = s
	}
	if scale > maxUpscale {
		scale = maxUpscale
	}
	return float32(w) * scale, float32(h) * scale
}

// digitKey 把 1-9 映射成 ui 的按键常量。
func digitKey(n int) ui.Key {
	switch n {
	case 1:
		return ui.Key1
	case 2:
		return ui.Key2
	case 3:
		return ui.Key3
	case 4:
		return ui.Key4
	case 5:
		return ui.Key5
	case 6:
		return ui.Key6
	case 7:
		return ui.Key7
	case 8:
		return ui.Key8
	case 9:
		return ui.Key9
	}
	return ui.KeyUnknown
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
