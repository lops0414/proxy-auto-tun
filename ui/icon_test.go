package ui

import (
	"bytes"
	"image"
	"image/png"
	"math"
	"testing"

	"proxy-auto-tun/app"
)

// 每个 DPI 档位都必须生成原生尺寸的图标，状态圆点颜色必须正确。
func TestIconAtSizes(t *testing.T) {
	sizes := []int{16, 20, 24, 28, 32, 36, 40, 48}
	states := []app.State{
		app.StateRunning,
		app.StateDegraded,
		app.StateStopped,
		app.StateError,
		app.StateStarting,
	}

	for _, size := range sizes {
		for _, st := range states {
			data, err := IconAt(st, size)
			if err != nil {
				t.Fatalf("size=%d state=%v: %v", size, st, err)
			}
			img, err := png.Decode(bytes.NewReader(data))
			if err != nil {
				t.Fatalf("size=%d state=%v: decode: %v", size, st, err)
			}
			if got := img.Bounds(); got != image.Rect(0, 0, size, size) {
				t.Fatalf("size=%d: 尺寸 = %v", size, got)
			}

			// 圆点圆心所在的像素必须是纯状态色。
			cx := int(math.Floor(dotCenterRatio * float64(size)))
			r, g, b, a := img.At(cx, cx).RGBA()
			want := stateColor(st)
			if a < 0xffff {
				t.Fatalf("size=%d state=%v: 圆点中心 alpha=%d", size, st, a)
			}
			if uint8(r>>8) != want.R || uint8(g>>8) != want.G || uint8(b>>8) != want.B {
				t.Fatalf("size=%d state=%v: 圆点颜色 #%02X%02X%02X, 期望 #%02X%02X%02X",
					size, st, r>>8, g>>8, b>>8, want.R, want.G, want.B)
			}

			// 圆点附近必须存在白色描边像素。
			if !hasWhiteRing(img, cx, int(math.Ceil(dotRingRatio*float64(size)))+2) {
				t.Fatalf("size=%d state=%v: 未找到白色描边", size, st)
			}

			// 背景必须透明，不能是实心方块。
			if _, _, _, a := img.At(0, 0).RGBA(); a != 0 {
				t.Fatalf("size=%d state=%v: 左上角应透明, alpha=%d", size, st, a)
			}
		}
	}
}

// hasWhiteRing 在圆点周围的方形区域里找接近纯白的像素。
func hasWhiteRing(img image.Image, cx, radius int) bool {
	x0, x1 := cx-radius, cx+radius
	for y := x0; y <= x1; y++ {
		for x := x0; x <= x1; x++ {
			if x < 0 || y < 0 || x >= img.Bounds().Dx() || y >= img.Bounds().Dy() {
				continue
			}
			r, g, b, a := img.At(x, y).RGBA()
			if a >= 0xffff && r >= 0xf0ff && g >= 0xf0ff && b >= 0xf0ff {
				return true
			}
		}
	}
	return false
}

func TestBaseAtSizes(t *testing.T) {
	for _, size := range []int{16, 24, 32, 48} {
		img, err := baseAt(size)
		if err != nil {
			t.Fatalf("baseAt(%d): %v", size, err)
		}
		if got := img.Bounds(); got != image.Rect(0, 0, size, size) {
			t.Fatalf("baseAt(%d) 尺寸 = %v", size, got)
		}
		// 球心正好压着赤道与中央经线（白色），取一个避开网格的球内点验色。
		c := img.NRGBAAt(size/3, size*2/3)
		if c.A != 0xff {
			t.Fatalf("baseAt(%d) 球内点应不透明，alpha=%d", size, c.A)
		}
		if !(c.B > c.G && c.G > c.R) {
			t.Fatalf("baseAt(%d) 球内点应为蓝色渐变，得到 #%02X%02X%02X", size, c.R, c.G, c.B)
		}
	}

	// 非预生成尺寸走盒式缩放，也应得到目标尺寸。
	img, err := baseAt(22)
	if err != nil {
		t.Fatalf("baseAt(22): %v", err)
	}
	if got := img.Bounds(); got != image.Rect(0, 0, 22, 22) {
		t.Fatalf("baseAt(22) 尺寸 = %v", got)
	}
}

func TestIconCache(t *testing.T) {
	a1, err := IconAt(app.StateRunning, 16)
	if err != nil {
		t.Fatal(err)
	}
	a2, _ := IconAt(app.StateRunning, 16)
	if !bytes.Equal(a1, a2) {
		t.Fatal("同状态同尺寸应命中缓存且内容一致")
	}
	b1, _ := IconAt(app.StateDegraded, 16)
	if bytes.Equal(a1, b1) {
		t.Fatal("运行中与降级图标不应相同")
	}
	c1, _ := IconAt(app.StateRunning, 32)
	if bytes.Equal(a1, c1) {
		t.Fatal("不同尺寸的图标不应相同")
	}
}

func TestTooltip(t *testing.T) {
	got := Tooltip(app.StateRunning, "TUN 运行中", "socks5://127.0.0.1:57777")
	want := "proxy-auto-tun · 运行中 · TUN 运行中（socks5://127.0.0.1:57777）"
	if got != want {
		t.Fatalf("Tooltip = %q, 期望 %q", got, want)
	}
	if s := Tooltip(app.StateStopped, "", ""); s == "" {
		t.Fatal("Tooltip 不应为空")
	}
}
