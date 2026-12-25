package app

import (
	"fmt"
	"strings"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"clipnest/internal/backup"
	"clipnest/internal/db"
	"clipnest/internal/settings"
	clipsync "clipnest/internal/sync"
	"clipnest/internal/update"
)

// prefsForm 是设置窗的编辑草稿。
//
// 视图是每帧重建的（immediate mode），控件必须绑在**跨帧保留**的地方：绑在
// prefsView 的局部变量上，下一帧又被 settings.json 里的旧值重新赋值一遍，表现就是
// 「+ 只跳一次、− 卡住不动」「复选框点了不回勾」「输入框打不进字」「选项卡选不中」。
// 只有点「保存」才把草稿写回 settings.json / sync.json。
type prefsForm struct {
	loaded bool
	// status 是本窗口的操作结果提示（保存/导出/导入），要跨帧留着才看得见
	status string

	// 面板
	maxItems    float64
	panelHeight float64
	position    int // 0 = 屏幕居中, 1 = 贴屏幕底部
	scroll      ui.ScrollState

	// 快捷键
	shortcut   string
	recording  bool   // 正在录快捷键（等下一个带修饰键的按键）
	recordHint string // 录制中途的提醒（比如「要带 ⌘/⌃/⌥/⇧」）
	pruneDays  float64

	// 清空全部的解锁词（输入「清空」才让确认按钮变成可点）
	clearWord string

	// 过滤与导出
	ignoreSensitive bool
	// ocrImages 是「识别图片里的文字」开关（默认关；Windows 上隐藏）
	ocrImages     bool
	sensitiveApps string
	exportDir     string

	// 同步
	syncOn      bool
	deviceName  string
	backendKind int // 0 = 本地目录, 1 = WebDAV
	syncDir     string
	remoteURL   string
	fallbackURL string
	remoteUser  string
	remoteDir   string
	// tab 是左栏选中的分类（视图每帧重建，不能绑局部变量）
	tab int
	// passphrase 是端到端加密（与 .cnbak 备份）的口令，存 clipnest-sync/<设备名>
	passphrase string
	// webdavPass 是 WebDAV 账号口令，存 clipnest-webdav/<设备名>；两者可以不同
	webdavPass string
	insecure   bool
	encrypt    bool
	realtime   bool
	interval   float64
	pullSecs   float64
}

// loadPrefsFormLocked 用已保存的配置填一遍草稿（调用方持有 a.mu）。
func (a *App) loadPrefsFormLocked() {
	s := a.Settings
	cfg := clipsync.LoadConfig(a.Paths)

	var f prefsForm
	f.loaded = true
	f.maxItems = float64(s.MaxItems)
	f.panelHeight = float64(s.PanelHeight)
	if s.PanelPosition == settings.PositionBottom {
		f.position = 1
	}
	f.shortcut = s.Shortcut
	f.pruneDays = 30
	if a.form.pruneDays > 0 {
		f.pruneDays = a.form.pruneDays // 天内清理的数不存盘，但本轮不重置
	}
	f.ignoreSensitive = s.IgnoreSensitiveApps
	f.ocrImages = s.OCRImages
	f.sensitiveApps = joinLines(s.SensitiveApps)
	f.exportDir = s.ExportDir

	f.syncOn = cfg.Enabled
	f.deviceName = cfg.DeviceName
	if cfg.Backend.Kind == clipsync.BackendWebDav {
		f.backendKind = 1
	}
	f.syncDir = cfg.Backend.Path
	f.remoteURL = cfg.Backend.URL
	f.fallbackURL = cfg.Backend.FallbackURL
	f.remoteUser = cfg.Backend.Username
	f.remoteDir = cfg.Backend.RemoteDir
	f.interval = float64(cfg.IntervalSecs)
	f.pullSecs = float64(cfg.PullIntervalSecs())
	f.insecure = cfg.Backend.InsecureTLS
	f.encrypt = cfg.Encryption.Enabled
	f.realtime = cfg.Realtime

	// 滚动位置不跟着重置，否则用户改到一半重开窗口又要翻回去
	f.scroll = a.form.scroll
	a.form = f
}

