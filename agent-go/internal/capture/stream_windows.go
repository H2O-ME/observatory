// 实时控制用的可复用 GDI 采屏器（一帧一帧地抓取 + JPEG 编码）。
package capture

import (
	"bytes"
	"fmt"
	"image"
	"image/jpeg"
	"math"
	"syscall"
	"unsafe"
)

// EnableDPIAwareness 进程级 DPI 感知：不设置时高分屏只能采到 1x 缩放后的模糊桌面。
func EnableDPIAwareness() {
	if r, _, _ := procSetProcessDpiAwarenessContext.Call(^uintptr(3)); r == 0 {
		_, _, _ = procSetProcessDPIAware.Call()
	}
}

// ScreenCapturer 复用 GDI 设备上下文与 DIB，适合实时控制流逐帧采集。
type ScreenCapturer struct {
	srcDC  uintptr
	memDC  uintptr
	hbmp   uintptr
	oldObj uintptr
	bits   unsafe.Pointer

	srcX, srcY, srcW, srcH int
	dstW, dstH             int
	closed                 bool
}

// NewScreenCapturer 创建采集器；maxWidth<=0 时按原分辨率采集。
func NewScreenCapturer(maxWidth int) (*ScreenCapturer, error) {
	EnableDPIAwareness()
	c := &ScreenCapturer{}
	if err := c.init(maxWidth); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

func (c *ScreenCapturer) init(maxWidth int) error {
	srcW := int(getSystemMetrics(smCxVirtualScreen))
	srcH := int(getSystemMetrics(smCyVirtualScreen))
	srcX := int(getSystemMetrics(smXVirtualScreen))
	srcY := int(getSystemMetrics(smYVirtualScreen))
	if srcW <= 0 || srcH <= 0 {
		srcW = int(getSystemMetrics(smCxScreen))
		srcH = int(getSystemMetrics(smCyScreen))
		srcX, srcY = 0, 0
	}
	if srcW <= 0 || srcH <= 0 {
		return fmt.Errorf("无法获取桌面分辨率（%dx%d）", srcW, srcH)
	}
	dstW, dstH := srcW, srcH
	if maxWidth > 0 && srcW > maxWidth {
		dstW = maxWidth
		dstH = int(math.Round(float64(srcH) * float64(maxWidth) / float64(srcW)))
		if dstH < 1 {
			dstH = 1
		}
	}
	if dstW > 16384 || dstH > 16384 || dstW*dstH > 16*1024*1024 {
		return fmt.Errorf("桌面尺寸异常（%dx%d）", dstW, dstH)
	}
	srcDC, _, _ := procGetDC.Call(0)
	if srcDC == 0 {
		return fmt.Errorf("GetDC 失败")
	}
	memDC, _, _ := procCreateCompatibleDC.Call(srcDC)
	if memDC == 0 {
		procReleaseDC.Call(0, srcDC)
		return fmt.Errorf("CreateCompatibleDC 失败")
	}
	info := bitmapInfo{Header: bitmapInfoHeader{
		Size:        uint32(unsafe.Sizeof(bitmapInfoHeader{})),
		Width:       int32(dstW),
		Height:      -int32(dstH),
		Planes:      1,
		BitCount:    32,
		Compression: biRGB,
	}}
	var bits unsafe.Pointer
	hbmp, _, _ := procCreateDIBSection.Call(
		memDC,
		uintptr(unsafe.Pointer(&info)),
		dibRGBColors,
		uintptr(unsafe.Pointer(&bits)),
		0,
		0,
	)
	if hbmp == 0 || bits == nil {
		procDeleteDC.Call(memDC)
		procReleaseDC.Call(0, srcDC)
		return fmt.Errorf("CreateDIBSection 失败")
	}
	old, _, _ := procSelectObject.Call(memDC, hbmp)
	c.srcDC = srcDC
	c.memDC = memDC
	c.hbmp = hbmp
	c.oldObj = old
	c.bits = bits
	c.srcX, c.srcY, c.srcW, c.srcH = srcX, srcY, srcW, srcH
	c.dstW, c.dstH = dstW, dstH
	return nil
}

// Size 返回当前输出图尺寸。
func (c *ScreenCapturer) Size() (int, int) { return c.dstW, c.dstH }

// EncodeJPEG 把任意图像（含 SubImage 裁剪块）编码成 JPEG。
func EncodeJPEG(img image.Image, quality int) ([]byte, error) {
	quality = clampInt(quality, MinJPEGQuality, MaxJPEGQuality)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
		return nil, fmt.Errorf("JPEG 编码失败: %w", err)
	}
	return buf.Bytes(), nil
}

