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

// MaxBytes 是送进识别的图片上限：4MB 以上的图会吃满内存，收益也低。
const MaxBytes = 4 << 20

// ErrUnsupported 表示这个平台没有实现（Windows 留空实现，设置项也隐藏）。
var ErrUnsupported = errors.New("这个平台暂不支持图片文字识别")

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
	// 再只读文件头校验一遍：损坏/不是图片的字节交给 Vision 会**抛 ObjC 异常**，
	// 那个异常 Go 侧接不住（进程直接 abort），所以必须在进框架前挡掉。
	if _, _, err := image.DecodeConfig(bytes.NewReader(data)); err != nil {
		return "", fmt.Errorf("不是能识别的图片：%w", err)
	}
	return recognize(data)
}
