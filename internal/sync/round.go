package sync

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"clipnest/internal/backup"
	clipdb "clipnest/internal/db"
	"clipnest/internal/logfile"
	"clipnest/internal/model"
	"clipnest/internal/paths"
)

// RunOnce 按配置跑一轮同步（建后端、取口令、选编解码）。
//
// UI 与定时任务都走这一条；错误都转成人能看懂的字符串。
func RunOnce(db *sql.DB, cfg Config, p paths.Paths) (SyncReport, error) {
	if err := cfg.Ready(); err != nil {
		return SyncReport{}, err
	}
	transport, ep, err := OpenTransport(cfg)
	if err != nil {
		return SyncReport{}, err
	}
	device := cfg.DeviceName

	if cfg.Encryption.Enabled {
		passphrase, err := secretGet(SecretService, device)
		if err != nil || passphrase == "" {
			return SyncReport{}, fmt.Errorf("%s里没有同步口令（先在设置里填一个）", SecretStoreName())
		}
		seal, open := backup.Sealer(passphrase)
		return runRound(db, transport, ep, device, p, seal, open, cfg)
	}
	return runRound(db, transport, ep, device, p, backup.Plain, backup.Plain, cfg)
}

// runRound 跑一轮并把入口写进报告；失败时清掉端点缓存，下一轮重新探测。
func runRound(db *sql.DB, transport Transport, ep Endpoint, deviceID string, p paths.Paths,
	encode, decode Coder, cfg Config) (SyncReport, error) {
	report, err := syncRound(db, transport, deviceID, p, encode, decode)
	report.Endpoint = ep.String()
	if err != nil {
		ForgetEndpoint(cfg.Backend)
		return report, err
	}
	// 这里不再每轮写日志：常驻进程 5 秒一轮，安静的时候不该刷屏。
	// 调用方（app.runSync）只在「有变化」时才记一行，含入口在内。
	return report, nil
}

// PackageKeepDays 是本机留多少天的增量包；更早的由本机自己删掉——只删本机名下的包
// （别人的包不碰；但两台设备同名时对方的包会被当成本机的，所以设备名必须不同）。
//
// 留几天的意义：对端离线期间它该拿的增量都还在。对端离线超过这么多天，那几包就没了
// —— 剪贴板历史按「一次性」对待，这个取舍写在这里，别当成可靠消息队列。
const PackageKeepDays = 7

// stampLayout 是包名里的时刻：定长 19 位（含毫秒），方便从文件名末尾切出来。
const stampLayout = "20060102T150405.000"

// stampOf 把 model.Now() 的时刻变成包名里的定长时间戳（解析不了就用当前时刻）。
func stampOf(at string) string {
	t, err := time.Parse(model.TimeLayout, at)
	if err != nil {
		return time.Now().UTC().Format(stampLayout)
	}
	return t.UTC().Format(stampLayout)
}

// packageName 是远端包名：<设备名>-<时刻>.json。
//
// 设备名在前、时刻在末尾定长：本机能按前缀认出自己的包来清理，也能从末尾切出时刻。
func packageName(device, at string) string { return device + "-" + stampOf(at) + ".json" }

// parsePackageName 拆包名；旧格式（只有 <设备名>.json，没有时刻）返回 ok=false，
// 那种包照样会被拉下来合并，只是没法按时刻跳过/清理。
func parsePackageName(name string) (device, stamp string, ok bool) {
	base := strings.TrimSuffix(name, ".json")
	n := len(stampLayout)
	if len(base) < n+2 || base[len(base)-n-1] != '-' {
		return "", "", false
	}
	stamp = base[len(base)-n:]
	if _, err := time.Parse(stampLayout, stamp); err != nil {
		return "", "", false
	}
	return base[:len(base)-n-1], stamp, true
}

// seenStamp 是本机已经吃过的、某设备最新的包时刻。
func seenStamp(db *sql.DB, device string) string {
	var at string
	err := db.QueryRow("SELECT value FROM meta WHERE key = ?", "sync_seen_"+device).Scan(&at)
	if err != nil {
		return ""
	}
	return at
}

