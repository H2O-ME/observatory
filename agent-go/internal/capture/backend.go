package capture

import (
	"encoding/json"
	"errors"
	"strings"
)

// 采集后端名（随 health.capture.backend 与截图命令元数据上报）。
const (
	BackendAuto = "auto"
	BackendDXGI = "dxgi"
	BackendGDI  = "gdi"
)

// 采集失败细分原因（health.capture.error_kind / 诊断字段）。
const (
	ErrKindNone             = ""
	ErrKindNoSession        = "no_session"
	ErrKindLocked           = "locked"
	ErrKindSecureDesktop    = "secure_desktop"
	ErrKindBackendInit      = "backend_init"
	ErrKindBitBlt           = "bitblt"
	ErrKindAccessLost       = "access_lost"
	ErrKindNoOutput         = "no_output"
	ErrKindTimeout          = "timeout"
	ErrKindHelper           = "helper"
	ErrKindDisabledByPolicy = "disabled_by_policy"
)

// 通过 stderr 传递结构化采集元数据的前缀（stdout 保持纯 JPEG/帧二进制协议不变）。
const (
	OnceMetaPrefix = "OBS_CAP_META "
	CtrlMetaPrefix = "OBS_CTRL_META "
)

// CaptureMeta 一帧（或一次桌面状态变化）的真实采集元数据，由会话内 helper 上报。
type CaptureMeta struct {
	Backend      string `json:"backend"`
	Desktop      string `json:"desktop"`
	SessionID    uint32 `json:"session_id"`
	SessionState string `json:"session_state"`
	Width        int    `json:"width,omitempty"`
	Height       int    `json:"height,omitempty"`
	// FallbackReason 当配置 auto/dxgi 但最终回退到 GDI 时，记录 DXGI 失败原因（诊断用）。
	FallbackReason string `json:"fallback_reason,omitempty"`
}

// FormatMetaLine 编码一行元数据到 stderr。
func FormatMetaLine(prefix string, meta CaptureMeta) string {
	b, err := json.Marshal(meta)
	if err != nil {
		return ""
	}
	return prefix + string(b)
}

// ParseMetaLine 若 line 以 prefix 开头则解析 JSON 并返回 true。
func ParseMetaLine(line, prefix string, meta *CaptureMeta) bool {
	if !strings.HasPrefix(line, prefix) || meta == nil {
		return false
	}
	raw := strings.TrimSpace(strings.TrimPrefix(line, prefix))
	if raw == "" {
		return false
	}
	return json.Unmarshal([]byte(raw), meta) == nil
}

var (
	// ErrNoNewFrame DXGI 在超时内没有新帧（画面静止属正常，不应拆后端重连）。
	ErrNoNewFrame = errors.New("桌面暂无新帧")
	// ErrSecureDesktopDisabled 策略关闭了锁屏/安全桌面画面采集。
	ErrSecureDesktopDisabled = errors.New("锁屏/安全桌面采集已被策略关闭")
	// ErrBitBlt GDI BitBlt/StretchBlt 返回失败。
	ErrBitBlt = errors.New("GDI BitBlt 失败")
)

// NormalizeBackend 归一化采集后端配置（未知值回落 auto）。
func NormalizeBackend(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case BackendDXGI:
		return BackendDXGI
	case BackendGDI:
		return BackendGDI
	default:
		return BackendAuto
	}
}

// IsSecureDesktopName 判断桌面名是否为安全桌面（非 Default 即视为安全桌面，
// 覆盖 Winlogon、屏幕保护安全桌面与自定义 UAC 桌面）。
func IsSecureDesktopName(name string) bool {
	return name != "" && !strings.EqualFold(strings.TrimSpace(name), "Default")
}

// ClassifyCaptureErrorKind 纯函数：把底层错误映射成可读的 error_kind。
func ClassifyCaptureErrorKind(err error, desktopName string) string {
	if err == nil {
		return ErrKindNone
	}
	if errors.Is(err, ErrNoSession) {
		return ErrKindNoSession
	}
	if errors.Is(err, ErrSecureDesktopDisabled) {
		return ErrKindDisabledByPolicy
	}
	if errors.Is(err, ErrNoNewFrame) {
		return ErrKindNone
	}
	var de *DXGIError
	if errors.As(err, &de) {
		switch de.Code {
		case hresultAccessLost, hresultSessionDisconnected:
			return ErrKindAccessLost
		}
		return ErrKindBackendInit
	}
	if strings.Contains(err.Error(), "超时") || strings.Contains(strings.ToLower(err.Error()), "timeout") {
		return ErrKindTimeout
	}
	if errors.Is(err, ErrBitBlt) || strings.Contains(err.Error(), "BitBlt") {
		if IsSecureDesktopName(desktopName) {
			return ErrKindSecureDesktop
		}
		return ErrKindBitBlt
	}
	return ErrKindHelper
}

// COM HRESULT 常量（DXGI/D3D11）。定义为无符号常量便于比较原始返回值。
const (
	hresultAccessLost            uint32 = 0x887A0026
	hresultWaitTimeout           uint32 = 0x887A0027
	hresultUnsupported           uint32 = 0x887A0004
	hresultNotFound              uint32 = 0x887A0002
	hresultNotCurrentlyAvailable uint32 = 0x887A0022
	hresultInvalidCall           uint32 = 0x887A0001
	hresultDeviceRemoved         uint32 = 0x887A0005
	hresultDeviceReset           uint32 = 0x887A0007
	hresultSessionDisconnected   uint32 = 0x887A0028
)

// DXGIError 带 HRESULT 的采集错误。
type DXGIError struct {
	Op   string
	Code uint32
}

func (e *DXGIError) Error() string {
	return e.Op + " 失败 (HRESULT=0x" + hex32(e.Code) + ")"
}

func (e *DXGIError) Unwrap() error { return nil }

// HRESULT 分类工具方法。
func (e *DXGIError) IsAccessLost() bool {
	return e.Code == hresultAccessLost || e.Code == hresultSessionDisconnected
}

func (e *DXGIError) IsFallbackable() bool {
	switch e.Code {
	case hresultUnsupported, hresultNotFound, hresultNotCurrentlyAvailable, hresultInvalidCall,
		hresultDeviceRemoved, hresultDeviceReset, hresultAccessLost, hresultSessionDisconnected:
		return true
	default:
		return false
	}
}

func hex32(v uint32) string {
	const digits = "0123456789ABCDEF"
	var b [8]byte
	for i := 7; i >= 0; i-- {
		b[i] = digits[v&0xF]
		v >>= 4
	}
	return string(b[:])
}
