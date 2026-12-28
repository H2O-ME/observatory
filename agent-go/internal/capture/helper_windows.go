// GDI 采屏 helper（在交互式用户会话里以 --capture-once 运行）。
//
// 为什么必须由用户会话里的独立进程采：Go 服务以 SYSTEM 运行在 Session 0，
// Windows 会话隔离让它看不到用户桌面（BitBlt 只会得到黑屏）。服务进程用
// WTSQueryUserToken + CreateProcessAsUser 把本 exe 的 --capture-once 拉进
// 桌面会话，stdout 输出一帧 JPEG；服务只做策略/上传。
package capture

import (
	"fmt"
	"io"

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
	// captureBlt = CAPTUREBLT (0x40000000)：分层窗口（锁屏 UI、LogonUI 提示等）必需。
	captureBlt        = 0x40000000
	srcCopyCaptureBlt = srcCopy | captureBlt
	colorOnColor      = 3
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

// RunOnce 在会话内抓一帧 JPEG 写到 out：Default 桌面优先 DXGI（失败回退 GDI），
// 锁屏/登录界面等 Winlogon 安全桌面切到该输入桌面后用 GDI+CAPTUREBLT 采集。
// 元数据通过 metaWriter 以 OnceMetaPrefix 行输出（通常为 stderr）。
func RunOnce(quality, maxWidth int, backend string, lockscreenEnabled bool, out, metaWriter io.Writer) error {
	EnableDPIAwareness()
	u := NewUnifiedCapturer(backend, lockscreenEnabled)
	defer u.Close()

	data, meta, err := u.CaptureJPEG(quality, maxWidth, 1000)
	if metaWriter != nil && (meta.Desktop != "" || err == nil) {
		fmt.Fprintln(metaWriter, FormatMetaLine(OnceMetaPrefix, meta))
	}
	if err != nil {
		return err
	}
	if _, err := out.Write(data); err != nil {
		return fmt.Errorf("写出 JPEG 失败: %w", err)
	}
	return nil
}

func getSystemMetrics(index int) int32 {
	r, _, _ := procGetSystemMetrics.Call(uintptr(index))
	return int32(r)
}
