// GDI 采屏 helper（在交互式用户会话里以 --capture-once 运行）。
//
// 为什么必须由用户会话里的独立进程采：Go 服务以 SYSTEM 运行在 Session 0，
// Windows 会话隔离让它看不到用户桌面（BitBlt 只会得到黑屏）。服务进程用
// WTSQueryUserToken + CreateProcessAsUser 把本 exe 的 --capture-once 拉进
// 桌面会话，stdout 输出一帧 JPEG；服务只做策略/上传。
package capture

import (
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"math"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	smXVirtualScreen  = 76
	smYVirtualScreen  = 77
	smCxVirtualScreen = 78
	smCyVirtualScreen = 79
	smCxScreen        = 0
	smCyScreen        = 1

	biRGB        = 0
	dibRGBColors = 0
	srcCopy      = 0x00CC0020
	colorOnColor = 3
)

var (
	captureUser32 = windows.NewLazySystemDLL("user32.dll")
	captureGDI32  = windows.NewLazySystemDLL("gdi32.dll")

	procSetProcessDpiAwarenessContext = captureUser32.NewProc("SetProcessDpiAwarenessContext")
	procSetProcessDPIAware            = captureUser32.NewProc("SetProcessDPIAware")
	procGetDC                         = captureUser32.NewProc("GetDC")
	procReleaseDC                     = captureUser32.NewProc("ReleaseDC")
	procGetSystemMetrics              = captureUser32.NewProc("GetSystemMetrics")

	procCreateCompatibleDC = captureGDI32.NewProc("CreateCompatibleDC")
	procDeleteDC           = captureGDI32.NewProc("DeleteDC")
	procCreateDIBSection   = captureGDI32.NewProc("CreateDIBSection")
	procSelectObject       = captureGDI32.NewProc("SelectObject")
	procDeleteObject       = captureGDI32.NewProc("DeleteObject")
	procBitBlt             = captureGDI32.NewProc("BitBlt")
	procStretchBlt         = captureGDI32.NewProc("StretchBlt")
	procSetStretchBltMode  = captureGDI32.NewProc("SetStretchBltMode")
)

type bitmapInfoHeader struct {
	Size          uint32
	Width         int32
	Height        int32
	Planes        uint16
	BitCount      uint16
	Compression   uint32
	SizeImage     uint32
	XPelsPerMeter int32
	YPelsPerMeter int32
	ClrUsed       uint32
	ClrImportant  uint32
}

type bitmapInfo struct {
	Header bitmapInfoHeader
	Colors uint32
}

// RunOnce 抓取主屏/虚拟屏并 JPEG 写到 out。在交互式用户会话内执行。
func RunOnce(quality, maxWidth int, out io.Writer) error {
	// 进程级 DPI 感知：不设置时高分屏只能采到 1x 缩放后的模糊桌面。
	// -4 = DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2；旧系统退回 SetProcessDPIAware。
	if r, _, _ := procSetProcessDpiAwarenessContext.Call(^uintptr(3)); r == 0 {
		_, _, _ = procSetProcessDPIAware.Call()
	}

	srcW := int(getSystemMetrics(smCxVirtualScreen))
	srcH := int(getSystemMetrics(smCyVirtualScreen))
	srcX := int32(getSystemMetrics(smXVirtualScreen))
	srcY := int32(getSystemMetrics(smYVirtualScreen))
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

	srcDC, _, _ := procGetDC.Call(0)
	if srcDC == 0 {
		return fmt.Errorf("GetDC 失败")
	}
	defer procReleaseDC.Call(0, srcDC)

	memDC, _, _ := procCreateCompatibleDC.Call(srcDC)
	if memDC == 0 {
		return fmt.Errorf("CreateCompatibleDC 失败")
	}
	defer procDeleteDC.Call(memDC)

	info := bitmapInfo{Header: bitmapInfoHeader{
		Size:        uint32(unsafe.Sizeof(bitmapInfoHeader{})),
		Width:       int32(dstW),
		Height:      -int32(dstH), // 负高度 = top-down DIB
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
		return fmt.Errorf("CreateDIBSection 失败")
	}
	defer procDeleteObject.Call(hbmp)

	old, _, _ := procSelectObject.Call(memDC, hbmp)
	if old != 0 {
		defer procSelectObject.Call(memDC, old)
	}

	var ok uintptr
	if dstW != srcW || dstH != srcH {
		procSetStretchBltMode.Call(memDC, colorOnColor)
		ok, _, _ = procStretchBlt.Call(
			memDC, 0, 0, uintptr(dstW), uintptr(dstH),
			srcDC,
			uintptr(uint32(srcX)), uintptr(uint32(srcY)),
			uintptr(srcW), uintptr(srcH),
			srcCopy,
		)
	} else {
		ok, _, _ = procBitBlt.Call(
			memDC, 0, 0, uintptr(dstW), uintptr(dstH),
			srcDC,
			uintptr(uint32(srcX)), uintptr(uint32(srcY)),
			srcCopy,
		)
	}
	if ok == 0 {
		return fmt.Errorf("BitBlt/StretchBlt 失败（桌面可能处于锁屏或安全桌面）")
	}

	if dstW > 16384 || dstH > 16384 || dstW*dstH > 64*1024*1024 {
		return fmt.Errorf("桌面尺寸异常（%dx%d）", dstW, dstH)
	}
	raw := unsafe.Slice((*byte)(bits), dstW*dstH*4)
	img := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	for i := 0; i < dstW*dstH; i++ {
		off := i * 4
		// DIB 是 BGRA；image/jpeg 通过 RGBA() 取像素，alpha=0 会被当成
		// 预乘透明变成全黑，因此必须显式写 255。
		img.Pix[off+0] = raw[off+2]
		img.Pix[off+1] = raw[off+1]
		img.Pix[off+2] = raw[off+0]
		img.Pix[off+3] = 255
	}
	quality = clampInt(quality, MinJPEGQuality, MaxJPEGQuality)
	if err := jpeg.Encode(out, img, &jpeg.Options{Quality: quality}); err != nil {
		return fmt.Errorf("JPEG 编码失败: %w", err)
	}
	return nil
}

func getSystemMetrics(index int) int32 {
	r, _, _ := procGetSystemMetrics.Call(uintptr(index))
	return int32(r)
}