// PrefsForm 返回设置窗的草稿（第一次用时从已保存的配置读一份）。
func (a *App) PrefsForm() *prefsForm {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.form.loaded {
		a.loadPrefsFormLocked()
	}
	return &a.form
}

// ResetPrefsForm 按已保存的配置重新填草稿：每次打开设置窗都重来一遍，
// 不留上次没保存的编辑（和面板的 ResetPanelState 一个道理）。
func (a *App) ResetPrefsForm() {
	a.mu.Lock()
	wasRecording := a.form.recording
	a.loadPrefsFormLocked()
	a.form.status = ""
	a.form.scroll.Y = 0
	a.mu.Unlock()
	if wasRecording {
		// 上次关窗时还在录快捷键：录制态没了，但键还没挂回去
		a.restoreShortcut()
	}
}

// SavePrefs 把设置窗的草稿写回 settings.json / sync.json（点「保存」时调用）。
func (a *App) SavePrefs() {
	f := a.PrefsForm()
	f.status = "" // 先清上次的结果，否则保存成功后还掉着上一次的报错
	next := a.Settings
	next.MaxItems = int64(f.maxItems)
	next.PanelHeight = int32(f.panelHeight)
	next.PanelPosition = settings.PositionCenter
	if f.position == 1 {
		next.PanelPosition = settings.PositionBottom
	}
	next.SensitiveApps = splitLines(f.sensitiveApps)
	next.IgnoreSensitiveApps = f.ignoreSensitive
	next.OCRImages = f.ocrImages
	next.ExportDir = f.exportDir
	next = settings.Normalize(next)
	if err := settings.Save(next, a.Paths); err != nil {
		f.status = "❌ 设置保存失败：" + err.Error()
		return
	}
	a.mu.Lock()
	a.Settings = next
	a.mu.Unlock()
	// 面板尺寸是窗口属性：改完立刻生效，不用重启（位置在每次唤出时按设置算）
	if w := a.panelWindow(); w != nil {
		width, _ := w.Size()
		w.SetSize(width, int(next.PanelHeight))
	}

	nextCfg := clipsync.LoadConfig(a.Paths)
	nextCfg.Enabled = f.syncOn
	nextCfg.DeviceName = f.deviceName
	nextCfg.IntervalSecs = int64(f.interval)
	nextCfg.Encryption.Enabled = f.encrypt
	nextCfg.Realtime = f.realtime
	nextCfg.PullSecs = int64(f.pullSecs)
	if f.backendKind == 1 {
		nextCfg.Backend = clipsync.Backend{
			Kind: clipsync.BackendWebDav, URL: f.remoteURL, FallbackURL: f.fallbackURL,
			Username: f.remoteUser, RemoteDir: f.remoteDir, InsecureTLS: f.insecure,
		}
	} else {
		nextCfg.Backend = clipsync.Backend{Kind: clipsync.BackendLocalDir, Path: f.syncDir}
	}
	nextCfg = nextCfg.Normalize()
	// 地址里的口令段判不准这种问题，保存时就拦住并说清是哪个框：
	// 让它落到每轮同步的底栏 ❌ 上，用户既不知道改哪条也看不出哪个字符有问题。
	if err := nextCfg.CheckURLs(); err != nil {
		f.status = "❌ " + err.Error()
		return
	}
	if err := clipsync.SaveConfig(nextCfg, a.Paths); err != nil {
		f.status = "❌ 同步配置保存失败：" + err.Error()
		return
	}
	if f.encrypt && f.passphrase != "" {
		if err := secretSet(clipsync.SecretService, nextCfg.DeviceName, f.passphrase); err != nil {
			f.status = "⚠️ 加密口令没写进" + clipsync.SecretStoreName() + "：" + err.Error()
		}
	}
	if f.backendKind == 1 && f.webdavPass != "" {
		// WebDAV 账号口令单独存一份；存不进去要报出来，否则之后同步发请求时
		// 只会得到一个「401」，看不出是这一步没落盘
		if err := secretSet(clipsync.WebDavSecretService, nextCfg.DeviceName, f.webdavPass); err != nil {
			logf("WEBDAV secret save failed: %v", err)
			f.status = "⚠️ WebDAV 口令没写进" + clipsync.SecretStoreName() + "：" + err.Error()
		}
	}
	f.passphrase = ""
	f.webdavPass = ""
	a.Refresh()
	if f.status == "" {
		f.status = "✅ 已保存"
	}
}

