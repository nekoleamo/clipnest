//go:build darwin

// macOS 的识别实现：purego 载入 Vision/Foundation，ObjC 调用走 objc_msgSend。
//
// 踩过的坑（与 internal/sensitive 同源，别再踩）：
//   - 框架必须 Dlopen 进进程，否则 objc_getClass 返回 0；
//   - purego.RegisterLibFunc 失败是 panic，一律包 recover 转 error；
//   - 读 NSString 用 getCString:maxLength:encoding:，不要解 UTF8String 指针；
//   - 对象一律显式 alloc/init + release，不用 NSAutoreleasePool（drain 会偶发 SIGSEGV，实测）。
package ocr

import (
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

// recognitionLanguages 是识别语言顺序：中文优先，再把英文带上（代码/URL 里全是英文）。
var recognitionLanguages = []string{"zh-Hans", "zh-Hant", "en-US"}

var (
	visionOnce sync.Once
	visionErr  error
	visionLib  *visionObjC
)

// visionObjC 攒着 dlopen 出来的句柄与 objc_msgSend 的几种签名。
type visionObjC struct {
	keepAlive []uintptr

	class func(name uintptr) uintptr
	sel   func(name uintptr) uintptr
	// objc_msgSend 不能只用一种签名：参数个数不同，Go 类型必须对得上。
	send2 func(id, sel uintptr) uintptr
	send3 func(id, sel, a uintptr) uintptr
	send4 func(id, sel, a, b uintptr) uintptr
	send5 func(id, sel, a, b, c uintptr) uintptr

	nsData, nsArray, nsDictionary, nsString uintptr
	reqClass, handlerClass                  uintptr
	selAlloc, selInit, selRelease, selDict  uintptr
	selDataWithBytes, selWithObjects        uintptr
	selPerform, selResults, selCount        uintptr
	selObjectAt, selTopCandidates, selStr   uintptr
	selGetCString, selLevel, selLangFix     uintptr
	selInitWithData                         uintptr
	selInitWithBytes, selInitWithObjects    uintptr
	selInitWithUTF8, selSetLanguages        uintptr
}

// consts（Apple 的头文件值，别改）
const (
	nsUTF8StringEncoding     = 4
	recognitionLevelAccurate = 0
)

// recognize 是 darwin 的实际实现。
//
// 内存：**不用 NSAutoreleasePool**，每个对象都显式 alloc/init 自己持有、结束时逐个 release。
// 用池子时实测会在 drain 阶段偶发 SIGSEGV（fault 0x10，进程直接崩），而识别是后台增强功能，
// 崩一次就是整个 app 没；显式 release 的释放顺序完全可控，没有这个风险。
func recognize(image []byte) (string, error) {
	v, err := engine()
	if err != nil {
		return "", err
	}

	// NSData initWithBytes:length:（拷贝一份，之后不依赖 Go 侧内存）
	data := v.send4(v.send2(v.nsData, v.selAlloc), v.selInitWithBytes,
		uintptr(unsafe.Pointer(&image[0])), uintptr(len(image)))
	runtime.KeepAlive(image)
	if data == 0 {
		return "", fmt.Errorf("NSData 建不出来")
	}
	defer v.send2(data, v.selRelease)

	// 空的 options 字典
	opts := v.send2(v.send2(v.nsDictionary, v.selAlloc), v.selInit)
	if opts == 0 {
		return "", fmt.Errorf("NSDictionary 建不出来")
	}
	defer v.send2(opts, v.selRelease)

	// VNImageRequestHandler initWithData:options:
	handler := v.send4(v.send2(v.handlerClass, v.selAlloc), v.selInitWithData, data, opts)
	if handler == 0 {
		return "", fmt.Errorf("VNImageRequestHandler 建不出来")
	}
	defer v.send2(handler, v.selRelease)

	// VNRecognizeTextRequest：准确档 + 语言纠正 + 指定中文优先
	req := v.send2(v.send2(v.reqClass, v.selAlloc), v.selInit)
	if req == 0 {
		return "", fmt.Errorf("VNRecognizeTextRequest 建不出来")
	}
	defer v.send2(req, v.selRelease)
	v.send3(req, v.selLevel, recognitionLevelAccurate)
	v.send3(req, v.selLangFix, 1)
	if langs := v.languageArray(); langs != 0 {
		v.send3(req, v.selSetLanguages, langs)
		v.send2(langs, v.selRelease) // setRecognitionLanguages: 会自己 retain
	}

	// 请求数组（只放一个）
	requests := v.send4(v.send2(v.nsArray, v.selAlloc), v.selInitWithObjects,
		uintptr(unsafe.Pointer(&req)), 1)
	if requests == 0 {
		return "", fmt.Errorf("NSArray 建不出来")
	}
	defer v.send2(requests, v.selRelease)

	var errPtr uintptr
	ok := v.send4(handler, v.selPerform, requests, uintptr(unsafe.Pointer(&errPtr)))
	if debugOn() {
		fmt.Printf("DBG handler=%d req=%d requests=%d ok=%d errPtr=%d\n", handler, req, requests, ok, errPtr)
	}
	if ok == 0 {
		if errPtr != 0 {
			return "", fmt.Errorf("Vision 识别失败：%s", nsstring(v, v.send2(errPtr, v.selStr)))
		}
		return "", fmt.Errorf("Vision 识别失败（没有给出原因）")
	}

	results := v.send2(req, v.selResults)
	if results == 0 {
		return "", nil
	}
	count := int(v.send2(results, v.selCount))
	lines := make([]string, 0, count)
	for i := 0; i < count; i++ {
		obs := v.send3(results, v.selObjectAt, uintptr(i))
		if obs == 0 {
			continue
		}
		// topCandidates:1 → 取最可信的一条
		cands := v.send3(obs, v.selTopCandidates, 1)
		if cands == 0 || int(v.send2(cands, v.selCount)) == 0 {
			continue
		}
		cand := v.send3(cands, v.selObjectAt, 0)
		if cand == 0 {
			continue
		}
		if s := nsstring(v, v.send2(cand, v.selStr)); s != "" {
			lines = append(lines, s)
		}
	}
	return strings.Join(lines, "\n"), nil
}

// languageArray 建一个「中文优先 + 英文兜底」的 NSArray<NSString*>（+1 持有，调用方 release）。
func (v *visionObjC) languageArray() uintptr {
	if v.nsString == 0 || v.nsArray == 0 {
		return 0
	}
	objs := make([]uintptr, 0, len(recognitionLanguages))
	for _, name := range recognitionLanguages {
		s := withCString(name, func(p uintptr) uintptr {
			return v.send3(v.send2(v.nsString, v.selAlloc), v.selInitWithUTF8, p)
		})
		if s != 0 {
			objs = append(objs, s)
			defer v.send2(s, v.selRelease) // 数组会 retain，建完就能放
		}
	}
	if len(objs) == 0 {
		return 0
	}
	arr := v.send4(v.send2(v.nsArray, v.selAlloc), v.selInitWithObjects,
		uintptr(unsafe.Pointer(&objs[0])), uintptr(len(objs)))
	runtime.KeepAlive(objs)
	return arr
}

// nsstring 把 NSString 读成 Go 字符串（让系统写进我们的缓冲区，不解 UTF8String 指针）。
func nsstring(v *visionObjC, s uintptr) string {
	if s == 0 {
		return ""
	}
	buf := make([]byte, 4096) // 单行文字够用；超长的会被截断
	n := v.send5(s, v.selGetCString, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), nsUTF8StringEncoding)
	runtime.KeepAlive(buf)
	if n == 0 {
		return ""
	}
	for i, c := range buf {
		if c == 0 {
			return string(buf[:i])
		}
	}
	return string(buf)
}

