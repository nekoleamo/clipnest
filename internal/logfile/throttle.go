package logfile

import (
	"hash/fnv"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Throttle 按 key 节流同类日志：同一个 key 在 window 内最多放行一次。
//
// 同步循环里失败/跳过会周期性重复（5 秒一轮），不节流会把轮转日志刷满。
// 并发安全；key 由调用方决定（包名、错误签名等）。
type Throttle struct {
	window time.Duration
	mu     sync.Mutex
	last   map[string]time.Time
	now    func() time.Time
}

// NewThrottle 建一个窗口为 window 的节流器（window <= 0 时按不限流处理，但不用这么做）。
func NewThrottle(window time.Duration) *Throttle {
	return &Throttle{window: window, last: make(map[string]time.Time), now: time.Now}
}

// Allow 报告 key 这次是否放行；放行时记下当前时刻。
func (t *Throttle) Allow(key string) bool {
	if t == nil || t.window <= 0 {
		return true
	}
	now := t.now()
	t.mu.Lock()
	defer t.mu.Unlock()
	if last, ok := t.last[key]; ok && now.Sub(last) < t.window {
		return false
	}
	t.last[key] = now
	return true
}

// Forget 清掉某个 key：该对象恢复正常后，下次再出错要立刻能记。
func (t *Throttle) Forget(key string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	delete(t.last, key)
	t.mu.Unlock()
}

// Delete 是 Forget 的旧名（沿用 sync.Map 时代的调用点）。
func (t *Throttle) Delete(key string) { t.Forget(key) }

// Load 读 key 上次被放行的时刻（沿用 sync.Map 时代的调用点，测试也用）。
func (t *Throttle) Load(key string) (time.Time, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	v, ok := t.last[key]
	return v, ok
}

// Reset 清空全部节流状态（整轮同步成功后让下次报错立刻可记）。
func (t *Throttle) Reset() {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.last = make(map[string]time.Time)
	t.mu.Unlock()
}

// ErrorSignature 把一条错误信息归一化成「同类故障」的签名。
//
// 取首行，把连续数字（IP、端口、耗时等）替换成 #，再取 FNVA-64 哈希：
// 同一故障的每次文案只差数字时落到同一个 key；故障类型（首行文字）变了立刻不同。
func ErrorSignature(msg string) string {
	if i := strings.IndexAny(msg, "\r\n"); i >= 0 {
		msg = msg[:i]
	}
	var b strings.Builder
	b.Grow(len(msg))
	inDigit := false
	for _, r := range msg {
		if r >= '0' && r <= '9' {
			if !inDigit {
				b.WriteByte('#')
				inDigit = true
			}
			continue
		}
		inDigit = false
		b.WriteRune(r)
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(strings.TrimSpace(b.String())))
	return strconv.FormatUint(h.Sum64(), 16)
}
