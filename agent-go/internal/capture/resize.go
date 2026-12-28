package capture

import (
	"image"
	"math"
)

// resizeToWidth 按目标最长边像素双线性缩放 RGBA 图像（maxWidth<=0 或原图不超宽时原样返回）。
// 纯 Go 实现，供 DXGI 后端输出使用。
func resizeToWidth(src *image.RGBA, maxWidth int) *image.RGBA {
	if src == nil {
		return nil
	}
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	if maxWidth <= 0 || sw <= maxWidth || sw <= 0 || sh <= 0 {
		return src
	}
	dw := maxWidth
	dh := int(math.Round(float64(sh) * float64(maxWidth) / float64(sw)))
	if dh < 1 {
		dh = 1
	}
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))

	type xWeight struct {
		x0, x1 int
		t      float64
	}
	xw := make([]xWeight, dw)
	for x := 0; x < dw; x++ {
		sx := (float64(x)+0.5)*float64(sw)/float64(dw) - 0.5
		x0 := int(math.Floor(sx))
		t := sx - float64(x0)
		if x0 < 0 {
			x0, t = 0, 0
		}
		if x0 >= sw-1 {
			x0 = sw - 1
			t = 0
		}
		x1 := x0 + 1
		if x1 >= sw {
			x1 = sw - 1
		}
		xw[x] = xWeight{x0: x0, x1: x1, t: t}
	}

	for y := 0; y < dh; y++ {
		sy := (float64(y)+0.5)*float64(sh)/float64(dh) - 0.5
		y0 := int(math.Floor(sy))
		ty := sy - float64(y0)
		if y0 < 0 {
			y0, ty = 0, 0
		}
		if y0 >= sh-1 {
			y0, ty = sh-1, 0
		}
		y1 := y0 + 1
		if y1 >= sh {
			y1 = sh - 1
		}
		di := dst.PixOffset(0, y)
		for x := 0; x < dw; x++ {
			wx := xw[x]
			o00 := src.PixOffset(b.Min.X+wx.x0, b.Min.Y+y0)
			o10 := src.PixOffset(b.Min.X+wx.x1, b.Min.Y+y0)
			o01 := src.PixOffset(b.Min.X+wx.x0, b.Min.Y+y1)
			o11 := src.PixOffset(b.Min.X+wx.x1, b.Min.Y+y1)
			w00 := (1 - wx.t) * (1 - ty)
			w10 := wx.t * (1 - ty)
			w01 := (1 - wx.t) * ty
			w11 := wx.t * ty
			for c := 0; c < 3; c++ {
				v := float64(src.Pix[o00+c])*w00 + float64(src.Pix[o10+c])*w10 +
					float64(src.Pix[o01+c])*w01 + float64(src.Pix[o11+c])*w11
				dst.Pix[di+c] = byte(v + 0.5)
			}
			dst.Pix[di+3] = 255
			di += 4
		}
	}
	return dst
}
