// 同步：定时/实时触发、状态与看门狗。
package app

import (
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"clipnest/internal/logfile"
	"clipnest/internal/model"
	clipsync "clipnest/internal/sync"
)

// syncRunningMsg 是同步进行中显示的那句话。
const syncRunningMsg = "🔄 正在同步中…"

// RepushAllHistory 把本机整段历史重新推一遍（清掉「已导出到哪」的水位）。
//
// 什么时候需要：对端在某一包上漏了 —— 旧版本把增量覆盖写、包过了保留期被删、
// 本机换过库、或者对端刚装好而本机早就在同步（水位早就走过那些条目的时间戳）。
// 重推是幂等的，对端按时间戳判新旧；图片走 synced_blobs 台账，不会重新上传原图。
// 成功时返回空串：过程与结果都写在同步状态那一行上（点完先显示「正在同步中」，
// 跑完换成 ✅/❌）。以前这里返回一句「已安排…（同步中…）」，它是设置窗自己的
// status，没人会去清，于是一直挂在那儿看着像还在同步。
func (a *App) RepushAllHistory() string {
	if err := clipsync.ResetExportWatermark(a.Store.DB); err != nil {
		logf("SYNC repush reset failed: %v", err)
		return "❌ 重置推送水位失败：" + err.Error()
	}
	logf("SYNC repush：已清掉导出水位，下一轮推全量")
	a.startSyncWith("🔄 正在同步中…（重新推送全部历史）")
	return ""
}

// syncOnce 可注入（测试里用假实现，不然会真去连 NAS）。
var syncOnce = clipsync.RunOnce

// StartSync 在后台跑一轮同步（UI 不卡）。
//
// 状态是**同步**改的：先把上一轮的 ✅/❌/⚠️ 换成「正在同步中」，再起 worker。
// 不这么做的话，点完「立即同步」界面上还挂着上一次的报错，看着像又失败了。
func (a *App) StartSync() { a.startSyncWith(syncRunningMsg) }

// startSyncWith 是 StartSync 带一句自定义的「进行中」文案（重推历史用得上）。
func (a *App) startSyncWith(running string) {
	clipsync.ResetEndpointCache() // 手动同步：重新探一次局域网/Tailscale
	a.setSyncStatus(running)
	go a.runSync(true)
}

// CheckSyncStuck 检查当前这轮是不是卡太久了。
//
// 两分钟：只告警 + 让调用方停止再叠加新轮次（卡住的那一轮还在，攒着没用）。
// 十分钟：认为它不会回来了，强制放开标志并返回 true（调用方可以重开一轮）。
//
// 返回 true 表示可以强行开始新一轮。
func (a *App) CheckSyncStuck() bool {
	started := a.syncStartedAt.Load()
	if started == 0 {
		return false
	}
	elapsed := time.Since(time.Unix(0, started))
	if elapsed >= SyncHardStuckAfter {
		a.syncBusy.Store(false)
		a.syncStartedAt.Store(0)
		a.syncPending.Store(false)
		logf("SYNC hard stuck %s：放弃这一轮重开（%s）", elapsed.Round(time.Second), syncStuckReason())
		a.setSyncStatus("⚠️ 同步卡了 10 分钟，已放弃这一轮重开：" + syncStuckReason())
		return true
	}
	if elapsed >= SyncStuckAfter && a.syncStuckLogged.CompareAndSwap(false, true) {
		logf("SYNC stuck %s：先不再叠加新轮次（%s）", elapsed.Round(time.Second), syncStuckReason())
		a.setSyncStatus("⚠️ 同步卡住了：" + syncStuckReason())
	}
	return false
}

// RequestRealtimeSync 是采集后的防抖触发：1.2 秒内多次复制只跑一轮。
func (a *App) RequestRealtimeSync() {
	cfg := clipsync.LoadConfig(a.Paths)
	if !cfg.Enabled || !cfg.Realtime {
		return
	}
	a.debounceMu.Lock()
	if a.debounce != nil {
		a.debounce.Stop()
	}
	a.debounce = time.AfterFunc(1200*time.Millisecond, func() { a.runSync(false) })
	a.debounceMu.Unlock()
}

// runSync 跑一轮同步；loud 为 true 时把过程写进面板底部状态。
//
// 同一时刻只跑一轮：正在跑时再来的请求置 pending，结束后补跑一次。
// SyncStuckAfter 是一轮同步最多允许占用的时间。
//
// 超时就认为它卡死了：常见原因是钥匙串授权弹窗没人点（round 里取口令会一直等），
// 或者网络栈卡在某个不可路由的地址上。卡住时 syncBusy 一直是 true，后面每一轮都会
// 被当成「正在跑」静默跳过——表现就是同步再也没动静，日志里也什么都没有。
const SyncStuckAfter = 2 * time.Minute

