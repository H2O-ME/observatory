//go:build windows

package capture

import (
	"errors"
	"fmt"
	"image"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// DXGI Desktop Duplication 纯 Go COM 封装（不使用 cgo、不加载外部第三方 DLL）。
//
// vtable 索引严格按 Windows SDK dxgi.h / d3d11.h 接口继承顺序（单测锁定）：
//   IUnknown:            0 QueryInterface, 1 AddRef, 2 Release
//   IDXGIObject:         3 SetPrivateData, 4 SetPrivateDataInterface, 5 GetPrivateData, 6 GetParent
//   IDXGIDevice:         7 GetAdapter ...
//   IDXGIAdapter:        7 EnumOutputs ...
//   IDXGIOutput:         7..18 ...
//   IDXGIOutput1:        19 GetDisplayModeList1, 20 FindClosestMatchingMode1,
//                        21 GetDisplaySurfaceData1, 22 DuplicateOutput
//   IDXGIOutputDuplication:
//                        7 GetDesc, 8 AcquireNextFrame, 9 GetFrameDirtyRects,
//                        10 GetFrameMoveRects, 11 GetFramePointerShape,
//                        12 MapDesktopSurface, 13 UnMapDesktopSurface, 14 ReleaseFrame
//   ID3D11DeviceChild:   3 GetDevice, 4 GetPrivateData, 5 SetPrivateData, 6 SetPrivateDataInterface
//   ID3D11Resource:      7 GetType, 8 SetEvictionPriority, 9 GetEvictionPriority
//   ID3D11Texture2D:     10 GetDesc
//   ID3D11Device:        3 CreateBuffer, 4 CreateTexture1D, 5 CreateTexture2D ...
//                        40 GetImmediateContext ...
//   ID3D11DeviceContext: 3..6 DeviceChild, 7..13 其它,
//                        14 Map, 15 Unmap ... 46 CopySubresourceRegion, 47 CopyResource ...

const (
	vtblQueryInterface = 0
	vtblRelease        = 2

	vtblIDXGIDeviceGetAdapter    = 7
	vtblIDXGIAdapterEnumOutputs  = 7
	vtblIDXGIOutputGetDesc       = 7
	vtblIDXGIOutput1DuplicateOut = 22

	vtblDuplAcquireNextFrame = 8
	vtblDuplReleaseFrame     = 14

	vtblTex2DGetDesc      = 10
	vtblDeviceCreateTex2D = 5
	vtblDeviceGetContext  = 40

	vtblCtxMap     = 14
	vtblCtxUnmap   = 15
	vtblCtxCopyRes = 47

	d3dDriverTypeHardware = 1
	d3dDriverTypeWARP     = 5
	d3d11CreateDeviceBGRA = 0x20
	d3d11SDKVersion       = 7

	d3d11UsageStaging  = 3
	d3d11CPUAccessRead = 0x20000
	d3d11MapRead       = 1

	dxgiFormatB8G8R8A8UNorm     uint32 = 87
	dxgiFormatB8G8R8A8UNormSRGB uint32 = 91

	dxgiModeRotationIdentity uint32 = 1

	maxDuplOutputs  = 8
	maxComVTableLen = 64
)

var (
	d3d11DLL              = windows.NewLazySystemDLL("d3d11.dll")
	procD3D11CreateDevice = d3d11DLL.NewProc("D3D11CreateDevice")
)

var (
	iidIDXGIDevice = windows.GUID{
		Data1: 0x54ec77fa, Data2: 0x1377, Data3: 0x44e6,
		Data4: [8]byte{0x8c, 0x32, 0x88, 0xfd, 0x5f, 0x44, 0xc8, 0x4c},
	}
	iidIDXGIOutput1 = windows.GUID{
		Data1: 0x00cddea8, Data2: 0x939b, Data3: 0x4b83,
		Data4: [8]byte{0xa3, 0x40, 0xa6, 0x85, 0x22, 0x66, 0x66, 0xcc},
	}
	iidID3D11Texture2D = windows.GUID{
		Data1: 0x6f15aaf2, Data2: 0xd208, Data3: 0x4e89,
		Data4: [8]byte{0x9a, 0xb4, 0x48, 0x95, 0x35, 0xd3, 0x4f, 0x9c},
	}
)

type dxgiRect struct {
	Left, Top, Right, Bottom int32
}

type dxgiOutputDesc struct {
	DeviceName         [32]uint16
	DesktopCoordinates dxgiRect
	AttachedToDesktop  int32
	Rotation           uint32
	Monitor            windows.Handle
}

type dxgiPointerPos struct {
	X, Y    int32
	Visible int32
}

type dxgiFrameInfo struct {
	LastPresentTime           int64
	LastMouseUpdateTime       int64
	AccumulatedFrames         uint32
	RectsCoalesced            int32
	ProtectedContentMaskedOut int32
	PointerPosition           dxgiPointerPos
	TotalMetadataBufferSize   uint32
	PointerShapeBufferSize    uint32
}

type d3d11Texture2DDesc struct {
	Width       uint32
	Height      uint32
	MipLevels   uint32
	ArraySize   uint32
	Format      uint32
	SampleCount uint32
	SampleQual  uint32
	Usage       uint32
	BindFlags   uint32
	CPUAccess   uint32
	MiscFlags   uint32
}

type d3d11MappedSubresource struct {
	Data       unsafe.Pointer
	RowPitch   uint32
	DepthPitch uint32
}

func comMethodAddr(obj unsafe.Pointer, index uint64) uintptr {
	if obj == nil {
		return 0
	}
	vtblPtr := *(*unsafe.Pointer)(obj)
	entries := unsafe.Slice((*uintptr)(vtblPtr), maxComVTableLen)
	return entries[index]
}

func comRelease(obj unsafe.Pointer) {
	if obj == nil {
		return
	}
	fn := comMethodAddr(obj, vtblRelease)
	_, _, _ = syscall.SyscallN(fn, uintptr(obj))
}

func failedHRESULT(hr uintptr) bool { return int32(uint32(hr)) < 0 }

func comQueryInterface(obj unsafe.Pointer, iid *windows.GUID, out *unsafe.Pointer) error {
	*out = nil
	if obj == nil {
		return errors.New("QueryInterface 收到空 COM 对象")
	}
	fn := comMethodAddr(obj, vtblQueryInterface)
	hr, _, _ := syscall.SyscallN(fn, uintptr(obj), uintptr(unsafe.Pointer(iid)), uintptr(unsafe.Pointer(out)))
	if failedHRESULT(hr) || *out == nil {
		comRelease(*out)
		*out = nil
		return &DXGIError{Op: "QueryInterface(" + iid.String() + ")", Code: uint32(hr)}
	}
	return nil
}

type duplOutput struct {
	dupl          unsafe.Pointer // IDXGIOutputDuplication*
	left, top     int
	width, height int
	staging       unsafe.Pointer // ID3D11Texture2D*
	stagW         int
	stagH         int
	stagFormat    uint32
	lastImg       *image.RGBA
}

// DXGICapturer 基于 DXGI Desktop Duplication 的桌面采集器（仅在 Default 桌面可用）。
type DXGICapturer struct {
	device  unsafe.Pointer // ID3D11Device*
	context unsafe.Pointer // ID3D11DeviceContext*
	outputs []*duplOutput
	minX    int
	minY    int
	width   int
	height  int
	closed  bool
}

// NewDXGICapturer 初始化 D3D11 设备并对当前活动的显示输出建立复制会话。
func NewDXGICapturer() (*DXGICapturer, error) {
	EnableDPIAwareness()
	c := &DXGICapturer{}
	if err := c.init(); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

func (c *DXGICapturer) init() error {
	device, ctx, err := createD3D11Device()
	if err != nil {
		return err
	}
	c.device, c.context = device, ctx

	var dxgiDev unsafe.Pointer
	if err := comQueryInterface(device, &iidIDXGIDevice, &dxgiDev); err != nil {
		return err
	}
	var adapter unsafe.Pointer
	fnGetAdapter := comMethodAddr(dxgiDev, vtblIDXGIDeviceGetAdapter)
	hr, _, _ := syscall.SyscallN(fnGetAdapter, uintptr(dxgiDev), uintptr(unsafe.Pointer(&adapter)))
	comRelease(dxgiDev)
	if failedHRESULT(hr) || adapter == nil {
		return &DXGIError{Op: "IDXGIDevice::GetAdapter", Code: uint32(hr)}
	}
	defer comRelease(adapter)

	type rawOutput struct {
		left, top, width, height int
		attached                 bool
		dupl                     unsafe.Pointer
	}
	raws := make([]rawOutput, 0, 4)
	var firstErr error
	fnEnumOutputs := comMethodAddr(adapter, vtblIDXGIAdapterEnumOutputs)
	for i := uint64(0); i < maxDuplOutputs; i++ {
		var out unsafe.Pointer
		hr, _, _ = syscall.SyscallN(fnEnumOutputs, uintptr(adapter), uintptr(i), uintptr(unsafe.Pointer(&out)))
		if failedHRESULT(hr) || out == nil {
			break
		}
		var desc dxgiOutputDesc
		fnGetDesc := comMethodAddr(out, vtblIDXGIOutputGetDesc)
		hrDesc, _, _ := syscall.SyscallN(fnGetDesc, uintptr(out), uintptr(unsafe.Pointer(&desc)))
		if failedHRESULT(hrDesc) {
			comRelease(out)
			continue
		}
		var out1 unsafe.Pointer
		qerr := comQueryInterface(out, &iidIDXGIOutput1, &out1)
		comRelease(out)
		if qerr != nil || out1 == nil {
			if firstErr == nil && qerr != nil {
				firstErr = qerr
			}
			continue
		}
		w := int(desc.DesktopCoordinates.Right - desc.DesktopCoordinates.Left)
		h := int(desc.DesktopCoordinates.Bottom - desc.DesktopCoordinates.Top)
		if w <= 0 || h <= 0 {
			comRelease(out1)
			continue
		}
		// 非水平方向显示器（竖屏旋转）交由 GDI 回退负责，避免出图方向错误。
		if desc.Rotation != 0 && desc.Rotation != dxgiModeRotationIdentity {
			comRelease(out1)
			continue
		}
		var dupl unsafe.Pointer
		fnDup := comMethodAddr(out1, vtblIDXGIOutput1DuplicateOut)
		hrDup, _, _ := syscall.SyscallN(fnDup, uintptr(out1), uintptr(c.device), uintptr(unsafe.Pointer(&dupl)))
		comRelease(out1)
		if failedHRESULT(hrDup) || dupl == nil {
			if firstErr == nil {
				firstErr = &DXGIError{Op: "IDXGIOutput1::DuplicateOutput", Code: uint32(hrDup)}
			}
			continue
		}
		raws = append(raws, rawOutput{
			left:     int(desc.DesktopCoordinates.Left),
			top:      int(desc.DesktopCoordinates.Top),
			width:    w,
			height:   h,
			attached: desc.AttachedToDesktop != 0,
			dupl:     dupl,
		})
	}

	// 优先使用 AttachedToDesktop 的输出；若一个都没标（极少数驱动），全用。
	hasAttached := false
	for _, r := range raws {
		if r.attached {
			hasAttached = true
			break
		}
	}
	minX, minY, maxX, maxY := 0, 0, 0, 0
	boundsInit := false
	for _, r := range raws {
		if hasAttached && !r.attached {
			comRelease(r.dupl)
			continue
		}
		if !boundsInit {
			minX, minY, maxX, maxY = r.left, r.top, r.left+r.width, r.top+r.height
			boundsInit = true
		} else {
			if r.left < minX {
				minX = r.left
			}
			if r.top < minY {
				minY = r.top
			}
			if r.left+r.width > maxX {
				maxX = r.left + r.width
			}
			if r.top+r.height > maxY {
				maxY = r.top + r.height
			}
		}
		c.outputs = append(c.outputs, &duplOutput{
			dupl:   r.dupl,
			left:   r.left,
			top:    r.top,
			width:  r.width,
			height: r.height,
		})
	}
	if len(c.outputs) == 0 || maxX <= minX || maxY <= minY {
		if firstErr != nil {
			return firstErr
		}
		return &DXGIError{Op: "EnumOutputs/无活动显示输出", Code: hresultNotFound}
	}
	c.minX, c.minY = minX, minY
	c.width, c.height = maxX-minX, maxY-minY
	return nil
}

func createD3D11Device() (device unsafe.Pointer, ctx unsafe.Pointer, err error) {
	for _, driverType := range []uintptr{d3dDriverTypeHardware, d3dDriverTypeWARP} {
		var dev unsafe.Pointer
		hr, _, _ := procD3D11CreateDevice.Call(
			0,
			driverType,
			0,
			d3d11CreateDeviceBGRA,
			0,
			0,
			d3d11SDKVersion,
			uintptr(unsafe.Pointer(&dev)),
			0,
			0,
		)
		if failedHRESULT(hr) || dev == nil {
			err = &DXGIError{Op: "D3D11CreateDevice", Code: uint32(hr)}
			continue
		}
		var context unsafe.Pointer
		fnGetCtx := comMethodAddr(dev, vtblDeviceGetContext)
		syscall.SyscallN(fnGetCtx, uintptr(dev), uintptr(unsafe.Pointer(&context)))
		if context == nil {
			comRelease(dev)
			err = errors.New("ID3D11Device::GetImmediateContext 返回空指针")
			continue
		}
		return dev, context, nil
	}
	if err == nil {
		err = errors.New("D3D11CreateDevice 失败")
	}
	return nil, nil, err
}

// Name 返回后端标识。
func (c *DXGICapturer) Name() string { return BackendDXGI }

// CaptureImage 抓取一帧桌面图像（不含缩放）。
// timeoutMS 为 AcquireNextFrame 的超时；画面静止时返回 ErrNoNewFrame。
func (c *DXGICapturer) CaptureImage(timeoutMS int) (*image.RGBA, error) {
	if c.closed || c.device == nil {
		return nil, errors.New("DXGI 采集器已关闭")
	}
	if timeoutMS < 0 {
		timeoutMS = 0
	}
	type frameResult struct {
		out     *duplOutput
		img     *image.RGBA
		updated bool
	}
	results := make([]frameResult, 0, len(c.outputs))
	anyUpdated := false
	for _, out := range c.outputs {
		img, updated, err := c.captureOne(out, timeoutMS)
		if err != nil {
			return nil, err
		}
		if updated {
			anyUpdated = true
		}
		results = append(results, frameResult{out: out, img: img, updated: updated})
	}
	if !anyUpdated {
		return nil, ErrNoNewFrame
	}
	canvas := image.NewRGBA(image.Rect(0, 0, c.width, c.height))
	for _, res := range results {
		out := res.out
		img := res.img
		if img != nil {
			out.lastImg = img
		} else {
			img = out.lastImg
		}
		if img == nil {
			continue
		}
		blitInto(canvas, out.left-c.minX, out.top-c.minY, img)
	}
	return canvas, nil
}

func blitInto(dst *image.RGBA, x0, y0 int, src *image.RGBA) {
	sw, sh := src.Bounds().Dx(), src.Bounds().Dy()
	dw, dh := dst.Bounds().Dx(), dst.Bounds().Dy()
	for y := 0; y < sh; y++ {
		dy := y0 + y
		if dy < 0 || dy >= dh {
			continue
		}
		sxStart, sxEnd := 0, sw
		dxStart := x0
		if dxStart < 0 {
			sxStart -= dxStart
			dxStart = 0
		}
		over := dxStart + (sxEnd - sxStart) - dw
		if over > 0 {
			sxEnd -= over
		}
		if sxEnd <= sxStart {
			continue
		}
		si := src.PixOffset(src.Bounds().Min.X+sxStart, src.Bounds().Min.Y+y)
		di := dst.PixOffset(dxStart, dy)
		n := (sxEnd - sxStart) * 4
		copy(dst.Pix[di:di+n], src.Pix[si:si+n])
	}
}

// captureOne 抓取单个输出；updated=false 表示超时内桌面位图无更新（纯静止或仅鼠标移动）。
// 注意 DXGI Desktop Duplication 的两个铁律（真机实测验证）：
//  1. 每次成功的 AcquireNextFrame 必须在下一次 AcquireNextFrame 前配对 ReleaseFrame（每轮迭代内显式释放，不用循环内 defer）；
//  2. 仅鼠标光标变化时返回的帧 AccumulatedFrames==0 且资源不含桌面位图（直接 CopyResource 会拷出全零），
//     只有 AccumulatedFrames>0 的帧才能拷贝桌面位图。Desktop Duplication 无需 AcquireSync（调用会报 INVALID_CALL）。
func (c *DXGICapturer) captureOne(out *duplOutput, timeoutMS int) (*image.RGBA, bool, error) {
	if timeoutMS < 0 {
		timeoutMS = 0
	}
	deadline := time.Now().Add(time.Duration(timeoutMS) * time.Millisecond)
	fnAcquire := comMethodAddr(out.dupl, vtblDuplAcquireNextFrame)
	fnRelease := comMethodAddr(out.dupl, vtblDuplReleaseFrame)
	for {
		waitMS := int(time.Until(deadline).Milliseconds())
		if timeoutMS == 0 {
			waitMS = 0
		} else if waitMS < 1 {
			waitMS = 1
		}
		var info dxgiFrameInfo
		var resource unsafe.Pointer
		hr, _, _ := syscall.SyscallN(
			fnAcquire, uintptr(out.dupl), uintptr(uint32(waitMS)),
			uintptr(unsafe.Pointer(&info)), uintptr(unsafe.Pointer(&resource)),
		)
		hrCode := uint32(hr)
		if failedHRESULT(hr) {
			if hrCode == hresultWaitTimeout {
				return nil, false, nil
			}
			return nil, false, &DXGIError{Op: "AcquireNextFrame", Code: hrCode}
		}
		if resource == nil {
			syscall.SyscallN(fnRelease, uintptr(out.dupl))
			return nil, false, &DXGIError{Op: "AcquireNextFrame(空资源)", Code: hresultInvalidCall}
		}

		if info.AccumulatedFrames == 0 {
			// 仅光标帧：立刻释放，不触碰其无桌面内容的资源。
			syscall.SyscallN(fnRelease, uintptr(out.dupl))
			comRelease(resource)
			if out.lastImg != nil {
				// 已有完整桌面缓存：位图未变（返回 updated=false，缓存图可用于合成静态输出）。
				return out.lastImg, false, nil
			}
			if timeoutMS > 0 && time.Now().Before(deadline) {
				continue
			}
			return nil, false, nil
		}

		img, err := c.copyDesktopTexture(out, resource)
		syscall.SyscallN(fnRelease, uintptr(out.dupl))
		comRelease(resource)
		if err != nil {
			return nil, false, err
		}
		return img, true, nil
	}
}

// CachedImage 返回所有输出均有缓存桌面图时合成出的完整画面（供静止桌面一次性截图秒出，避免误退 GDI）。
func (c *DXGICapturer) CachedImage() (*image.RGBA, bool) {
	if c == nil || c.closed || len(c.outputs) == 0 {
		return nil, false
	}
	for _, out := range c.outputs {
		if out.lastImg == nil {
			return nil, false
		}
	}
	canvas := image.NewRGBA(image.Rect(0, 0, c.width, c.height))
	for _, out := range c.outputs {
		blitInto(canvas, out.left-c.minX, out.top-c.minY, out.lastImg)
	}
	return canvas, true
}

// copyDesktopTexture 在 AcquireNextFrame 持有期内把 AccumulatedFrames>0 的桌面纹理拷入 staging 并转 RGBA。
func (c *DXGICapturer) copyDesktopTexture(out *duplOutput, resource unsafe.Pointer) (*image.RGBA, error) {
	var tex unsafe.Pointer
	if qerr := comQueryInterface(resource, &iidID3D11Texture2D, &tex); qerr != nil {
		return nil, qerr
	}
	defer comRelease(tex)

	var tdesc d3d11Texture2DDesc
	fnGetTexDesc := comMethodAddr(tex, vtblTex2DGetDesc)
	syscall.SyscallN(fnGetTexDesc, uintptr(tex), uintptr(unsafe.Pointer(&tdesc)))
	if tdesc.Width == 0 || tdesc.Height == 0 || tdesc.Width > 32768 || tdesc.Height > 32768 {
		return nil, fmt.Errorf("DXGI 纹理尺寸异常（%dx%d）", tdesc.Width, tdesc.Height)
	}
	if tdesc.Format != dxgiFormatB8G8R8A8UNorm && tdesc.Format != dxgiFormatB8G8R8A8UNormSRGB {
		return nil, fmt.Errorf("DXGI 非预期像素格式 %d", tdesc.Format)
	}
	w, h := int(tdesc.Width), int(tdesc.Height)
	if out.width > 0 && out.height > 0 && (out.width != w || out.height != h) {
		// 模式/分辨率已变化：交由上层重建。
		return nil, &DXGIError{Op: "桌面分辨率变化", Code: hresultAccessLost}
	}
	if out.staging == nil || out.stagW != w || out.stagH != h || out.stagFormat != tdesc.Format {
		if out.staging != nil {
			comRelease(out.staging)
			out.staging = nil
		}
		sdesc := d3d11Texture2DDesc{
			Width:       uint32(w),
			Height:      uint32(h),
			MipLevels:   1,
			ArraySize:   1,
			Format:      tdesc.Format,
			SampleCount: 1,
			SampleQual:  0,
			Usage:       d3d11UsageStaging,
			BindFlags:   0,
			CPUAccess:   d3d11CPUAccessRead,
			MiscFlags:   0,
		}
		var staging unsafe.Pointer
		fnCreateTex := comMethodAddr(c.device, vtblDeviceCreateTex2D)
		hrCreate, _, _ := syscall.SyscallN(
			fnCreateTex, uintptr(c.device),
			uintptr(unsafe.Pointer(&sdesc)), 0, uintptr(unsafe.Pointer(&staging)),
		)
		if failedHRESULT(hrCreate) || staging == nil {
			return nil, &DXGIError{Op: "CreateTexture2D(Staging)", Code: uint32(hrCreate)}
		}
		out.staging = staging
		out.stagW, out.stagH, out.stagFormat = w, h, tdesc.Format
	}

	fnCopy := comMethodAddr(c.context, vtblCtxCopyRes)
	syscall.SyscallN(fnCopy, uintptr(c.context), uintptr(out.staging), uintptr(tex))

	var mapped d3d11MappedSubresource
	fnMap := comMethodAddr(c.context, vtblCtxMap)
	hrMap, _, _ := syscall.SyscallN(
		fnMap, uintptr(c.context), uintptr(out.staging), 0, d3d11MapRead, 0, uintptr(unsafe.Pointer(&mapped)),
	)
	if failedHRESULT(hrMap) || mapped.Data == nil {
		return nil, &DXGIError{Op: "Map(Staging)", Code: uint32(hrMap)}
	}
	defer func() {
		fnUnmap := comMethodAddr(c.context, vtblCtxUnmap)
		syscall.SyscallN(fnUnmap, uintptr(c.context), uintptr(out.staging), 0)
	}()

	rgba := image.NewRGBA(image.Rect(0, 0, w, h))
	rowBytes := w * 4
	pitch := int(mapped.RowPitch)
	if pitch < rowBytes {
		return nil, fmt.Errorf("DXGI RowPitch %d 小于行宽 %d", pitch, rowBytes)
	}
	for y := 0; y < h; y++ {
		srcRow := unsafe.Slice((*byte)(unsafe.Add(mapped.Data, y*pitch)), rowBytes)
		di := y * rowBytes
		// BGRA → RGBA，alpha 强制 255。
		for x := 0; x < rowBytes; x += 4 {
			rgba.Pix[di+x] = srcRow[x+2]
			rgba.Pix[di+x+1] = srcRow[x+1]
			rgba.Pix[di+x+2] = srcRow[x]
			rgba.Pix[di+x+3] = 255
		}
	}
	return rgba, nil
}

// Close 释放所有 COM 资源（幂等）。
func (c *DXGICapturer) Close() {
	if c == nil || c.closed {
		return
	}
	c.closed = true
	for _, out := range c.outputs {
		if out.staging != nil {
			comRelease(out.staging)
			out.staging = nil
		}
		if out.dupl != nil {
			comRelease(out.dupl)
			out.dupl = nil
		}
		out.lastImg = nil
	}
	c.outputs = nil
	comRelease(c.context)
	comRelease(c.device)
	c.context = nil
	c.device = nil
}