// 设置窗左栏的六个分类。
const (
	prefsTabGeneral = iota // 通用：保留条数/高度/位置/快捷键
	prefsTabHistory        // 历史：按天清理、清空、敏感白名单、导出目录
	prefsTabSync           // 同步：设备名、后端、口令、立即同步
	prefsTabGroups         // 分组
	prefsTabBackup         // 备份：导出/导入 .cnbak
	prefsTabAbout          // 关于：开机启动、版本与更新、数据目录
)

// prefsTabNames 是左栏显示的名字，顺序与上面的常量一致。
var prefsTabNames = []string{"通用", "历史", "同步", "分组", "备份", "关于"}

// SetPrefsTab 选中设置窗左栏的某个分类（uishot 与测试用）。
func (a *App) SetPrefsTab(tab int) {
	f := a.PrefsForm()
	if tab < 0 || tab >= len(prefsTabNames) {
		return
	}
	f.tab = tab
	f.scroll = ui.ScrollState{}
}

// prefsNav 是左栏分类：点一项就换右边内容，选中项存进 prefsForm.tab。
func (a *App) prefsNav(c *ui.Context, f *prefsForm, th *ui.Theme, pal palette) {
	col := ui.Column(c).Width(84).Gap(2)
	col.Children(func() {
		for i, name := range prefsTabNames {
			idx := i
			item := ui.Row(c).Height(hSM).Padding(sp2, sp1).Radius(rCtl).AlignItems(ui.Center)
			switch {
			case f.tab == idx:
				item.Background(th.Accent.Alpha(0.16))
			case item.Hovered():
				item.Background(pal.hover)
			}
			item.OnClick(func() {
				a.later(func() {
					if f.tab == idx {
						return
					}
					f.tab = idx
					f.scroll = ui.ScrollState{} // 换页回到顶部，别把上一页的滚动位置带过来
					// 状态是在帧末改的，不主动要一帧的话窗口会停在旧页面上，
					// 直到下一次鼠标移动/点击才刷新——看起来就是「切 tab 要等好几秒」。
					a.invalidatePrefs()
				})
			})
			item.Children(func() {
				color := th.TextMuted
				if f.tab == idx {
					color = th.Text
				}
				ui.Text(c, name).FontSize(fsBody).TextColor(color)
			})
		}
	})
}

// prefsPassphrase 是备份页的口令输入：与同步共用同一个字段（存系统凭据里，平台名见 SecretStoreName）。
func (a *App) prefsPassphrase(c *ui.Context, f *prefsForm, th *ui.Theme) {
	label(c, "加密口令（导出/导入 .cnbak 用；与同步口令同一个，存在"+clipsync.SecretStoreName()+"里）", th)
	ui.TextInput(c, &f.passphrase).Placeholder("加密口令（留空不改）")
}