// SyncHardStuckAfter 是「彻底卡死」的门槛：到这一步才放弃这一轮、允许重开。
//
// 两分钟的阈值只负责告警（并停止再叠加新轮次）；十分钟还没回来就认为它不会回来了
// （zombie），强制放开一次，接受可能的重入（库串行、推送幂等，代价可控）。
const SyncHardStuckAfter = 10 * time.Minute

func (a *App) runSync(loud bool) {
	if !a.syncBusy.CompareAndSwap(false, true) {
		a.syncPending.Store(true)
		return
	}
	a.syncStartedAt.Store(time.Now().UnixNano())
	a.syncAlive.Store(true)
	defer func() {
		a.syncAlive.Store(false)
		a.syncStuckLogged.Store(false)
		a.syncStartedAt.Store(0)
		a.syncBusy.Store(false)
		if a.syncPending.Swap(false) {
			a.runSync(false)
		}
	}()

	cfg := clipsync.LoadConfig(a.Paths)
	if err := cfg.Ready(); err != nil {
		noteSyncFailure(cfg)
		if loud {
			a.setSyncStatus("⚠️ " + err.Error())
		}
		return
	}
	// 这里不再重写「正在同步中」：StartSync/startSyncWith 在起 worker 之前就写好了，
	// 再写一遍会把「（重新推送全部历史）」这类补充说明盖掉。
	report, err := syncOnce(a.Store.DB, cfg, a.Paths)
	if err != nil {
		noteSyncFailure(cfg)
		if syncErrorLog.Allow(logfile.ErrorSignature(err.Error())) {
			logf("SYNC ERROR %v", err)
		}
		a.setSyncStatus("❌ " + err.Error())
		return
	}
	noteSyncSuccess()
	syncErrorLog.Reset()
	applied := report.Applied.Inserted + report.Applied.Updated + report.Applied.Deleted
	// 实时模式下 5 秒一轮：只有真有变化（或入口换了）才记日志，否则日志几小时就上兆
	a.mu.Lock()
	// 拒收只在计数相对上一轮有变化时算「有变化」：旧格式包每轮重拉重合并，
	// 若每轮都因 Rejected>0 记一条 SYNC ok，实时模式下就是 5 秒一条把日志刷满。
	rejectedChanged := report.Applied.Rejected != a.syncLastRejected
	a.syncLastRejected = report.Applied.Rejected
	moved := report.Pushed > 0 || applied > 0 || report.BlobsPushed > 0 || report.BlobsPulled > 0 || rejectedChanged
	endpointChanged := a.lastSyncVia != "" && a.lastSyncVia != report.Endpoint
	a.lastSync = model.Now()
	a.lastSyncVia = report.Endpoint
	a.mu.Unlock()
	if moved || endpointChanged || loud {
		logf("SYNC ok via=%s pushed=%d pulled=%d +%d ~%d -%d rejected=%d blobs=%d/%d",
			report.Endpoint, report.Pushed, report.Pulled, report.Applied.Inserted,
			report.Applied.Updated, report.Applied.Deleted, report.Applied.Rejected,
			report.BlobsPushed, report.BlobsPulled)
	}
	// 实时模式下「什么都没变」就不吐状態，免得每 5 秒闪一下；
	// 被拒的条目/墓碑（kind 未知、content_hash 不一致或非法、图片 content 不是哈希）必须让用户看见，否则就是「同步没报错但东西没了」
	if loud || report.Pushed > 0 || applied > 0 || report.Applied.Rejected > 0 {
		status := fmt.Sprintf("✅ %s · 推 %d / 拉 %d（改动 %d）",
			report.Endpoint, report.Pushed, report.Pulled, applied)
		if n := report.Applied.Rejected; n > 0 {
			status += fmt.Sprintf(" · 拒 %d", n)
		}
		a.setSyncStatus(status)
	}
	if applied > 0 {
		a.Refresh()
	}
}

// syncStuckReason 卡住时的排查提示：只有 macOS 钥匙串会弹授权框，其它平台不能这么说。
func syncStuckReason() string {
	if runtime.GOOS == "darwin" {
		return "可能有个" + clipsync.SecretStoreName() + "授权弹窗在等确认"
	}
	return "常见原因：网络/同步入口不可达，或读取" + clipsync.SecretStoreName() + "失败"
}

