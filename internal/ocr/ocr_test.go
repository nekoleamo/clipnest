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

// TestTooManyPixelsIsRejected 高压缩比的大图按像素拦（20000×20000 的纯色 PNG 只有几 MB）。
func TestTooManyPixelsIsRejected(t *testing.T) {
	// 造一张宽得离谱但压得极小的图：只声明尺寸、像素全一样 → 文件很小
	big := pngBytes(t, 9000, 9000)
	if len(big) > MaxBytes {
		t.Fatalf("测试图太大（%d 字节），换个更窄的尺寸", len(big))
	}
	if _, err := Text(big); err == nil || !strings.Contains(err.Error(), "像素") {
		t.Fatalf("超大像素的图应当按像素拒绝：%v", err)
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
