// Package ocr 是图片文字识别（macOS 走 Vision；其它平台留空实现）。
//
// 设计约束（与仓库其它平台能力一致）：
//   - 纯 Go、不引 cgo：Vision/Foundation 用 purego dlopen 进进程，ObjC 调用走 objc_msgSend；
//   - 识别在**后台串行**跑，主线程只收结果；失败只记日志，绝不影响采集与界面；
//   - 不开 shell、不发网络请求，图片数据只在进程内。
package ocr

import (
	"bytes"
	"errors"
	"fmt"
	"image"

	// 只校验、不解码：注册常见格式的解码器
	_ "image/jpeg"
	_ "image/png"
)

// MaxBytes / MaxPixels 是送进识别的双重上限。
//
// 只看字节数拦不住高压缩比的图：20000×20000 的纯色 PNG 只有 2.8MB，解出来却是 1.5GB 的 RGBA。
// 所以字节数管「读文件」，像素数管「解出来的内存」，两条都要过。
const (
	MaxBytes  = 4 << 20
	MaxPixels = 40_000_000 // 4000 万像素：4K 截图约 830 万，留足余量；再大解码就要几百 MB
)

// ErrUnsupported 表示这个平台没有实现（Windows 留空实现，设置项也隐藏）。
var ErrUnsupported = errors.New("这个平台暂不支持图片文字识别")

// checkPixels 是像素闸门：尺寸必须为正，且像素数不超过 MaxPixels。
func checkPixels(w, h int) error {
	if w <= 0 || h <= 0 {
		return fmt.Errorf("图片尺寸不合法（%d×%d）", w, h)
	}
	if int64(w)*int64(h) > MaxPixels {
		return fmt.Errorf("图片太大（%d×%d，超过 %d 万像素），跳过识别", w, h, MaxPixels/10000)
	}
	return nil
}

// Text 识别一张图片里的文字（PNG/JPEG 字节都行）。
//
// 返回的文本按 Vision 给出的顺序用换行拼接；没有文字时返回空串与 nil。
func Text(data []byte) (string, error) {
	if len(data) == 0 {
		return "", nil
	}
	if len(data) > MaxBytes {
		return "", fmt.Errorf("图片超过 %d MB，跳过识别", MaxBytes>>20)
	}
	// 进框架前必须**完整解码一遍**：损坏/截断/不是图片的字节交给 Vision 会抛 ObjC 异常，
	// 那个异常 Go 侧接不住（进程直接 abort）。只读文件头（DecodeConfig）挡不住
	// 「IHDR 完好、IDAT 被截断」这种，所以这里走 image.Decode；顺手拿走宽高做像素上限。
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return "", fmt.Errorf("不是能识别的图片：%w", err)
	}
	if err := checkPixels(cfg.Width, cfg.Height); err != nil {
		return "", err
	}
	if _, _, err := image.Decode(bytes.NewReader(data)); err != nil {
		return "", fmt.Errorf("图片解不开（可能被截断）：%w", err)
	}
	return recognize(data)
}