// debugOn 只在排查时打开：CLIPNEST_OCR_DEBUG=1。
func debugOn() bool { return os.Getenv("CLIPNEST_OCR_DEBUG") != "" }

// engine 只做一次初始化；失败时缓存错误（每次识别都重试 dlopen 没意义）。
func engine() (*visionObjC, error) {
	visionOnce.Do(func() {
		visionLib, visionErr = loadVision()
	})
	return visionLib, visionErr
}

// loadVision 载入框架并绑定符号。
func loadVision() (*visionObjC, error) {
	v := &visionObjC{}
	for _, framework := range []string{
		"/System/Library/Frameworks/Foundation.framework/Foundation",
		"/System/Library/Frameworks/CoreGraphics.framework/CoreGraphics",
		"/System/Library/Frameworks/Vision.framework/Vision",
	} {
		if h, err := purego.Dlopen(framework, purego.RTLD_NOW|purego.RTLD_GLOBAL); err == nil {
			v.keepAlive = append(v.keepAlive, h)
		}
	}
	lib, err := purego.Dlopen("/usr/lib/libobjc.A.dylib", purego.RTLD_NOW|purego.RTLD_LOCAL)
	if err != nil {
		return nil, err
	}
	for _, b := range []struct {
		fn   any
		name string
	}{
		{&v.class, "objc_getClass"},
		{&v.sel, "sel_registerName"},
		{&v.send2, "objc_msgSend"},
		{&v.send3, "objc_msgSend"},
		{&v.send4, "objc_msgSend"},
		{&v.send5, "objc_msgSend"},
	} {
		if err := bindObjC(b.fn, lib, b.name); err != nil {
			return nil, err
		}
	}

	cls := func(name string) uintptr { return withCString(name, v.class) }
	sel := func(name string) uintptr { return withCString(name, v.sel) }

	v.nsData = cls("NSData")
	v.nsArray = cls("NSArray")
	v.nsDictionary = cls("NSDictionary")
	v.nsString = cls("NSString")
	v.reqClass = cls("VNRecognizeTextRequest")
	v.handlerClass = cls("VNImageRequestHandler")
	if v.nsData == 0 || v.nsArray == 0 || v.nsDictionary == 0 || v.nsString == 0 {
		return nil, fmt.Errorf("Foundation 里的类取不到（框架没载进进程？）")
	}
	if v.reqClass == 0 || v.handlerClass == 0 {
		return nil, fmt.Errorf("Vision 里的类取不到（VNRecognizeTextRequest/VNImageRequestHandler）")
	}

	v.selAlloc = sel("alloc")
	v.selInit = sel("init")
	v.selRelease = sel("release")
	v.selDict = sel("dictionary")
	v.selDataWithBytes = sel("dataWithBytes:length:")
	v.selWithObjects = sel("arrayWithObjects:count:")
	v.selPerform = sel("performRequests:error:")
	v.selResults = sel("results")
	v.selCount = sel("count")
	v.selObjectAt = sel("objectAtIndex:")
	v.selTopCandidates = sel("topCandidates:")
	v.selStr = sel("string")
	v.selGetCString = sel("getCString:maxLength:encoding:")
	v.selLevel = sel("setRecognitionLevel:")
	v.selLangFix = sel("setUsesLanguageCorrection:")
	v.selInitWithData = sel("initWithData:options:")
	v.selInitWithBytes = sel("initWithBytes:length:")
	v.selInitWithObjects = sel("initWithObjects:count:")
	v.selInitWithUTF8 = sel("initWithUTF8String:")
	v.selSetLanguages = sel("setRecognitionLanguages:")

	// 漏绑一个 selector 就是 objc_msgSend(…, 0)：直接打到地址 0 崩进程。
	// 这里一次问清楚，缺哪个就带着名字报错，别等真实识别时才崩。
	for name, s := range map[string]uintptr{
		"alloc": v.selAlloc, "init": v.selInit, "release": v.selRelease,
		"dataWithBytes:length:": v.selDataWithBytes, "arrayWithObjects:count:": v.selWithObjects,
		"performRequests:error:": v.selPerform, "results": v.selResults, "count": v.selCount,
		"objectAtIndex:": v.selObjectAt, "topCandidates:": v.selTopCandidates, "string": v.selStr,
		"getCString:maxLength:encoding:": v.selGetCString,
		"setRecognitionLevel:":           v.selLevel, "setUsesLanguageCorrection:": v.selLangFix,
		"initWithData:options:": v.selInitWithData, "initWithBytes:length:": v.selInitWithBytes,
		"initWithObjects:count:": v.selInitWithObjects, "initWithUTF8String:": v.selInitWithUTF8,
		"setRecognitionLanguages:": v.selSetLanguages,
	} {
		if s == 0 {
			return nil, fmt.Errorf("Vision 初始化失败：selector %q 没绑上", name)
		}
	}
	return v, nil
}

// withCString 把 Go 字符串转成 C 字符串传给 fn，**调用期间**由 Go 侧保活。
//
// 注意别写成「返回 uintptr 就完事」：那样字节切片可能在调用前就被回收。
func withCString[T any](s string, fn func(uintptr) T) T {
	b := append([]byte(s), 0)
	r := fn(uintptr(unsafe.Pointer(&b[0])))
	runtime.KeepAlive(b)
	return r
}

// bindObjC 绑定 ObjC 符号；purego 失败是 panic，这里转成 error。
func bindObjC(fn any, lib uintptr, name string) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("绑定 %s: %v", name, r)
		}
	}()
	purego.RegisterLibFunc(fn, lib, name)
	return nil
}
