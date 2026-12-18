package sync

import "time"

// 自动同步连续失败后的重试间隔阶梯。
//
// 实测 NAS 离线时每 5 秒一轮 PROPFIND 全部失败、日志刷满；失败后退避到
// 30 秒 → 2 分钟 → 5 分钟，恢复/手动/实时推送仍即时尝试。
const (
	BackoffFirst  = 30 * time.Second
	BackoffSecond = 2 * time.Minute
	BackoffMax    = 5 * time.Minute
)

// NextDelay 返回连续失败 failCount 次后下一轮自动同步的间隔。
//
// failCount=0（上轮成功或还没跑过）直接用基础节拍 base；
// 1 次失败 → 30s，2 次 → 2min，3 次及以上 → 5min 封顶。
// 每个阶梯值与 base 取 max：非实时模式基础节拍本身可能远大于阶梯（默认 30min），
// 失败后绝不能把间隔缩到比健康节拍还短。
// 只约束 ticker 自动轮，手动同步与实时推送入口不受它限制。
func NextDelay(failCount int, base time.Duration) time.Duration {
	if failCount <= 0 {
		return base
	}
	step := BackoffMax
	switch failCount {
	case 1:
		step = BackoffFirst
	case 2:
		step = BackoffSecond
	}
	if step < base {
		return base
	}
	return step
}
