// Package tray 提供系统托盘 GUI：菜单控制启停、动态状态圆点图标。
package ui

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"math"
	"sync"

	"proxy-auto-tun/app"
)

// 状态圆点的几何参数全部按图标边长等比缩放。
//
// 旧实现固定 32x32 再由 Windows 缩到 16x16，这是"图标发糊"的根因；
// 现在按 SM_CXSMICON 选原生尺寸，小尺寸也一样锐利。
const (
	dotCenterRatio = 0.734 // 圆点圆心（右下角）
	dotRingRatio   = 0.21  // 白色描边半径
	dotCoreRatio   = 0.145 // 彩色实心圆半径
)

// 状态颜色，严格按需求给定：
//
//	#00C853 绿 —— TUN 启动成功，流量正在被劫持转发
//	#D50000 红 —— 未启用代理，或代理失效已降级直连
//	#FFD600 黄 —— TUN 启动失败 / 权限异常 / 健康检查超时（中间警告）
var (
	colorRunning = color.NRGBA{R: 0x00, G: 0xC8, B: 0x53, A: 0xFF}
	colorDown    = color.NRGBA{R: 0xD5, G: 0x00, B: 0x00, A: 0xFF}
	colorWarn    = color.NRGBA{R: 0xFF, G: 0xD6, B: 0x00, A: 0xFF}
	colorRing    = color.NRGBA{R: 0xFF, G: 0xFF, B: 0xFF, A: 0xFF}
)

type iconKey struct {
	state app.State
	size  int
}

var (
	baseMu      sync.Mutex
	baseDecoded = make(map[int]*image.NRGBA) // 按生成时的尺寸解码
	baseScaled  = make(map[int]*image.NRGBA) // 非标准尺寸的缩放结果

	iconMu    sync.Mutex
	iconCache = make(map[iconKey][]byte)
)

// stateColor 把状态映射为圆点颜色。
func stateColor(st app.State) color.NRGBA {
	switch st {
	case app.StateRunning:
		return colorRunning
	case app.StateDegraded, app.StateStopped:
		return colorDown
	default:
		// Starting / Error 都是"还没成功"的中间态，用黄色提醒。
		return colorWarn
	}
}

// nearestBaseSize 选中与目标最接近的预生成尺寸。
func nearestBaseSize(size int) int {
	best, bestDiff := 0, 1<<30
	for s := range baseIcons {
		diff := s - size
		if diff < 0 {
			diff = -diff
		}
		if diff < bestDiff || (diff == bestDiff && s > best) {
			best, bestDiff = s, diff
		}
	}
	if best == 0 {
		best = 32
	}
	return best
}

// baseAt 返回指定边长的基础地球图标。优先使用原生生成的那一档；
// 落在档位之间的尺寸用盒式滤波缩放一次并缓存，避免每次重绘都算。
func baseAt(size int) (*image.NRGBA, error) {
	baseMu.Lock()
	defer baseMu.Unlock()

	if img, ok := baseScaled[size]; ok {
		return img, nil
	}

	srcSize := size
	if _, ok := baseIcons[size]; !ok {
		srcSize = nearestBaseSize(size)
	}

	src, ok := baseDecoded[srcSize]
	if !ok {
		raw, err := base64.StdEncoding.DecodeString(baseIcons[srcSize])
		if err != nil {
			return nil, fmt.Errorf("tray: 基础图标 Base64 解码失败(size=%d): %w", srcSize, err)
		}
		img, err := png.Decode(bytes.NewReader(raw))
		if err != nil {
			return nil, fmt.Errorf("tray: 基础图标 PNG 解码失败(size=%d): %w", srcSize, err)
		}
		nrgba := toNRGBA(img)
		baseDecoded[srcSize] = nrgba
		src = nrgba
	}

	out := src
	if srcSize != size {
		out = resizeBox(src, size)
	}
	baseScaled[size] = out
	return out, nil
}

func toNRGBA(src image.Image) *image.NRGBA {
	b := src.Bounds()
	dst := image.NewNRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(dst, dst.Bounds(), src, b.Min, draw.Src)
	return dst
}