// SyncStatus 是最近一次同步的状态文字。
func (a *App) SyncStatus() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.syncMsg != "" {
		return a.syncMsg
	}
	if a.lastSync == "" {
		return ""
	}
	return "上次同步 " + model.RelativeTime(a.lastSync) + " · " + a.lastSyncVia
}

func (a *App) setSyncStatus(text string) {
	a.mu.Lock()
	a.syncMsg = text
	a.mu.Unlock()
	a.invalidate()
}

// syncErrorLog 给 runSync 的 SYNC ERROR 日志节流：同一故障签名 10 分钟最多一条。
// 只影响日志，底栏状态仍每次新鲜写入（用户主动看的时候必须看到当下结果）。
var syncErrorLog = logfile.NewThrottle(10 * time.Minute)

// autoSyncFails / autoSyncNext 是 ticker 自动同步的退避状态：连续失败次数与下一轮最早
// 允许时刻。只由 runSync 写、ticker 读。
// 截止时刻用 time.Time（保留 time.Now().Add 的 monotonic 读数，用 Before 比较），
// 不用 UnixNano：系统墙钟被 NTP 步进/手工回拨时，自动同步不会被静默锁死到墙钟追回。
// 手动同步（StartSync/startSyncWith）与实时推送（RequestRealtimeSync）不查这个闸，照常尝试；
// 退避只让 ticker 自动轮让路，避免 NAS 离线时每 5 秒一轮空转 + 刷日志。
var (
	autoSyncFails  atomic.Int64
	autoSyncNextMu sync.Mutex
	autoSyncNext   time.Time // 零值 = 不限制
)

func setAutoSyncNext(t time.Time) {
	autoSyncNextMu.Lock()
	autoSyncNext = t
	autoSyncNextMu.Unlock()
}

func getAutoSyncNext() time.Time {
	autoSyncNextMu.Lock()
	t := autoSyncNext
	autoSyncNextMu.Unlock()
	return t
}

// syncBasePeriod 是自动同步的基础节拍：实时模式看 PullIntervalSecs，否则 IntervalSecs。
func syncBasePeriod(cfg clipsync.Config) time.Duration {
	if cfg.Realtime {
		return time.Duration(cfg.PullIntervalSecs()) * time.Second
	}
	return time.Duration(cfg.IntervalSecs) * time.Second
}

// noteSyncFailure 记一次失败，并按退避阶梯安排下一轮自动同步。
func noteSyncFailure(cfg clipsync.Config) {
	fails := autoSyncFails.Add(1)
	delay := clipsync.NextDelay(int(fails), syncBasePeriod(cfg))
	setAutoSyncNext(time.Now().Add(delay))
}

// noteSyncSuccess 清零退避状态：成功一次就回到基础节拍。
func noteSyncSuccess() {
	autoSyncFails.Store(0)
	setAutoSyncNext(time.Time{})
}

// StartAutoSync 开自动同步：实时模式走短间隔拉取，否则用 IntervalSecs。
func (a *App) StartAutoSync() {
	cfg := clipsync.LoadConfig(a.Paths)
	if !cfg.Enabled {
		return
	}
	period := time.Duration(cfg.IntervalSecs) * time.Second
	if cfg.Realtime {
		period = time.Duration(cfg.PullIntervalSecs()) * time.Second
	} else if cfg.IntervalSecs < 60 {
		return
	}
	logf("SYNC loop period=%s realtime=%v", period, cfg.Realtime)
	autoSyncFails.Store(0)
	setAutoSyncNext(time.Time{})
	go func() {
		ticker := time.NewTicker(period)
		defer ticker.Stop()
		for range ticker.C {
			hard := a.CheckSyncStuck()
			if !clipsync.LoadConfig(a.Paths).Enabled {
				continue
			}
			// 还有一轮真没返回（哪怕被判卡住）就别再叠加：攒着的话，钥匙串弹窗
			// 一被允许，所有停着的轮次会同时醒来一起推同一个包。
			if a.syncAlive.Load() && !hard {
				continue
			}
			// 连续失败退避：ticker 仍是基础节拍，未到下一轮允许时刻就跳过。
			// 不重建 ticker，免得和看门狗的节拍判断打架。
			if next := getAutoSyncNext(); !next.IsZero() && time.Now().Before(next) {
				continue
			}
			// 必须另起 goroutine：这一轮如果卡在钥匙串弹窗上，
			// 直接在这里同步调用会把 ticker 循环本身堵死，看门狗跟着一起停摆。
			go a.runSync(false)
		}
	}()
}