// setSeenStamp 记下「这台设备的包吃到这一刻了」。
func setSeenStamp(db *sql.DB, device, stamp string) error {
	_, err := db.Exec(`INSERT INTO meta(key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, "sync_seen_"+device, stamp)
	return err
}

// freePackageName 返回一个还没被占用的包名：同一毫秒里连推两轮时把时刻往后挪一格，
// 否则后一轮会把前一轮覆盖掉（那就又变成「只留最近一次增量」了）。
func freePackageName(device, at string, existing []string) string {
	name := packageName(device, at)
	taken := map[string]bool{}
	for _, n := range existing {
		taken[n] = true
	}
	ts, err := time.Parse(stampLayout, stampOf(at))
	if err != nil {
		return name
	}
	for taken[name] {
		ts = ts.Add(time.Millisecond)
		name = packageName(device, ts.UTC().Format(model.TimeLayout))
	}
	return name
}

// syncRound 把本地增量推上去，再把别的设备的增量拉下来合并。
func syncRound(db *sql.DB, transport Transport, deviceID string, p paths.Paths, encode, decode Coder) (SyncReport, error) {
	var report SyncReport

	// 先看一眼远端有哪些包：推的时候要避开已占用的名字，拉的时候用同一份清单
	names, err := transport.List()
	if err != nil {
		return report, err
	}
	logRemoteOnce(names)

	// 1) 推：只发上次导出之后的变更，一包一个文件（<设备名>-<时刻>.json），互不覆盖
	since, err := lastExport(db)
	if err != nil {
		return report, err
	}
	changes, err := ExportChanges(db, since)
	if err != nil {
		return report, err
	}
	snippets, err := ExportSnippets(db, since)
	if err != nil {
		return report, err
	}
	exportedAt := model.Now()
	if len(changes) > 0 || len(snippets) > 0 {
		pkg := Package{
			Version:    FormatVersion,
			DeviceID:   deviceID,
			ExportedAt: exportedAt,
			Changes:    changes,
			Snippets:   snippets,
		}
		plain, err := MarshalPackage(pkg)
		if err != nil {
			return report, err
		}
		sealed, err := encode(plain)
		if err != nil {
			return report, err
		}
		if err := transport.Put(freePackageName(deviceID, exportedAt, names), sealed); err != nil {
			return report, err
		}
		report.Pushed = len(pkg.Changes) + len(pkg.Snippets)
		report.BlobsPushed = pushBlobs(transport, db, p, pkg.Changes)
	}
	// 没有变更也要记时间点，否则下次会把老变更再发一遍。
	if err := setLastExport(db, exportedAt); err != nil {
		return report, err
	}

	// 2) 拉：别人的包；自己的、以及已经吃过的按包名跳过
	for _, name := range names {
		owner, stamp, stamped := parsePackageName(name)
		if stamped {
			if owner == deviceID {
				continue // 自己的包
			}
			if stamp <= seenStamp(db, owner) {
				continue // 这一包（以及更早的）已经合并过了
			}
		} else if name == deviceID+".json" {
			continue // 旧格式的自打包
		}
		sealed, err := transport.Get(name)
		if err != nil {
			logSkipOnce(name, fmt.Sprintf("%v", err))
			continue
		}
		plain, err := decode(sealed)
		if err != nil {
			logSkipOnce(name, "解密失败（两端的加密口令不一致？）")
			continue
		}
		pkg, err := UnmarshalPackage(plain)
		if err != nil {
			logSkipOnce(name, fmt.Sprintf("%v", err))
			continue
		}
		if pkg.Version != FormatVersion {
			logSkipOnce(name, fmt.Sprintf("版本 %d 不支持", pkg.Version))
			continue
		}
		skipLogged.Forget(name) // 这一包能读了，以后再有新错就立刻记
		report.Pulled += len(pkg.Changes) + len(pkg.Snippets)
		applied, err := ApplyChanges(db, pkg.Changes)
		if err != nil {
			return report, err
		}
		report.Applied.merge(applied)
		rejectedTotal := applied.Rejected
		// 片段是独立的一段：按 sid 对齐、meta_at 更新的那份说了算
		if len(pkg.Snippets) > 0 {
			snipApplied, err := ApplySnippets(db, pkg.Snippets)
			if err != nil {
				return report, err
			}
			report.Applied.merge(snipApplied)
			rejectedTotal += snipApplied.Rejected
		}
		if rejectedTotal > 0 {
			Logf("SYNC rejected %d 条外来条目/墓碑/片段（kind 未知、content_hash 不一致/非法、图片 content 不是哈希、墓碑 deleted_at 非法、upsert 缺 item、条目/片段 updated_at/created_at/meta_at 非法、片段 sid 为空）", rejectedTotal)
		}
		report.BlobsPulled += pullBlobs(transport, db, p, pkg.Changes)
		// 吃起来哪一包就记到哪：下一轮不再重复下载（合并是幂等的，重复也没事，只是费流量）
		at := stampOf(pkg.ExportedAt)
		if stamped {
			at = stamp
		}
		if err := setSeenStamp(db, pkg.DeviceID, at); err != nil {
			return report, err
		}
	}

	// 3) 清理：自己的包留 PackageKeepDays 天，别人的一律不碰。
	//    删的原因是文件名不再覆盖，长期用下来会越攒越多。
	cleanupOwnPackages(transport, deviceID, names)
	return report, nil
}

// skipLogged 记「某个包上次为什么被跳过」的时刻，用来给日志节流。
var skipLogged = newSkipLogMeter(10 * time.Minute)

// skipLogMeter 给 logSkipOnce 做有界节流：key 是远端可控包名，只有成功解析才 Forget，
// 大量坏包名会让 map 只增不减。所以在 logfile.Throttle 外包一层：放行新 key 时按窗口清扫，
// 超过上限（skipLogMaxKeys）就从最旧的开始强制淘汰，保证内存有界。
type skipLogMeter struct {
	th     *logfile.Throttle
	window time.Duration
	mu     sync.Mutex
	keys   map[string]time.Time
}

// skipLogMaxKeys 是节流表条目上限（正常也就十来个设备/包名）。
const skipLogMaxKeys = 512

func newSkipLogMeter(window time.Duration) *skipLogMeter {
	return &skipLogMeter{
		th:     logfile.NewThrottle(window),
		window: window,
		keys:   make(map[string]time.Time),
	}
}

func (m *skipLogMeter) Allow(key string) bool {
	if !m.th.Allow(key) {
		return false
	}
	now := time.Now()
	m.mu.Lock()
	m.keys[key] = now
	if len(m.keys) > skipLogMaxKeys {
		for k, at := range m.keys {
			if now.Sub(at) >= m.window {
				delete(m.keys, k)
				m.th.Forget(k)
			}
		}
		// 窗口内短时间涌入大量新 key 时也强制淘汰：按放行时刻删最旧的，确保条目数有界。
		for len(m.keys) > skipLogMaxKeys {
			var oldest string
			var oldestAt time.Time
			for k, at := range m.keys {
				if k == key {
					continue
				}
				if oldest == "" || at.Before(oldestAt) {
					oldest, oldestAt = k, at
				}
			}
			if oldest == "" {
				break
			}
			delete(m.keys, oldest)
			m.th.Forget(oldest)
		}
	}
	m.mu.Unlock()
	return true
}

func (m *skipLogMeter) Forget(key string) {
	// 持 m.mu 先删 m.keys 再 Forget th：若先 Forget th 后删 m.keys，
	// 与并发 Allow（先 th.Allow 再锁 m.mu 写 m.keys）交错时，
	// 可能出现 th 里留了条目而 m.keys 失去追踪，逃出条目上限。
	m.mu.Lock()
	delete(m.keys, key)
	m.th.Forget(key)
	m.mu.Unlock()
}

// Delete 与 Load 沿用 sync.Map 时代的调用点（测试直接用）。
func (m *skipLogMeter) Delete(key string) { m.Forget(key) }

func (m *skipLogMeter) Load(key string) (time.Time, bool) { return m.th.Load(key) }

// logSkipOnce 同一个包最多 10 分钟记一次（节流键只有包名，不分错误类型）。
//
// 对端口令不对时这一包每 5 秒就会被重试一次；不节流的话日志两小时就能刷满 2MB
// 把有用的记录轮转掉（实测一天几百条一样的「解密失败」）。
func logSkipOnce(name, reason string) {
	// key 只用包名：调用方成功解析后 `skipLogged.Forget(name)` 清零，带上 reason 就永远删不掉
	// （条目只增不减，而 name 是远端可控的）。
	if !skipLogged.Allow(name) {
		return
	}
	Logf("SYNC skip %s: %s", logfile.Clip(name, 64), reason)
}

// lastRemoteLog 记上次记下来的远端清单，用来「变了才记一行」。
var lastRemoteLog string

// logRemoteOnce 远端包清单变了就记一行 —— 排查「两台没同步」时，
// 一张文件清单就能看出对端到底有没有在写、写的是新格式还是旧格式。
func logRemoteOnce(names []string) {
	// 只列**最新**的 20 个：names 是升序，包名里的时刻可排 → 尾部才是最新的；
	// 排查「两台没同步」要看的就是最新那一包，取头部只会列出一堆七八天前的旧包。
	shown := names
	more := ""
	if len(shown) > 20 {
		shown = shown[len(shown)-20:]
		more = " …（清单只列后 20 个）"
	}
	// 名字来自对端 PROPFIND 的 href（readLimited 上限 64MB）：逐条削长度，
	// 不然一个超长 href 就能撑爆这一行，并被 lastRemoteLog 永久占住。
	parts := make([]string, len(shown))
	for i, n := range shown {
		parts[i] = logfile.Clip(n, 64)
	}
	joined := strings.Join(parts, ",")
	key := fmt.Sprintf("%d|%s", len(names), joined)
	if key == lastRemoteLog {
		return
	}
	lastRemoteLog = key
	Logf("SYNC remote %d 个包：%s%s", len(names), joined, more)
}

// cleanupOwnPackages 删掉本机超过保留期的增量包。
//
// 只删自己的：别人的包什么时候能删，由那台机器自己判断（它才知道对端拉没拉过）。
func cleanupOwnPackages(transport Transport, device string, names []string) {
	cutoff := time.Now().UTC().AddDate(0, 0, -PackageKeepDays).Format(stampLayout)
	for _, name := range names {
		owner, stamp, ok := parsePackageName(name)
		if !ok || owner != device || stamp >= cutoff {
			continue
		}
		if err := transport.Remove(name); err != nil {
			Logf("SYNC 清理旧包 %s 失败：%v", logfile.Clip(name, 64), err)
		}
	}
}

// ResetExportWatermark 清掉「本地已导出到哪」，下一轮就重新导全量（条目 + 墓碑 + 片段）。
//
// 用途：对端在某一包上漏了（旧版本覆盖写、包过期被删、本机换过库），水位只会往前走，
// 不重置就永远补不回来。重推是幂等的：对端按时间戳判新旧，重复合并不会改坏数据。
func ResetExportWatermark(db *sql.DB) error {
	_, err := db.Exec("DELETE FROM meta WHERE key = 'sync_last_export'")
	return err
}

// lastExport 读上次导出的时间点。
func lastExport(db *sql.DB) (*string, error) {
	var at string
	err := db.QueryRow("SELECT value FROM meta WHERE key = 'sync_last_export'").Scan(&at)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &at, nil
}

func setLastExport(db *sql.DB, at string) error {
	_, err := db.Exec(`INSERT INTO meta(key, value) VALUES ('sync_last_export', ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, at)
	return err
}

// BlobPath 是图片在远端的位置：blobs/<hash 前2位>/<hash>.png（与本地分片一致）。
func BlobPath(hash string) string {
	// hash 来自 items.content（对端/备份写入的外部数据）：不合法就返回空串，调用方直接跳过。
	// 不校验的话 `../../x` 会顺着 LocalTransport 的 filepath.Join 写出同步目录、
	// 也会让 WebDAV 的 URL 多爬一层。
	if !paths.ValidImageHash(hash) {
		return ""
	}
	shard := hash[:2]
	return "blobs/" + shard + "/" + hash + ".png"
}

// pushBlobs 把包里的图片原图传到远端。
func pushBlobs(transport Transport, db *sql.DB, p paths.Paths, changes []Change) int {
	sent := 0
	for _, change := range changes {
		if change.Op != "upsert" || change.Item == nil || change.Item.Kind != string(model.KindImage) {
			continue
		}
		hash, ok := paths.ImageHashOf(change.Item.Content)
		if !ok {
			Logf("SYNC blob push skip bad content len=%d", len(change.Item.Content))
			continue
		}
		// 已经在远端的就别再传一遍：图片条目每改一次备注/置顶都会进增量，
		// 每次都整张重传的话（全量重推时更是几百兆）纯属浪费
		if done, err := clipdb.BlobSynced(db, hash); err == nil && done {
			continue
		}
		data, err := os.ReadFile(p.ImageOrigin(hash))
		if err != nil {
			Logf("SYNC blob missing local: %s", hash)
			continue
		}
		if err := transport.Put(BlobPath(hash), data); err != nil {
			Logf("SYNC blob push failed %s: %v", hash, err)
			continue
		}
		if err := clipdb.MarkBlobSynced(db, hash); err != nil {
			Logf("SYNC blob mark failed %s: %v", hash, err)
		}
		sent++
	}
	return sent
}

// pullBlobs 拉取包里本地还缺的图片原图（并顺手生成缩略图）。
func pullBlobs(transport Transport, db *sql.DB, p paths.Paths, changes []Change) int {
	got := 0
	for _, change := range changes {
		if change.Op != "upsert" || change.Item == nil || change.Item.Kind != string(model.KindImage) {
			continue
		}
		hash, ok := paths.ImageHashOf(change.Item.Content)
		if !ok {
			Logf("SYNC blob pull skip bad content len=%d", len(change.Item.Content))
			continue
		}
		origin := p.ImageOrigin(hash)
		if _, err := os.Stat(origin); err == nil {
			continue
		}
		data, err := transport.Get(BlobPath(hash))
		if err != nil {
			Logf("SYNC blob not on remote: %s", hash)
			continue
		}
		originPath, thumbPath, err := p.EnsureImageDirs(hash)
		if err != nil {
			Logf("SYNC blob dir failed %s: %v", hash, err)
			continue
		}
		if err := os.WriteFile(originPath, data, 0o600); err != nil {
			Logf("SYNC blob write failed %s: %v", hash, err)
			continue
		}
		// 缩略图失败不影响同步（面板退化成显示尺寸）
		_ = writeThumbnail(data, thumbPath)
		// 我们也算「远端已有」：以后本机重推历史时不用把它的原图再传一次
		if err := clipdb.MarkBlobSynced(db, hash); err != nil {
			Logf("SYNC blob mark failed %s: %v", hash, err)
		}
		got++
	}
	return got
}

// writeThumbnail 由 store 提供（这里用回调避免循环导入）。
var writeThumbnail = func(data []byte, to string) error {
	_ = data
	_ = to
	return nil
}

// SetThumbnailWriter 让宿主注入缩略图实现（store 包）。
func SetThumbnailWriter(fn func(data []byte, to string) error) {
	if fn != nil {
		writeThumbnail = fn
	}
}
