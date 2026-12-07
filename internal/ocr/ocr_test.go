package ocr

import (
	"strings"
	"testing"
)

// TestOversizeIsRejected 超过 4MB 的图直接拒绝，不进识别（防吃满内存）。
func TestOversizeIsRejected(t *testing.T) {
	big := make([]byte, MaxBytes+1)
	_, err := Text(big)
	if err == nil || !strings.Contains(err.Error(), "MB") {
		t.Fatalf("超限没有明确报错：%v", err)
	}
}

// TestEmptyIsNoop 空字节直接返回空串，不碰框架。
func TestEmptyIsNoop(t *testing.T) {
	text, err := Text(nil)
	if err != nil || text != "" {
		t.Fatalf("空输入：%q %v", text, err)
	}
}

// TestBrokenImageDoesNotPanic 损坏的图片只报错，不崩、不 panic。
func TestBrokenImageDoesNotPanic(t *testing.T) {
	cases := [][]byte{
		[]byte("这不是图片"),
		{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}, // PNG 头之后什么都没有
		make([]byte, 1024),
	}
	for _, c := range cases {
		if _, err := Text(c); err == nil {
			t.Fatalf("损坏的图应当报错（%d 字节）", len(c))
		}
	}
}
