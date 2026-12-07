// ocrprobe 是识别能力的自检工具：把一张图片丢给 internal/ocr，打印识别出的文字。
//
//	go run ./cmd/ocrprobe -img /tmp/panel.png
//
// 真机验收（10 张真实截图识别率 ≥ 90%、单张 < 1.5s）就靠它跑：headless 测试验证不了识别质量。
package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"clipnest/internal/ocr"
)

func main() {
	img := flag.String("img", "", "要识别的图片路径")
	dir := flag.String("dir", "", "批量：识别目录里所有 png/jpg，逐张打印用时与行数（真机验收用）")
	flag.Parse()
	if *dir != "" {
		batch(*dir)
		return
	}
	if *img == "" {
		log.Fatal("用法：go run ./cmd/ocrprobe -img /path/to.png 或 -dir /path/to/shots")
	}
	data, err := os.ReadFile(*img)
	if err != nil {
		log.Fatal(err)
	}
	start := time.Now()
	text, err := ocr.Text(data)
	elapsed := time.Since(start)
	if err != nil {
		fmt.Printf("❌ 识别失败（%s）：%v\n", elapsed.Round(time.Millisecond), err)
		os.Exit(1)
	}
	fmt.Printf("✅ 用时 %s，识别出 %d 行\n---\n%s\n---\n", elapsed.Round(time.Millisecond), len(lines(text)), text)
}

// batch 跑一个目录：每张打出用时与行数，最后给平均用时（验收「单张 < 1.5s」用）。
func batch(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		log.Fatal(err)
	}
	var files []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		switch strings.ToLower(filepath.Ext(e.Name())) {
		case ".png", ".jpg", ".jpeg":
			files = append(files, filepath.Join(dir, e.Name()))
		}
	}
	if len(files) == 0 {
		log.Fatal("目录里没有 png/jpg")
	}
	var total time.Duration
	slowest := time.Duration(0)
	failed := 0
	for _, path := range files {
		data, err := os.ReadFile(path)
		if err != nil {
			fmt.Printf("❌ %s 读不到：%v\n", filepath.Base(path), err)
			failed++
			continue
		}
		start := time.Now()
		text, err := ocr.Text(data)
		elapsed := time.Since(start)
		total += elapsed
		if elapsed > slowest {
			slowest = elapsed
		}
		if err != nil {
			fmt.Printf("❌ %s %s：%v\n", filepath.Base(path), elapsed.Round(time.Millisecond), err)
			failed++
			continue
		}
		fmt.Printf("✅ %-28s %6s  %3d 行  %s\n", filepath.Base(path),
			elapsed.Round(time.Millisecond), len(lines(text)), firstLine(text))
	}
	fmt.Printf("\n共 %d 张（失败 %d）：平均 %s，最慢 %s\n",
		len(files), failed, (total / time.Duration(len(files))).Round(time.Millisecond), slowest.Round(time.Millisecond))
	if failed > 0 {
		os.Exit(1)
	}
}

// firstLine 取识别结果的第一行（一眼看出认得对不对）。
func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

func lines(s string) []string {
	var out []string
	cur := ""
	for _, r := range s {
		if r == '\n' {
			out = append(out, cur)
			cur = ""
			continue
		}
		cur += string(r)
	}
	if cur != "" {
		out = append(out, cur)
	}
	return out
}
