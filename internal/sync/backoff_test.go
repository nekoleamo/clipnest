package sync

import (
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

// TestNextDelayNeverBelowBase 非实时模式基础节拍（默认 30min）大于退避阶梯时，
// 失败后的间隔不得短于 base。
func TestNextDelayNeverBelowBase(t *testing.T) {
	base := 30 * time.Minute
	for _, fail := range []int{1, 2, 3, 4, 99} {
		if got := NextDelay(fail, base); got != base {
			t.Errorf("NextDelay(%d, %s) = %s，应返回 base", fail, base, got)
		}
	}
}
