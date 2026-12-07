// glasscompose 把半透明的毛玻璃截图合成到一块纯色底上，用来看「背后是深色窗口时小字还读不读得清」。
//
//	go run ./cmd/glasscompose -in /tmp/panel-glass.png -out /tmp/panel-ondark.png
//	go run ./cmd/glasscompose -in /tmp/panel-glass.png -out /tmp/light.png -bg 240,240,238
//
// 为什么需要它：headless 渲染出的是带 alpha 的 PNG，直接看不出现实里「面板浮在别的窗口上」的效果。
package main

import (
	"flag"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"log"
	"os"
	"strconv"
	"strings"
)

func main() {
	in := flag.String("in", "", "输入 PNG（通常是 uishot -glass 的产物）")
	out := flag.String("out", "", "输出 PNG")
	bg := flag.String("bg", "40,44,52", "底色的 R,G,B（默认深灰，模拟深色窗口）")
	flag.Parse()
	if *in == "" || *out == "" {
		log.Fatal("用法：go run ./cmd/glasscompose -in panel.png -out ondark.png [-bg 40,44,52]")
	}
	c, err := parseRGB(*bg)
	if err != nil {
		log.Fatal(err)
	}

	src, err := os.Open(*in)
	if err != nil {
		log.Fatal(err)
	}
	defer src.Close()
	img, err := png.Decode(src)
	if err != nil {
		log.Fatal(err)
	}

	b := img.Bounds()
	under := image.NewRGBA(b)
	draw.Draw(under, b, &image.Uniform{c}, image.Point{}, draw.Src)
	draw.Draw(under, b, img, image.Point{}, draw.Over) // 叠上去：alpha 才起作用

	f, err := os.Create(*out)
	if err != nil {
		log.Fatal(err)
	}
	defer f.Close()
	if err := png.Encode(f, under); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("已合成 %s（底色 %s）\n", *out, *bg)
}

func parseRGB(s string) (color.RGBA, error) {
	parts := strings.Split(s, ",")
	if len(parts) != 3 {
		return color.RGBA{}, fmt.Errorf("底色要写成 R,G,B：%q", s)
	}
	var v [3]uint8
	for i, p := range parts {
		n, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil || n < 0 || n > 255 {
			return color.RGBA{}, fmt.Errorf("底色分量不合法：%q", p)
		}
		v[i] = uint8(n)
	}
	return color.RGBA{R: v[0], G: v[1], B: v[2], A: 255}, nil
}