// resizeBox 盒式滤波缩放。目标尺寸只可能与预生成档位差 1~2px，
// 盒式平均足以保持边缘干净，不需要引入图像库。
func resizeBox(src *image.NRGBA, size int) *image.NRGBA {
	sw, sh := src.Bounds().Dx(), src.Bounds().Dy()
	dst := image.NewNRGBA(image.Rect(0, 0, size, size))
	for y := 0; y < size; y++ {
		y0 := y * sh / size
		y1 := (y + 1) * sh / size
		if y1 <= y0 {
			y1 = y0 + 1
		}
		for x := 0; x < size; x++ {
			x0 := x * sw / size
			x1 := (x + 1) * sw / size
			if x1 <= x0 {
				x1 = x0 + 1
			}
			var r, g, b, a float64
			var n float64
			for yy := y0; yy < y1; yy++ {
				for xx := x0; xx < x1; xx++ {
					c := src.NRGBAAt(xx, yy)
					w := float64(c.A) / 255
					r += float64(c.R) * w
					g += float64(c.G) * w
					b += float64(c.B) * w
					a += float64(c.A)
					n++
				}
			}
			if n == 0 || a == 0 {
				continue
			}
			dst.SetNRGBA(x, y, color.NRGBA{
				R: uint8(math.Round(r / (a / 255))),
				G: uint8(math.Round(g / (a / 255))),
				B: uint8(math.Round(b / (a / 255))),
				A: uint8(math.Round(a / n)),
			})
		}
	}
	return dst
}

// Icon 返回某一状态的托盘图标，尺寸取当前系统的小图标尺寸（DPI 感知）。
func Icon(st app.State) ([]byte, error) {
	return IconAt(st, systemIconSize())
}

// IconAt 生成指定边长的托盘图标 PNG。
//
// 绘制流程（动态状态圆点的核心）：
//
//  1. 取该尺寸的基础地球图标（透明背景）；
//  2. draw.Draw 叠加半径较大的白色圆，作为描边；
//  3. draw.Draw 叠加半径较小的彩色圆，颜色由状态决定；
//  4. png.Encode 成字节流，交给 ui.SetIcon()。
//
// 圆点按边长等比缩放到右下角，16x16 下依旧带白描边、清晰可辨。
func IconAt(st app.State, size int) ([]byte, error) {
	if size < 16 {
		size = 16
	} else if size > 64 {
		size = 64
	}
	key := iconKey{state: st, size: size}

	iconMu.Lock()
	if b, ok := iconCache[key]; ok {
		iconMu.Unlock()
		return b, nil
	}
	iconMu.Unlock()

	src, err := baseAt(size)
	if err != nil {
		return nil, err
	}

	dst := image.NewRGBA(image.Rect(0, 0, size, size))
	draw.Draw(dst, dst.Bounds(), src, image.Point{}, draw.Src)

	center := math.Floor(dotCenterRatio*float64(size)) + 0.5
	ringR := dotRingRatio * float64(size)
	coreR := dotCoreRatio * float64(size)

	draw.Draw(dst, dst.Bounds(), circle(size, center, ringR, colorRing), image.Point{}, draw.Over)
	draw.Draw(dst, dst.Bounds(), circle(size, center, coreR, stateColor(st)), image.Point{}, draw.Over)

	var buf bytes.Buffer
	if err := png.Encode(&buf, dst); err != nil {
		return nil, fmt.Errorf("tray: 图标编码失败: %w", err)
	}
	out := buf.Bytes()

	iconMu.Lock()
	iconCache[key] = out
	iconMu.Unlock()
	return out, nil
}

// circle 生成一张指定边长的透明图层，圆心为 (center, center)，
// 边缘用超采样抗锯齿。先画图层再 draw.Over，能正确处理与地球本体的混合。
func circle(size int, center, radius float64, c color.NRGBA) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, size, size))
	ss := 8
	if size >= 32 {
		ss = 4
	}
	samples := float64(ss * ss)

	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			var hits int
			for sy := 0; sy < ss; sy++ {
				for sx := 0; sx < ss; sx++ {
					px := float64(x) + (float64(sx)+0.5)/float64(ss)
					py := float64(y) + (float64(sy)+0.5)/float64(ss)
					dx, dy := px-center, py-center
					if dx*dx+dy*dy <= radius*radius {
						hits++
					}
				}
			}
			if hits == 0 {
				continue
			}
			alpha := uint8(math.Round(float64(hits) / samples * float64(c.A)))
			img.SetNRGBA(x, y, color.NRGBA{R: c.R, G: c.G, B: c.B, A: alpha})
		}
	}
	return img
}

// Tooltip 生成鼠标悬停提示。Menu 里也用同一段文字，避免两处不一致。
func Tooltip(st app.State, detail, proxy string) string {
	text := "proxy-auto-tun · " + st.String()
	if detail != "" {
		text += " · " + detail
	}
	if proxy != "" && st == app.StateRunning {
		text += "（" + proxy + "）"
	}
	return text
}
