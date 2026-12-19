package sync

import (
	"fmt"
	"testing"
	"time"
)

func TestNextDelay(t *testing.T) {
	base := 5 * time.Second
	cases := []struct {
		fail int
		want time.Duration
	}{
		{0, 5 * time.Second},
		{1, 30 * time.Second},
		{2, 2 * time.Minute},
		{3, 5 * time.Minute},
		{4, 5 * time.Minute},
		{99, 5 * time.Minute},
	}
	for _, c := range cases {
		if got := NextDelay(c.fail, base); got != c.want {
			t.Errorf("NextDelay(%d, %s) = %s，期望 %s", c.fail, base, got, c.want)
		}
		if c.fail < 0 {
			continue
		}
	}
	// 负数按「没失败」处理
	if got := NextDelay(-1, base); got != base {
		t.Errorf("NextDelay(-1, %s) = %s，期望 base", base, got)
	}
}

// TestNextDelayNeverBelowBase 非实时模式基础节拍大于退避阶梯时，
// 失败后的间隔不得短于 base；base 落在阶梯之间时按 max(base, 阶梯) 取。
func TestNextDelayNeverBelowBase(t *testing.T) {
	cases := []struct {
		base time.Duration
		fail int
		want time.Duration
	}{
		// base 大于全部阶梯：一律退化为 base
		{30 * time.Minute, 1, 30 * time.Minute},
		{30 * time.Minute, 2, 30 * time.Minute},
		{30 * time.Minute, 3, 30 * time.Minute},
		{30 * time.Minute, 4, 30 * time.Minute},
		{30 * time.Minute, 99, 30 * time.Minute},
		// base 落在 30s 与 2min 之间
		{time.Minute, 1, time.Minute},
		{time.Minute, 2, 2 * time.Minute},
		// base 落在 30s 阶梯与 2min 之间（大于 30s）
		{40 * time.Second, 1, 40 * time.Second},
		{40 * time.Second, 2, 2 * time.Minute},
	}
	for _, c := range cases {
		if got := NextDelay(c.fail, c.base); got != c.want {
			t.Errorf("NextDelay(%d, %s) = %s，期望 %s", c.fail, c.base, got, c.want)
		}
	}
}

// TestSkipLogMeterBoundedAndOldestEviction 灌入超过上限的 key：两表都有界、
// 按最旧优先淘汰，再 Allow 后 Delete 验证 m.keys 与 th 同步清空。
// （本卡 scope 只含 backoff_test.go 不含 sync_test.go，skipLogMeter 的覆盖用例放这里。）
func TestSkipLogMeterBoundedAndOldestEviction(t *testing.T) {
	const total = skipLogMaxKeys + 8
	m := newSkipLogMeter(time.Hour)
	for i := 0; i < total; i++ {
		key := fmt.Sprintf("k-%04d", i)
		if !m.Allow(key) {
			t.Fatalf("新 key %s 首次应放行", key)
		}
		time.Sleep(time.Millisecond) // 1ms 间隔，避免低精度时钟下放行时刻并列导致淘汰不确定
	}

	// m.keys 有界
	m.mu.Lock()
	keysLen := len(m.keys)
	m.mu.Unlock()
	if keysLen != skipLogMaxKeys {
		t.Fatalf("m.keys 应有界 %d，实际 %d", skipLogMaxKeys, keysLen)
	}
	// th 表也有界：所有灌入的 key 里只剩上限那么多
	thLen := 0
	for i := 0; i < total; i++ {
		if _, ok := m.Load(fmt.Sprintf("k-%04d", i)); ok {
			thLen++
		}
	}
	if thLen != skipLogMaxKeys {
		t.Fatalf("th 表应有界 %d，实际 %d", skipLogMaxKeys, thLen)
	}

	// 最旧的前 8 个被淘汰：两表都应查不到
	for i := 0; i < total-skipLogMaxKeys; i++ {
		key := fmt.Sprintf("k-%04d", i)
		m.mu.Lock()
		_, inKeys := m.keys[key]
		m.mu.Unlock()
		if inKeys {
			t.Errorf("最旧 key %s 应被淘汰出 m.keys", key)
		}
		if _, ok := m.Load(key); ok {
			t.Errorf("最旧 key %s 应被淘汰出 th", key)
		}
	}
	// 边界与最新 key 仍在两表，且 th 仍节流
	for _, i := range []int{total - skipLogMaxKeys, total - 1} {
		key := fmt.Sprintf("k-%04d", i)
		m.mu.Lock()
		_, inKeys := m.keys[key]
		m.mu.Unlock()
		if !inKeys {
			t.Errorf("较新的 key %s 不应被淘汰出 m.keys", key)
		}
		if _, ok := m.Load(key); !ok {
			t.Errorf("较新的 key %s 不应被淘汰出 th", key)
		}
		if m.Allow(key) {
			t.Errorf("仍在窗口内的 %s 再次 Allow 应被节流", key)
		}
	}

	// Allow 后 Delete：两张表同步清空，随后可重新放行
	const fresh = "fresh-key"
	if !m.Allow(fresh) {
		t.Fatal("新 key 首次应放行")
	}
	m.Delete(fresh)
	m.mu.Lock()
	_, inKeys := m.keys[fresh]
	m.mu.Unlock()
	if inKeys {
		t.Error("Delete 后 m.keys 应清空")
	}
	if _, ok := m.Load(fresh); ok {
		t.Error("Delete 后 th 条目应清空")
	}
	if !m.Allow(fresh) {
		t.Fatal("Delete 后重新 Allow 应放行")
	}
}

// TestSkipLogMeterExpiredSweep 覆盖超限 Allow 时的「过期清扫」分支：
// 窗口极短，先灌满上限个 key，等它们全部过期，再加第 skipLogMaxKeys+1 个 key
// 触发清扫，断言旧 key 在 m.keys 与 th 两表均被清掉。
func TestSkipLogMeterExpiredSweep(t *testing.T) {
	m := newSkipLogMeter(time.Nanosecond)
	for i := 0; i < skipLogMaxKeys; i++ {
		if !m.Allow(fmt.Sprintf("old-%04d", i)) {
			t.Fatalf("新 key 首次应放行 old-%04d", i)
		}
	}
	time.Sleep(time.Millisecond) // 1ms >> 1ns 窗口，确保旧条目全部过期

	const fresh = "fresh-after-expire"
	if !m.Allow(fresh) {
		t.Fatal("新 key 首次应放行")
	}
	m.mu.Lock()
	keysLen := len(m.keys)
	_, freshInKeys := m.keys[fresh]
	m.mu.Unlock()
	if keysLen != 1 || !freshInKeys {
		t.Fatalf("过期清扫后 m.keys 应只剩新 key，实际 len=%d fresh=%v", keysLen, freshInKeys)
	}
	if _, ok := m.Load(fresh); !ok {
		t.Fatal("新 key 应留在 th 表")
	}
	for _, i := range []int{0, skipLogMaxKeys - 1} {
		key := fmt.Sprintf("old-%04d", i)
		m.mu.Lock()
		_, inKeys := m.keys[key]
		m.mu.Unlock()
		if inKeys {
			t.Errorf("过期 key %s 应被清出 m.keys", key)
		}
		if _, ok := m.Load(key); ok {
			t.Errorf("过期 key %s 应被 Forget 出 th", key)
		}
	}
}
