//go:build !darwin

package ocr

// recognize 在非 macOS 上是空实现：Windows 的 WinRT OCR 还没做过可行性验证（见方案卡 P6b），
// 接口先留着，设置项在那边隐藏。
func recognize([]byte) (string, error) {
	return "", ErrUnsupported
}
