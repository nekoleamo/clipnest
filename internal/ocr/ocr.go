// Package ocr 是图片文字识别（macOS 走 Vision；其它平台留空实现）。
//
// 设计约束（与仓库其它平台能力一致）：
//   - 纯 Go、不引 cgo：Vision/Foundation 用 purego dlopen 进进程，ObjC 调用走 objc_msgSend；
//   - 识别在**后台串行**跑，主线程只收结果；失败只记日志，绝不影响采集与界面；
//   - 不开 shell、不发网络请求，图片数据只在进程内。
package ocr

import "errors"

// ErrUnsupported 表示这个平台没有实现（Windows 留空实现，设置项也隐藏）。
var ErrUnsupported = errors.New("这个平台暂不支持图片文字识别")

// Text 识别一张图片里的文字（PNG/JPEG 字节都行）。
//
// 返回的文本按 Vision 给出的顺序用换行拼接；没有文字时返回空串与 nil。
func Text(image []byte) (string, error) {
	if len(image) == 0 {
		return "", nil
	}
	return recognize(image)
}
