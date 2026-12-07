package app

import (
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"testing"
	"time"

	"clipnest/internal/db"
	"clipnest/internal/store"
)

// TestOCRPipeline 采集到图片后排队识别、结果写回 ocr_text（识别入口换成假实现，不依赖 Vision）。
func TestOCRPipeline(t *testing.T) {
	a := newTestApp(t)
	a.mu.Lock()
	a.Settings.OCRImages = true
	a.mu.Unlock()

	old := recognizeImage
	recognizeImage = func([]byte) (string, error) { return "截图里的文字", nil }
	t.Cleanup(func() { recognizeImage = old })

	id := recordImage(t, a, 64, 40)
	a.enqueueOCR(id)

	deadline := time.Now().Add(3 * time.Second)
	for db.OCRText(a.Store.DB, id) == "" {
		if time.Now().After(deadline) {
			t.Fatal("识别结果没写回库里")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := a.OCRTextOf(id); got != "截图里的文字" {
		t.Fatalf("识别文字 %q", got)
	}

	// 搜图里的字要能命中这张图（整条链路：识别 → ocr_text → FTS/LIKE → 列表）
	a.SetQuery("截图里")
	rows := a.Rows()
	if len(rows) != 1 || rows[0].ID != id {
		t.Fatalf("按识别文字搜不到那张图：%+v", rows)
	}
	a.SetQuery("")
}

// TestOCRDisabledByDefault 开关默认关：没打开时排队函数直接返回，识别不跑。
func TestOCRDisabledByDefault(t *testing.T) {
	a := newTestApp(t)
	if a.Settings.OCRImages {
		t.Fatal("识别默认应当关着")
	}
	called := false
	old := recognizeImage
	recognizeImage = func([]byte) (string, error) { called = true; return "x", nil }
	t.Cleanup(func() { recognizeImage = old })

	id := recordImage(t, a, 32, 32)
	a.enqueueOCR(id)
	time.Sleep(100 * time.Millisecond)
	if called {
		t.Fatal("开关关着还跑识别了")
	}
	if db.OCRText(a.Store.DB, id) != "" {
		t.Fatal("开关关着却写回了识别文字")
	}
}

// recordImage 造一张图入库，返回 id。
func recordImage(t *testing.T, a *App, w, h int) int64 {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{R: 200, G: 180, B: 140, A: 255})
		}
	}
	path := filepath.Join(t.TempDir(), "shot.png")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(f, img); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := a.Store.Record(store.Captured{Image: &store.ImageBytes{PNG: data, Width: int64(w), Height: int64(h)}})
	if err != nil {
		t.Fatal(err)
	}
	return stored[0].Result.ID
}
