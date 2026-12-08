// 图片文字识别（OCR）的接线：采集到图片后排队识别，结果写回 ocr_text。
//
// 三条约定（方案卡已拍板）：
//   - 默认关，设置里打开；图片超过 4MB 不识别；
//   - 后台**串行**跑（Vision 单次几十到几百毫秒，并发开多路只会抢 CPU 与内存）；
//   - 失败只记日志，绝不重试、不影响采集与界面。
package app

import (
	"io"
	"os"
	"runtime"

	"clipnest/internal/clip"
	"clipnest/internal/db"
	"clipnest/internal/logfile"
	"clipnest/internal/model"
	"clipnest/internal/ocr"
	"clipnest/internal/paths"
)

// recognizeImage 是识别入口：测试里换成假实现，免得单测依赖 Vision。
var recognizeImage = ocr.Text

// ocrQueue 是排队等识别的条目（有界；满了就丢，识别是尽力而为的增强功能）。
var ocrQueue = make(chan ocrJob, 32)

// ocrJob 是一次待识别任务（只存 id，路径在后台自己解析，省得调用方读库）。
type ocrJob struct {
	app *App
	id  int64
}

// startOCRWorker 起后台串行识别（New 里调一次）。
func startOCRWorker() {
	go func() {
		for job := range ocrQueue {
			job.run()
		}
	}()
}

// run 在后台线程里读图、识别、写库。
func (j ocrJob) run() {
	item, ok, err := db.Get(j.app.Store.DB, j.id)
	if err != nil || !ok || item.Kind != model.KindImage {
		return
	}
	if item.Sensitive {
		return // 排队后被标成敏感了：同样不识别
	}
	if db.OCRText(j.app.Store.DB, j.id) != "" {
		return // 已经识别过（去重命中的老图片）
	}
	// content 来自同步/备份，是外部可控字段：先严格校验哈希，再拼路径（ImageOrigin 内部还会再削一次）
	hash, valid := paths.ImageHashOf(item.Content)
	if !valid {
		logf("OCR skip id=%d bad content=%q", j.id, logfile.Clip(item.Content, 64))
		return
	}
	path := j.app.Paths.ImageOrigin(hash)

	// 不信任 Stat：字符设备（/dev/zero）与稀疏文件能让 size 骗人，读的时候也按上限截断
	f, err := os.Open(path)
	if err != nil {
		logf("OCR open failed id=%d: %v", j.id, err)
		return
	}
	data, err := io.ReadAll(io.LimitReader(f, ocr.MaxBytes+1))
	f.Close()
	if err != nil {
		logf("OCR read failed id=%d: %v", j.id, err)
		return
	}
	if len(data) > ocr.MaxBytes {
		logf("OCR skip id=%d too large", j.id)
		return
	}
	text, err := recognizeImage(data)
	if err != nil {
		logf("OCR failed id=%d: %v", j.id, err)
		return
	}
	if text == "" {
		logf("OCR empty id=%d", j.id)
		return
	}
	if err := db.SetOCRText(j.app.Store.DB, j.id, text); err != nil {
		logf("OCR save failed id=%d: %v", j.id, err)
		return
	}
	logf("OCR ok id=%d runes=%d", j.id, len([]rune(text)))
	j.app.invalidate() // 列表/预览下一帧能读到 ocr_text
}

// enqueueOCR 把一张刚入库的图片排进识别队列（没开开关就直接返回）。
func (a *App) enqueueOCR(id int64) {
	set := a.settingsSnapshot()
	if !set.OCRImages {
		return
	}
	// 敏感条目（密码管理器/银行页这些被身份过滤打标的）不识别：
	// 识别会把像素里的口令转成明文写进 ocr_text 并进全文索引，等于绕过了契约 7 的意图。
	if item, ok, err := db.Get(a.Store.DB, id); err == nil && ok && item.Sensitive {
		logf("OCR skip sensitive id=%d", id)
		return
	}
	select {
	case ocrQueue <- ocrJob{app: a, id: id}:
	default:
		logf("OCR queue full, drop id=%d", id)
	}
}

// OCRAvailable 报告当前平台有没有识别能力（Windows 现在是空实现，设置项要隐藏）。
func (a *App) OCRAvailable() bool {
	return runtime.GOOS == "darwin"
}

// CopyOCRText 把识别文字复制到剪贴板（图片条目没法直接粘文字，给这一个出口）。
func (a *App) CopyOCRText(id int64) bool {
	text := db.OCRText(a.Store.DB, id)
	if text == "" {
		return false
	}
	item := model.Item{Kind: model.KindText, Content: text, ContentHash: model.ContentHash(model.KindText, text)}
	hashes, err := clip.WriteBack(item, a.Paths)
	if err != nil {
		a.SetStatus("❌ " + err.Error())
		return false
	}
	a.Guard.Expect(hashes...)
	a.SetStatus("已复制识别文字")
	return true
}

// OCRTextOf 取某条识别出来的文字（预览/详情用）。
func (a *App) OCRTextOf(id int64) string {
	return db.OCRText(a.Store.DB, id)
}
