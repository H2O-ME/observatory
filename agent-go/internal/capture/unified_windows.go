//go:build windows

package capture

import (
	"errors"
	"fmt"
	"image"
	"runtime"
	"time"

	"github.com/H2O-ME/observatory/agent-go/internal/session"
)

// UnifiedCapturer 会话内统一采集器：自动跟随输入桌面（Default ↔ Winlogon 等安全桌面），
// Default 桌面优先 DXGI（可配置 gdi 固定）、失败自动回退 GDI 并冷却重试；
// Winlogon 安全桌面使用附加到该桌面后的 GDI+CAPTUREBLT。
//
// 生命周期：在单个 helper 进程（--capture-once 或 --control-helper）内创建并复用。
type UnifiedCapturer struct {
	backendPref       string
	lockscreenEnabled bool

	tracker session.DesktopTracker
	dxgi    *DXGICapturer
	gdi     *ScreenCapturer

	gdiSrcW, gdiSrcH int
	gdiDstW, gdiDstH int
	gdiDesktop       string

	dxgiCooldownUntil time.Time

	sessionIDCached bool
	sessionID       uint32
	username        string

	lastBackend string
	lastDesktop string
	lastMeta    CaptureMeta
}

// NewUnifiedCapturer 创建统一采集器（backend 为 auto/dxgi/gdi）。
func NewUnifiedCapturer(backend string, lockscreenEnabled bool) *UnifiedCapturer {
	return &UnifiedCapturer{
		backendPref:       NormalizeBackend(backend),
		lockscreenEnabled: lockscreenEnabled,
	}
}

// LastMeta 最近一次采集的元数据。
func (u *UnifiedCapturer) LastMeta() CaptureMeta { return u.lastMeta }

// CaptureJPEG 抓一帧并编码为 JPEG（用于周期采集与命令截图；静止无新帧时 GDI 兜底保证出图）。
func (u *UnifiedCapturer) CaptureJPEG(quality, maxWidth, dxgiTimeoutMS int) ([]byte, CaptureMeta, error) {
	img, meta, _, err := u.grab(maxWidth, dxgiTimeoutMS, true)
	if err != nil {
		return nil, meta, err
	}
	data, err := EncodeJPEG(img, quality)
	if err != nil {
		return nil, meta, err
	}
	return data, meta, nil
}

// CaptureRGBA 抓一帧 RGBA（用于实时控制差分编码）；changed 为 true 表示桌面或采集
// 后端发生了切换，调用方应强制发送整帧。
// skipOnIdle=true 时桌面静止无新帧返回 ErrNoNewFrame（由调用方跳过本帧，不重建后端）。
func (u *UnifiedCapturer) CaptureRGBA(maxWidth, dxgiTimeoutMS int, skipOnIdle bool) (img *image.RGBA, meta CaptureMeta, changed bool, err error) {
	return u.grab(maxWidth, dxgiTimeoutMS, !skipOnIdle)
}