// prefsView 是设置窗：改完点保存写回 settings.json / sync.json。
func (a *App) prefsView(c *ui.Context) {
	th := themeFor(c)
	pal := colorsOf(c)
	f := a.PrefsForm()

	col := ui.Column(c).Fill().Gap(sp4).Padding(sp4).Background(pal.canvas)
	// 录制快捷键时点到别处就当取消（不然焦点走了还挂着「按下组合键…」，
	// 而那时旧快捷键已经被摘掉，等于用户没了唤出键）。刚点进录制框的那一下
	// 早在上一帧就结束了，不会被这里误判。
	col.ObserveInput(func(ev ui.InputEvent) {
		if f.recording && ev.Kind == ui.InputPointerDown {
			a.StopShortcutRecord()
			f.recordHint = ""
		}
	})
	col.Children(func() {
		ui.Text(c, "clipnest 设置").FontSize(fsTitle).Bold().TextColor(th.Text)
		ui.Row(c).Grow(1).Gap(sp3).Children(func() {
			a.prefsNav(c, f, th, pal)
			ui.Scroll(c).Grow(1).TrackScroll(&f.scroll).KeepScrollbars(true).Children(func() {
				ui.Column(c).FillWidth().Gap(10).Children(func() {
					switch f.tab {
					case prefsTabGeneral:
						section(c, "基础", pal, func() {

							label(c, "历史保留条数（0 = 不限）", th)
							ui.NumberInput(c, &f.maxItems, 0, 1_000_000, 100)

							label(c, "面板高度（点）", th)
							ui.NumberInput(c, &f.panelHeight, float64(settings.PanelHeightMin), float64(settings.PanelHeightMax), 20)

							label(c, "面板位置", th)
							ui.Segmented(c, &f.position, "屏幕居中", "贴屏幕底部")

							label(c, "唤起快捷键（点右边的框，然后在键盘上按组合键；Esc 取消）", th)
							ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
								a.shortcutRecorder(c, f, th)
								if ui.Button(c, "恢复默认").Clicked() {
									a.ApplyShortcutDraft(settings.DefaultShortcut)
								}
							})
							if f.recordHint != "" {
								ui.Text(c, f.recordHint).FontSize(fsCaption).TextColor(th.TextMuted)
							}
							if msg := a.ShortcutMessage(); msg != "" {
								ui.Text(c, msg).FontSize(fsCaption).TextColor(th.TextMuted)
							}

						})
					case prefsTabHistory:
						section(c, "历史清理", pal, func() {
							label(c, "清掉多少天之前的条目（收藏与置顶受保护）", th)
							ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
								ui.NumberInput(c, &f.pruneDays, 1, 3650, 1)
								if ui.Button(c, "按天数清理").Clicked() {
									f.status = a.PruneOlderThanDays(int(f.pruneDays))
								}
							})
							// 清空是唯一不可撤销的操作：要点两下、输入「清空」、而且必须先备份
							ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
								if a.ClearConfirming() {
									ui.TextInput(c, &f.clearWord).Placeholder("输入 清空").Width(110)
									confirm := ui.Button(c, "确认清空（先自动备份）")
									confirm.Disabled(f.clearWord != "清空")
									if confirm.Clicked() {
										f.status = a.ClearAllHistoryWithBackup(f.passphrase)
										f.clearWord = ""
									}
									if ui.Button(c, "取消").Clicked() {
										f.clearWord = ""
										a.CancelClearAll()
									}
								} else if ui.Button(c, "清空全部历史…").Clicked() {
									f.clearWord = ""
									a.AskClearAll()
								}
							})
							if a.ClearConfirming() {
								label(c, "⚠️ 清空前会先导一份加密备份到 backups/（用「加密口令」，没填就用凭据里存着的；两者都没有就不清）", th)
							}

							label(c, "敏感应用白名单（每行一个 bundle id / 进程名；留空用内置表）", th)
							ui.TextArea(c, &f.sensitiveApps).Height(90)
							ui.Checkbox(c, &f.ignoreSensitive, "按应用过滤敏感内容（关掉则不拦）")

							label(c, "导出目录（留空 = ~/Downloads）", th)
							ui.TextInput(c, &f.exportDir)

							// 识别开关只在本机有能力时出现（Windows 目前是空实现）
							if a.OCRAvailable() {
								ui.Checkbox(c, &f.ocrImages, "识别图片里的文字（本机识别、可搜索；结果不参与同步）")
								label(c, "识别在后台串行跑，单张几十到几百毫秒；超过 4MB 的图跳过", th)
							}

						})
					case prefsTabSync:
						section(c, "同步", pal, func() {
							ui.Checkbox(c, &f.syncOn, "启用同步")
							label(c, "本机名称（远端文件名用）", th)
							ui.TextInput(c, &f.deviceName)
							label(c, "同步方式", th)
							ui.Segmented(c, &f.backendKind, "本地目录 / 网盘", "WebDAV")
							if f.backendKind == 0 {
								label(c, "本地目录（网盘同步盘、移动硬盘都行）", th)
								ui.TextInput(c, &f.syncDir)
							} else {
								label(c, "WebDAV 地址（如 https://nas.local:5006/data/dav）", th)
								ui.TextInput(c, &f.remoteURL)
								label(c, "备用地址（Tailscale / 外网；局域网不通时自动切过去）", th)
								ui.TextInput(c, &f.fallbackURL).Placeholder("https://nas.<tailnet>.ts.net:5006")
								label(c, "WebDAV 用户名", th)
								ui.TextInput(c, &f.remoteUser)
								label(c, "WebDAV 账号口令（写进"+clipsync.SecretStoreName()+"，留空不改）", th)
								ui.TextInput(c, &f.webdavPass).Placeholder("NAS 账号密码（留空不改）")
								label(c, "远端目录", th)
								ui.TextInput(c, &f.remoteDir)
								ui.Checkbox(c, &f.insecure, "允许自签证书（NAS 常见，有风险）")
							}
							// 加密口令不分同步方式（本地目录也要加密），而且两台机器必须是同一个。
							// 它和 WebDAV 账号口令是两回事，各存各的条目，别混。
							label(c, "加密口令（端到端加密与备份共用；两台机器要填同一个，写进"+clipsync.SecretStoreName()+"，留空不改）", th)
							ui.TextInput(c, &f.passphrase).Placeholder("加密口令（留空不改）")
							ui.Checkbox(c, &f.encrypt, "端到端加密（用口令派生密钥）")
							label(c, "自动同步间隔（秒；<60 不自动跑）", th)
							ui.NumberInput(c, &f.interval, 0, 86400, 300)
							ui.Checkbox(c, &f.realtime, "实时同步（复制后立即推，并按下面间隔拉取）")
							label(c, "实时拉取间隔（秒，2–300）", th)
							ui.NumberInput(c, &f.pullSecs, 2, 300, 1)
							// 水位只会往前走：对端漏了某一包（旧版覆盖写、包过期、换过库）就补不回来，
							// 所以要有一个「重新推一遍」的入口
							label(c, "对端缺历史时（换过库 / 旧版本覆盖写过 / 包过期）用这个补齐", th)
							ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
								if ui.Button(c, "重新推送全部历史…").Clicked() {
									f.status = "" // 过程与结果都在下面那行同步状态里，别在这儿留一条
									if msg := a.RepushAllHistory(); msg != "" {
										f.status = msg
									}
								}
								ui.Text(c, fmt.Sprintf("本机 %d 条", a.Total())).FontSize(fsCaption).TextColor(th.TextMuted)
							})

						})
					case prefsTabGroups:
						section(c, "分组", pal, func() {
							label(c, "面板右栏给单条条目选组；同步按名字对齐", th)
							ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
								ui.TextInput(c, a.NewGroupDraft()).Placeholder("新分组名字").Width(200)
								if ui.Button(c, "新建").Clicked() {
									if _, err := a.CreateGroup(*a.NewGroupDraft()); err == nil {
										*a.NewGroupDraft() = ""
									}
								}
							})
							groups := a.Groups()
							if len(groups) == 0 {
								ui.Text(c, "还没有分组").FontSize(fsCaption).TextColor(th.TextMuted)
							}
							counts, _ := db.GroupCounts(a.Store.DB)
							for _, g := range groups {
								gid := g.ID
								ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
									ui.TextInput(c, a.RenameDraft(gid, g.Name)).Width(200)
									ui.Text(c, fmt.Sprintf("%d 条", counts[gid])).FontSize(fsTiny).TextColor(th.TextMuted)
									if ui.Button(c, "改名").Clicked() {
										_ = a.RenameGroup(gid, *a.RenameDraft(gid, g.Name))
									}
									if ui.Button(c, "删除").Clicked() {
										_ = a.DeleteGroup(gid)
									}
								})
							}

						})
					case prefsTabBackup:
						section(c, "备份", pal, func() {
							label(c, "导出整个历史成一个加密 .cnbak（用上面的加密口令）", th)
							ui.Row(c).Gap(8).Children(func() {
								if ui.Button(c, "导出备份").Clicked() {
									if f.passphrase == "" {
										f.status = "⚠️ 请先填加密口令再导出"
									} else if path, err := backup.ExportTo(a.Store.DB, a.Paths, f.passphrase); err != nil {
										f.status = "❌ 导出失败：" + err.Error()
									} else {
										f.status = "✅ 已导出 " + baseName(path)
									}
								}
								if ui.Button(c, "导入备份…").Clicked() {
									if f.passphrase == "" {
										f.status = "⚠️ 请先填加密口令再导入"
									} else if path := a.pickBackupFile(); path == "" {
										f.status = "已取消导入"
									} else if report, err := backup.Import(a.Store.DB, path, f.passphrase); err != nil {
										f.status = "❌ 导入失败：" + err.Error()
									} else {
										status := fmt.Sprintf("✅ 导入 %d 条（跳过 %d）来自 %s",
											report.Inserted, report.Skipped, baseName(path))
										if report.Rejected > 0 {
											status += fmt.Sprintf(" · 拒 %d", report.Rejected)
										}
										f.status = status
										a.Refresh()
									}
								}
							})

						})
						a.prefsPassphrase(c, f, th)
					case prefsTabAbout:
						section(c, "开机启动", pal, func() {
							ui.Row(c).Gap(8).Children(func() {
								if ui.Button(c, "设为登录时启动").Clicked() {
									if err := mygo.App.SetOpenAtLogin(true); err != nil {
										f.status = "❌ " + err.Error()
									} else {
										f.status = "✅ 已设为登录时启动"
									}
								}
								if ui.Button(c, "取消登录启动").Clicked() {
									if err := mygo.App.SetOpenAtLogin(false); err != nil {
										f.status = "❌ " + err.Error()
									} else {
										f.status = "✅ 已取消"
									}
								}
							})
						})
						section(c, "版本与更新", pal, func() {
							label(c, fmt.Sprintf("当前版本 %s · 只检查不自动装（未签名，装包要你自己点）", a.AppVersion()), th)
							ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
								// 更新源下拉：切了就立刻存（不然点「检查更新」还按旧源跑）
								srcIdx := update.IndexOf(*a.UpdateSourceDraft())
								pick := update.SourceLabels[srcIdx]
								ui.Select(c, &pick, update.SourceLabels).Width(96)
								if pick != update.SourceLabels[srcIdx] {
									chosen := update.SourceOf(pick)
									a.later(func() { a.switchUpdateSource(chosen) })
								}
								ui.TextInput(c, a.UpdateRepoDraft()).Placeholder("仓库（留空用内置镜像）").Grow(1)
								if ui.Button(c, "保存更新源").Clicked() {
									a.later(func() {
										a.SaveUpdateSource(*a.UpdateSourceDraft(), *a.UpdateRepoDraft(), *a.UpdateAPIBaseDraft())
									})
								}
							})

							// 自定义源要填 API 根，自动源给一句说明：都很长，各占一行（与上面那行挤会溢出）
							switch *a.UpdateSourceDraft() {
							case update.SourceCustom:
								ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
									ui.Text(c, "API 根").FontSize(fsCaption).TextColor(th.TextMuted)
									ui.TextInput(c, a.UpdateAPIBaseDraft()).Placeholder("https://api.github.com").Grow(1)
								})
							case update.SourceAuto:
								label(c, "自动：先查 Gitee，不通再查 GitHub（国内推荐）", th)
							}

							ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
								if a.UpdateChecking() {
									ui.Text(c, "检查中…").FontSize(fsCaption).TextColor(th.TextMuted)
								} else if ui.Button(c, "检查更新").Clicked() {
									a.later(a.CheckUpdate)
								}
								msg, hasURL := a.UpdateStatus()
								if hasURL {
									if ui.Button(c, "打开发布页").Clicked() {
										a.later(a.OpenReleasePage)
									}
								}
								if msg != "" {
									ui.Text(c, msg).FontSize(fsCaption).TextColor(th.TextMuted)
								}
							})

						})
					}
				})
			})
		})

		ui.Divider(c)
		ui.Row(c).Gap(8).Children(func() {
			if ui.PrimaryButton(c, "保存").Clicked() {
				a.SavePrefs()
			}
			if ui.Button(c, "立即同步").Clicked() {
				f.status = "" // 之前那行（可能是报错）先清掉：同步状态走下面那条线
				a.StartSync()
			}
			if ui.Button(c, "关闭").Clicked() {
				a.HidePrefs()
			}
		})

		if syncMsg := a.SyncStatus(); syncMsg != "" {
			ui.Text(c, syncMsg).FontSize(fsCaption).TextColor(syncStatusColor(syncMsg, th))
		}
		if f.status != "" {
			ui.Text(c, f.status).FontSize(fsCaption).TextColor(th.Text)
		}
		ui.Text(c, fmt.Sprintf("数据目录：%s", a.Paths.Root())).FontSize(fsTiny).TextColor(th.TextMuted)
	})
	// 本窗口也排了延后动作（切更新源、检查更新…）：必须在自己的帧末跑掉。
	// a.runPending 只在面板视图里跑的话，这里排的活永远等不到执行。
	a.runPending()
}

