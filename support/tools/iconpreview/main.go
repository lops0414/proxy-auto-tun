//go:build ignore

// iconpreview 把多个 DPI 尺寸、五种状态的托盘图标拼成一张放大预览图，
// 用来人工确认小尺寸下是否清晰、圆点描边是否完整。
//
//	go run tools/iconpreview/main.go -out preview.png -scale 8
package main

import (
	"bytes"
	"flag"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"os"
	"strings"

	"proxy-auto-tun/app"
	"proxy-auto-tun/ui"
)

func main() {
	out := flag.String("out", "preview.png", "输出路径")
	scale := flag.Int("scale", 8, "放大倍数")
	sizeList := flag.String("sizes", "16,20,24,32,48", "要预览的尺寸，逗号分隔")
	flag.Parse()

	var sizes []int
	for _, part := range strings.Split(*sizeList, ",") {
		var n int
		if _, err := fmt.Sscanf(strings.TrimSpace(part), "%d", &n); err != nil {
			continue
		}
		sizes = append(sizes, n)
	}

	states := []app.State{
		app.StateStopped,
		app.StateStarting,
		app.StateRunning,
		app.StateDegraded,
		app.StateError,
	}

	const gap = 10
	cell := 0
	for _, s := range sizes {
		if s > cell {
			cell = s
		}
	}
	cellPx := cell * (*scale)
	w := len(states)*cellPx + (len(states)+1)*gap
	h := len(sizes)*cellPx + (len(sizes)+1)*gap

	canvas := image.NewRGBA(image.Rect(0, 0, w, h))
	// 深灰背景，模拟 Windows 深色任务栏。
	draw.Draw(canvas, canvas.Bounds(), &image.Uniform{C: color.RGBA{32, 34, 38, 255}}, image.Point{}, draw.Src)

	for row, size := range sizes {
		for col, st := range states {
			data, err := ui.IconAt(st, size)
			if err != nil {
				fmt.Fprintln(os.Stderr, "icon:", err)
				os.Exit(1)
			}
			src, err := png.Decode(bytes.NewReader(data))
			if err != nil {
				fmt.Fprintln(os.Stderr, "decode:", err)
				os.Exit(1)
			}
			x0 := gap + col*(cellPx+gap)
			y0 := gap + row*(cellPx+gap)
			// 最近的整数倍放大，保留像素细节。
			for y := 0; y < cellPx; y++ {
				for x := 0; x < cellPx; x++ {
					sx := x / (*scale)
					sy := y / (*scale)
					if sx < size && sy < size {
						canvas.Set(x0+x, y0+y, src.At(sx, sy))
					}
				}
			}
		}
	}

	var buf bytes.Buffer
	if err := png.Encode(&buf, canvas); err != nil {
		fmt.Fprintln(os.Stderr, "encode:", err)
		os.Exit(1)
	}
	if err := os.WriteFile(*out, buf.Bytes(), 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "write:", err)
		os.Exit(1)
	}
	fmt.Println("wrote", *out)
}
