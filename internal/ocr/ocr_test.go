package ocr

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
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

// TestTextRejectsHugePixels 端到端钉住「DecodeConfig 的尺寸 → 像素闸门」这条路径：
// 只拼一个 IHDR 声明 20000×20000 的 PNG 头（不造像素，也不占内存），Text 要在像素闸门就报错。
// 只单测 checkPixels 挡不住回归——调用被挪走或传错参数时那些用例仍全绿。
func TestTextRejectsHugePixels(t *testing.T) {
	_, err := Text(hugeHeaderPNG(20000, 20000))
	if err == nil || !strings.Contains(err.Error(), "像素") {
		t.Fatalf("20000×20000 的头应当被像素闸门拒掉：%v", err)
	}
}

// hugeHeaderPNG 拼一个只有 IHDR 的 PNG：DecodeConfig 只读头，够触发像素闸门。
func hugeHeaderPNG(w, h uint32) []byte {
	data := make([]byte, 13)
	binary.BigEndian.PutUint32(data[0:], w)
	binary.BigEndian.PutUint32(data[4:], h)
	data[8], data[9], data[10], data[11], data[12] = 8, 2, 0, 0, 0 // 位深/真彩色/无压缩/无过滤/非隔行
	chunk := append([]byte("IHDR"), data...)

	var b bytes.Buffer
	b.Write([]byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a})
	binary.Write(&b, binary.BigEndian, uint32(len(data)))
	b.Write(chunk)
	crc := crc32.NewIEEE()
	crc.Write(chunk)
	binary.Write(&b, binary.BigEndian, crc.Sum32())
	return b.Bytes()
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
