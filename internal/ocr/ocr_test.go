package ocr

import (
	"bytes"
	"image"
	"image/png"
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

// TestBrokenImageDoesNotPanic 损坏/截断的图片只报错，不崩、不 panic。
func TestBrokenImageDoesNotPanic(t *testing.T) {
	// 一张真 PNG，再故意截断：IHDR 完好、IDAT 被切掉一半（只读文件头挡不住这种）
	full := pngBytes(t, 64, 48)
	cases := [][]byte{
		[]byte("这不是图片"),
		{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}, // PNG 头之后什么都没有
		make([]byte, 1024),
		full[:len(full)/2],
		full[:len(full)-4],
	}
	for i, c := range cases {
		if _, err := Text(c); err == nil {
			t.Fatalf("第 %d 个损坏的图应当报错（%d 字节）", i, len(c))
		}
	}
}

// TestPixelCap 像素上限必须钉在 4000 万这条线上：
// 4K 截图（约 830 万）要放行，刚过上限一点点就要拒——不然「差 10 倍」那种错值也能通过。
//
// 这里直接测 checkPixels（尺寸检查），不真的造 4000 万像素的图：那要 324MB 内存。
func TestPixelCap(t *testing.T) {
	cases := []struct {
		w, h int
		ok   bool
	}{
		{3840, 2160, true},    // 4K 截图：必须放行
		{5120, 2880, true},    // 5K：也在上限内
		{6324, 6324, true},    // ≈3999 万，刚好在线上
		{6325, 6325, false},   // ≈4001 万，刚过线
		{20000, 20000, false}, // 高压缩比的大图
		{0, 100, false},       // 尺寸不合法
		{-1, 100, false},
	}
	for _, c := range cases {
		err := checkPixels(c.w, c.h)
		if c.ok && err != nil {
			t.Fatalf("%d×%d 应当放行：%v", c.w, c.h, err)
		}
		if !c.ok && err == nil {
			t.Fatalf("%d×%d 应当被拒", c.w, c.h)
		}
	}
}

// pngBytes 造一张纯色 PNG（同色块压缩率高，便于测像素上限）。
func pngBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := range img.Pix {
		img.Pix[i] = 0x80
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}
