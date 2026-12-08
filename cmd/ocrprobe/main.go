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
	"sort"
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

// batch 跑一个目录（递归）：每张打出用时与行数，最后给平均用时（验收「单张 < 1.5s」用）。
//
// 第一张标 warmup：新进程第一次识别含 Vision 初始化（约 3s），不并进平均与最慢，
// 否则照清单判就是永远「不通过」。
func batch(dir string) {
	var (
		files   []string
		skipped int
	)
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			if path == dir {
				// 根目录本身就打不开（路径写错/没权限）：交回外层 log.Fatal，别报成「没有 png/jpg」
				return err
			}
			fmt.Printf("⚠️ 跳过 %s：%v\n", path, err)
			return nil // 单个子目录出错别把整轮验收打断
		}
		if d.IsDir() {
			return nil
		}
		switch strings.ToLower(filepath.Ext(d.Name())) {
		case ".png", ".jpg", ".jpeg":
			files = append(files, path)
		default:
			skipped++
		}
		return nil
	})
	if err != nil {
		log.Fatal(err)
	}
	if len(files) == 0 {
		log.Fatal("目录里没有 png/jpg")
	}
	sort.Strings(files)
	var total time.Duration
	timed := 0 // 只有真跑过识别的才算进平均（读失败的不计）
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
		if err != nil {
			// 失败不消耗 warmup 名额：真正含 Vision 初始化的那张要单独标出来
			fmt.Printf("❌ %s %s：%v\n", filepath.Base(path), elapsed.Round(time.Millisecond), err)
			failed++
			continue
		}
		timed++
		if timed > 1 { // 第一张成功的是 warmup（含 Vision 初始化），不计入平均与最慢
			total += elapsed
			if elapsed > slowest {
				slowest = elapsed
			}
		}
		label := filepath.Base(path)
		if timed == 1 {
			label += "（warmup，不计入平均）"
		}
		fmt.Printf("✅ %-42s %6s  %3d 行  %s\n", label,
			elapsed.Round(time.Millisecond), len(lines(text)), firstLine(text))
	}
	if timed > 1 {
		avg := total / time.Duration(timed-1)
		fmt.Printf("\n共 %d 张（失败 %d，另跳过 %d 个非 png/jpg）：热态平均 %s，最慢 %s\n",
			len(files), failed, skipped, avg.Round(time.Millisecond), slowest.Round(time.Millisecond))
	} else {
		// 成功样本不够时别把 0s 当实测值打出去：平均与最慢都没有意义
		fmt.Printf("\n共 %d 张（失败 %d，另跳过 %d 个非 png/jpg）：只成功识别了 %d 张，不足判据（第一张含 Vision 初始化），平均与最慢不打印；至少跑 3 张\n",
			len(files), failed, skipped, timed)
	}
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
