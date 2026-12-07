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
	"time"

	"clipnest/internal/ocr"
)

func main() {
	img := flag.String("img", "", "要识别的图片路径")
	flag.Parse()
	if *img == "" {
		log.Fatal("用法：go run ./cmd/ocrprobe -img /path/to.png")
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