func (u *UnifiedCapturer) grab(maxWidth, dxgiTimeoutMS int, allowGDIOnTimeout bool) (*image.RGBA, CaptureMeta, bool, error) {
	// 固定 OS 线程：SetThreadDesktop、GetDC(0)、BitBlt 必须作用于同一个线程桌面。
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if !u.sessionIDCached {
		u.sessionID = session.CurrentProcessSessionID()
		ls := session.LocalSnapshot()
		u.username = ls.Username
		u.sessionIDCached = true
	}

	desktopName, desktopChanged, err := u.tracker.Sync()
	if err != nil {
		meta := u.lastMeta
		meta.Backend = u.lastBackend
		return nil, meta, false, fmt.Errorf("获取当前输入桌面失败: %w", err)
	}
	metaDesktop := desktopName
	lockKnown, locked := session.SessionLockState(u.sessionID)

	baseMeta := func(backend string, w, h int) CaptureMeta {
		state := session.ClassifyDesktop(metaDesktop, u.username, lockKnown, locked)
		return CaptureMeta{
			Backend:      backend,
			Desktop:      metaDesktop,
			SessionID:    u.sessionID,
			SessionState: state,
			Width:        w,
			Height:       h,
		}
	}

	if IsSecureDesktopName(desktopName) {
		// 安全桌面（锁屏/登录界面/UAC）：DXGI 不支持，切到 GDI。
		u.closeDXGI()
		if !u.lockscreenEnabled {
			return nil, baseMeta(BackendGDI, 0, 0), false, ErrSecureDesktopDisabled
		}
		g, gerr := u.ensureGDI(maxWidth, desktopName, desktopChanged)
		if gerr != nil {
			return nil, baseMeta(BackendGDI, 0, 0), false, gerr
		}
		img, ierr := g.CaptureImage()
		if ierr != nil {
			u.closeGDI()
			return nil, baseMeta(BackendGDI, 0, 0), false, ierr
		}
		meta := baseMeta(BackendGDI, img.Bounds().Dx(), img.Bounds().Dy())
		changed := desktopChanged || (u.lastBackend != "" && u.lastBackend != BackendGDI)
		u.lastBackend = BackendGDI
		u.lastDesktop = desktopName
		u.lastMeta = meta
		return img, meta, changed, nil
	}

	// Default 用户桌面：优先 DXGI。
	var dxgiFallbackErr error
	if u.backendPref != BackendGDI && time.Now().After(u.dxgiCooldownUntil) {
		if u.dxgi == nil || desktopChanged {
			u.closeDXGI()
			d, derr := NewDXGICapturer()
			if derr != nil {
				dxgiFallbackErr = derr
				u.dxgiCooldownUntil = time.Now().Add(30 * time.Second)
			} else {
				u.dxgi = d
			}
		}
		if u.dxgi != nil {
			if dxgiTimeoutMS < 0 {
				dxgiTimeoutMS = 0
			}
			dimg, derr := u.dxgi.CaptureImage(dxgiTimeoutMS)
			if derr == nil {
				out := resizeToWidth(dimg, maxWidth)
				meta := baseMeta(BackendDXGI, out.Bounds().Dx(), out.Bounds().Dy())
				changed := desktopChanged || (u.lastBackend != "" && u.lastBackend != BackendDXGI)
				u.lastBackend = BackendDXGI
				u.lastDesktop = desktopName
				u.lastMeta = meta
				return out, meta, changed, nil
			}
			if errors.Is(derr, ErrNoNewFrame) {
				if allowGDIOnTimeout {
					// 截图/周期采集必须出图：已有完整桌面缓存（纯静止/仅鼠标动）直接秒出缓存帧，
					// 不触发 GDI 回退也不记 fallback_reason；冷启动首帧尚未拿到桌面帧才再重试/GDI 兜底。
					if cached, ok := u.dxgi.CachedImage(); ok {
						out := resizeToWidth(cached, maxWidth)
						meta := baseMeta(BackendDXGI, out.Bounds().Dx(), out.Bounds().Dy())
						changed := desktopChanged || (u.lastBackend != "" && u.lastBackend != BackendDXGI)
						u.lastBackend = BackendDXGI
						u.lastDesktop = desktopName
						u.lastMeta = meta
						return out, meta, changed, nil
					}
					if dimg2, rerr := u.dxgi.CaptureImage(800); rerr == nil {
						out := resizeToWidth(dimg2, maxWidth)
						meta := baseMeta(BackendDXGI, out.Bounds().Dx(), out.Bounds().Dy())
						changed := desktopChanged || (u.lastBackend != "" && u.lastBackend != BackendDXGI)
						u.lastBackend = BackendDXGI
						u.lastDesktop = desktopName
						u.lastMeta = meta
						return out, meta, changed, nil
					}
					dxgiFallbackErr = derr
				} else {
					// 实时控制流：静止桌面无新帧直接跳过本帧，不触发后端重建。
					meta := baseMeta(BackendDXGI, u.widthHint(maxWidth), 0)
					u.lastMeta = meta
					return nil, meta, false, ErrNoNewFrame
				}
			} else {
				// ACCESS_LOST / 设备重置 / 模式变化：销毁旧后端并冷却重试，本帧 GDI 兜底。
				dxgiFallbackErr = derr
				u.closeDXGI()
				u.dxgiCooldownUntil = time.Now().Add(15 * time.Second)
			}
		}
	}

	// GDI 回退（或显式 backend=gdi）。
	g, gerr := u.ensureGDI(maxWidth, desktopName, desktopChanged)
	if gerr != nil {
		if dxgiFallbackErr != nil {
			return nil, baseMeta(BackendGDI, 0, 0), false, fmt.Errorf("DXGI(%v) 回退 GDI 也失败: %w", dxgiFallbackErr, gerr)
		}
		return nil, baseMeta(BackendGDI, 0, 0), false, gerr
	}
	img, ierr := g.CaptureImage()
	if ierr != nil {
		u.closeGDI()
		if dxgiFallbackErr != nil {
			return nil, baseMeta(BackendGDI, 0, 0), false, fmt.Errorf("DXGI(%v) 回退 GDI 也失败: %w", dxgiFallbackErr, ierr)
		}
		return nil, baseMeta(BackendGDI, 0, 0), false, ierr
	}
	meta := baseMeta(BackendGDI, img.Bounds().Dx(), img.Bounds().Dy())
	if dxgiFallbackErr != nil && u.backendPref != BackendGDI {
		meta.FallbackReason = dxgiFallbackErr.Error()
	}
	changed := desktopChanged || (u.lastBackend != "" && u.lastBackend != BackendGDI)
	u.lastBackend = BackendGDI
	u.lastDesktop = desktopName
	u.lastMeta = meta
	return img, meta, changed, nil
}

func (u *UnifiedCapturer) widthHint(maxWidth int) int {
	if maxWidth > 0 {
		return maxWidth
	}
	return int(getSystemMetrics(smCxVirtualScreen))
}

func (u *UnifiedCapturer) ensureGDI(maxWidth int, desktopName string, forceRecreate bool) (*ScreenCapturer, error) {
	srcW := int(getSystemMetrics(smCxVirtualScreen))
	srcH := int(getSystemMetrics(smCyVirtualScreen))
	if srcW <= 0 || srcH <= 0 {
		srcW = int(getSystemMetrics(smCxScreen))
		srcH = int(getSystemMetrics(smCyScreen))
	}
	if u.gdi == nil || forceRecreate || u.gdiDesktop != desktopName ||
		u.gdiSrcW != srcW || u.gdiSrcH != srcH {
		u.closeGDI()
		g, err := NewScreenCapturer(maxWidth)
		if err != nil {
			return nil, err
		}
		u.gdi = g
		u.gdiSrcW, u.gdiSrcH = srcW, srcH
		u.gdiDesktop = desktopName
	}
	return u.gdi, nil
}

func (u *UnifiedCapturer) closeDXGI() {
	if u.dxgi != nil {
		u.dxgi.Close()
		u.dxgi = nil
	}
}

func (u *UnifiedCapturer) closeGDI() {
	if u.gdi != nil {
		u.gdi.Close()
		u.gdi = nil
	}
}

// Close 释放全部后端与桌面句柄（幂等）。
func (u *UnifiedCapturer) Close() {
	u.closeDXGI()
	u.closeGDI()
	u.tracker.Close()
}