// CaptureImage 抓一帧到 RGBA（控制流增量比较与 JPEG 编码共用）。
// 调用方若需跨桌面采集，必须保证当前 OS 线程已 SetThreadDesktop 到目标桌面；
// 桌面切换后旧 DC 绑定的是旧桌面，必须 Close 后重建（UnifiedCapturer 已处理）。
func (c *ScreenCapturer) CaptureImage() (*image.RGBA, error) {
	if c.closed || c.memDC == 0 {
		return nil, fmt.Errorf("采屏器已关闭")
	}
	var (
		ok     uintptr
		lastEr error
	)
	if c.dstW != c.srcW || c.dstH != c.srcH {
		procSetStretchBltMode.Call(c.memDC, colorOnColor)
		ok, _, lastEr = procStretchBlt.Call(
			c.memDC, 0, 0, uintptr(c.dstW), uintptr(c.dstH),
			c.srcDC,
			uintptr(uint32(c.srcX)), uintptr(uint32(c.srcY)),
			uintptr(c.srcW), uintptr(c.srcH),
			srcCopyCaptureBlt,
		)
	} else {
		ok, _, lastEr = procBitBlt.Call(
			c.memDC, 0, 0, uintptr(c.dstW), uintptr(c.dstH),
			c.srcDC,
			uintptr(uint32(c.srcX)), uintptr(uint32(c.srcY)),
			srcCopyCaptureBlt,
		)
	}
	if ok == 0 {
		errno := uint32(0)
		if ne, okErr := lastEr.(syscall.Errno); okErr {
			errno = uint32(ne)
		}
		return nil, fmt.Errorf("%w（GetLastError=%d）", ErrBitBlt, errno)
	}
	raw := unsafe.Slice((*byte)(c.bits), c.dstW*c.dstH*4)
	img := image.NewRGBA(image.Rect(0, 0, c.dstW, c.dstH))
	for i := 0; i < c.dstW*c.dstH; i++ {
		off := i * 4
		img.Pix[off+0] = raw[off+2]
		img.Pix[off+1] = raw[off+1]
		img.Pix[off+2] = raw[off+0]
		img.Pix[off+3] = 255
	}
	return img, nil
}

// CaptureJPEG 抓一帧并编码 JPEG。
func (c *ScreenCapturer) CaptureJPEG(quality int) ([]byte, int, int, error) {
	img, err := c.CaptureImage()
	if err != nil {
		return nil, 0, 0, err
	}
	data, err := EncodeJPEG(img, quality)
	if err != nil {
		return nil, 0, 0, err
	}
	return data, c.dstW, c.dstH, nil
}

// Close 释放 GDI 资源（幂等）。
func (c *ScreenCapturer) Close() {
	if c.closed {
		return
	}
	c.closed = true
	if c.memDC != 0 && c.oldObj != 0 {
		procSelectObject.Call(c.memDC, c.oldObj)
		c.oldObj = 0
	}
	if c.hbmp != 0 {
		procDeleteObject.Call(c.hbmp)
		c.hbmp = 0
	}
	if c.memDC != 0 {
		procDeleteDC.Call(c.memDC)
		c.memDC = 0
	}
	if c.srcDC != 0 {
		procReleaseDC.Call(0, c.srcDC)
		c.srcDC = 0
	}
	c.bits = nil
}
