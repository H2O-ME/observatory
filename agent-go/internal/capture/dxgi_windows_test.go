//go:build windows

package capture

import (
	"errors"
	"image"
	"os"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestDXGIStructLayoutAndGUIDs(t *testing.T) {
	// 锁定 C ABI 布局，防止后续改字段时悄悄改变偏移（曾导致多调一个字段引发错位疑虑）。
	if got := unsafe.Sizeof(dxgiRect{}); got != 16 {
		t.Fatalf("dxgiRect size = %d, want 16", got)
	}
	var od dxgiOutputDesc
	if unsafe.Sizeof(od) != 96 || unsafe.Offsetof(od.DesktopCoordinates) != 64 ||
		unsafe.Offsetof(od.AttachedToDesktop) != 80 || unsafe.Offsetof(od.Rotation) != 84 ||
		unsafe.Offsetof(od.Monitor) != 88 {
		t.Fatalf("dxgiOutputDesc 布局不符 C ABI")
	}
	var fi dxgiFrameInfo
	// 注意 unsafe.Offsetof(fi.PointerPosition.Visible) 的基准是内层 PointerPosition（值为 8），
	// 因此外层偏移显式相加断言，避免误读。
	if unsafe.Sizeof(fi) != 48 || unsafe.Offsetof(fi.AccumulatedFrames) != 16 ||
		unsafe.Offsetof(fi.PointerPosition) != 28 ||
		unsafe.Offsetof(fi.PointerPosition)+unsafe.Offsetof(fi.PointerPosition.Visible) != 36 ||
		unsafe.Offsetof(fi.TotalMetadataBufferSize) != 40 || unsafe.Offsetof(fi.PointerShapeBufferSize) != 44 {
		t.Fatalf("dxgiFrameInfo 布局不符 C ABI (sizeof=%d)", unsafe.Sizeof(fi))
	}
	var td d3d11Texture2DDesc
	if unsafe.Sizeof(td) != 44 || unsafe.Offsetof(td.SampleCount) != 20 || unsafe.Offsetof(td.Usage) != 28 {
		t.Fatalf("d3d11Texture2DDesc 布局不符 C ABI")
	}
	var mp d3d11MappedSubresource
	if unsafe.Sizeof(mp) != 16 || unsafe.Offsetof(mp.RowPitch) != 8 {
		t.Fatalf("d3d11MappedSubresource 布局不符 x64 ABI")
	}

	// GUID 精确字符串（windows.GUID.String() 返回大写带大括号，归一化后与 SDK IDL 原文核对）。
	normGUID := func(g windows.GUID) string {
		return strings.ToLower(strings.Trim(g.String(), "{}"))
	}
	if got := normGUID(iidIDXGIDevice); got != "54ec77fa-1377-44e6-8c32-88fd5f44c84c" {
		t.Fatalf("IID_IDXGIDevice 错误: %s", got)
	}
	if got := normGUID(iidIDXGIOutput1); got != "00cddea8-939b-4b83-a340-a685226666cc" {
		t.Fatalf("IID_IDXGIOutput1 错误: %s", got)
	}
	if got := normGUID(iidID3D11Texture2D); got != "6f15aaf2-d208-4e89-9ab4-489535d34f9c" {
		t.Fatalf("IID_ID3D11Texture2D 错误: %s", got)
	}

	// vtable 槽位（官方 C 头 XxxVtbl 结构体逐项数过）。
	if vtblIDXGIOutput1DuplicateOut != 22 || vtblDuplAcquireNextFrame != 8 || vtblDuplReleaseFrame != 14 ||
		vtblTex2DGetDesc != 10 || vtblDeviceCreateTex2D != 5 || vtblDeviceGetContext != 40 ||
		vtblCtxMap != 14 || vtblCtxUnmap != 15 || vtblCtxCopyRes != 47 {
		t.Fatal("COM vtable 常量被改动")
	}
}

func TestBlitIntoOffsetsAndClipping(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 4, 4))
	for i := 0; i < len(src.Pix); i += 4 {
		src.Pix[i] = 200
		src.Pix[i+3] = 255
	}
	dst := image.NewRGBA(image.Rect(0, 0, 6, 6))
	// 放在右下边界并部分越界：(4,4) 应只覆盖 (4..6, 4..6) 的 2x2 区域，不 panic。
	blitInto(dst, 4, 4, src)
	for y := 0; y < 6; y++ {
		for x := 0; x < 6; x++ {
			v := dst.Pix[dst.PixOffset(x, y)]
			want := byte(0)
			if x >= 4 && y >= 4 {
				want = 200
			}
			if v != want {
				t.Fatalf("像素 (%d,%d) = %d, want %d", x, y, v, want)
			}
		}
	}
}

// TestDXGICapturerLive 需交互式桌面；默认仅在本机显式 OBS_DXGI_LIVE_TEST=1 时跑，
// 避免 CI windows-latest（Session 0 非交互）在禁止/无桌面环境下失败。
func TestDXGICapturerLive(t *testing.T) {
	if os.Getenv("OBS_DXGI_LIVE_TEST") != "1" {
		t.Skip("设置 OBS_DXGI_LIVE_TEST=1 在交互式会话中运行")
	}
	c, err := NewDXGICapturer()
	if err != nil {
		t.Fatalf("NewDXGICapturer: %v", err)
	}
	defer c.Close()
	var frame *image.RGBA
	for i := 0; i < 8; i++ {
		img, cerr := c.CaptureImage(500)
		if cerr == nil {
			frame = img
			break
		}
		if !errors.Is(cerr, ErrNoNewFrame) {
			t.Fatalf("CaptureImage: %v", cerr)
		}
	}
	if frame == nil {
		t.Fatal("连续 8 次未拿到 AccumulatedFrames>0 的桌面帧")
	}
	nonZero := 0
	for i, b := range frame.Pix {
		if i%4 != 3 && b != 0 { // 跳过 alpha 通道（恒为 255）
			nonZero++
		}
	}
	if nonZero == 0 {
		t.Fatal("DXGI 画面全黑（0 非零像素）——疑似拿到了光标帧或权限异常")
	}
	cached, ok := c.CachedImage()
	if !ok || cached == nil || cached.Bounds().Size() != frame.Bounds().Size() {
		t.Fatal("CachedImage 未缓存完整桌面帧或尺寸不一致")
	}
}