// syncStatusColor 按状态首字上色：失败红、告警黄、成功绿、进行中灰。
func syncStatusColor(msg string, th *ui.Theme) ui.Color {
	switch {
	case strings.HasPrefix(msg, "❌"):
		return th.Danger
	case strings.HasPrefix(msg, "⚠️"):
		return th.Warning
	case strings.HasPrefix(msg, "✅"):
		return th.Success
	}
	return th.TextMuted
}

func label(c *ui.Context, text string, th *ui.Theme) {
	ui.Text(c, text).FontSize(fsCaption).TextColor(th.TextMuted)
}

// shortcutRecorder 是「点一下、再按组合键」的快捷键录制框。
//
// 不用输入框：让用户手打 accelerator（CmdOrCtrl+Shift+V）既容易打错，也没人记得语法。
// 点一下进入录制态，下一个带修饰键的按键就是新快捷键，Esc 取消。
func (a *App) shortcutRecorder(c *ui.Context, f *prefsForm, th *ui.Theme) {
	text := HotkeyText(f.shortcut)
	border := th.Border
	fg := th.Text
	if f.recording {
		text = "按下组合键…"
		border = th.Accent
		fg = th.Accent
	}
	box := ui.Row(c).Width(200).Height(30).Focusable().
		Gap(6).AlignItems(ui.Center).Justify(ui.Center).
		Radius(th.Radius).Border(1, border).Background(th.Surface)
	box.Children(func() {
		ui.Text(c, text).FontSize(fsBody).TextColor(fg)
	})
	box.OnClick(func() { a.StartShortcutRecord() })
	// 录制时自己吃掉键盘：换成输入框的话，带 ⌘ 的组合会被当成文本编辑命令
	box.HandleInput(func(ev ui.InputEvent) bool {
		if !f.recording || ev.Kind != ui.InputKeyDown || ev.Repeat {
			return false
		}
		if ev.Key == ui.KeyEscape || ev.PhysicalKey == ui.KeyEscape {
			a.StopShortcutRecord()
			f.recordHint = "已取消"
			return true
		}
		if acc, ok := AcceleratorFromInput(ev); ok {
			f.recordHint = ""
			a.ApplyShortcutDraft(acc)
			a.StopShortcutRecord()
			return true
		}
		if _, ok := InputKeyName(ev); !ok {
			return true // 纯修饰键、媒体键这类认不出的键：接着等
		}
		f.recordHint = "要按住 ⌘ / ⌃ / ⌥ 再按一个键（⇧ 单独不算；也可以直接按 F1–F12）"
		return true
	})
	if f.recording {
		box.Focus()
	}
}

// HidePrefs 收起设置窗；正在录快捷键就先收尾（否则那个键会一直没挂上），
// 清空的「确认态」也一并取消，下次打开不会一上来就是待确认。
func (a *App) HidePrefs() {
	a.StopShortcutRecord()
	a.CancelClearAll()
	if a.prefs != nil {
		a.prefs.Hide()
	}
}

// OpenPrefs 打开设置窗。
func (a *App) OpenPrefs() {
	if a.prefs == nil {
		return
	}
	a.ResetPrefsForm()
	a.prefs.Show()
	a.prefs.Focus()
}

// SetPrefsWindow 记住设置窗句柄。
func (a *App) SetPrefsWindow(w *mygo.Window) { a.prefs = w }
