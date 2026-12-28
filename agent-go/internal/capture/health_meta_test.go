package capture

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"testing"
)

func solidJPEG(t *testing.T, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 64, 36))
	for y := 0; y < 36; y++ {
		for x := 0; x < 64; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatalf("编码测试 JPEG 失败: %v", err)
	}
	return buf.Bytes()
}

func TestEngineSessionMetaAndLockedByPolicy(t *testing.T) {
	jpg := solidJPEG(t, color.RGBA{R: 30, G: 60, B: 90, A: 255})
	meta := CaptureMeta{Backend: BackendGDI, Desktop: "Winlogon", SessionID: 2, SessionState: "LOCKED"}
	grabErr := error(nil)
	clockMS := int64(1000)

	e := NewEngine(func(q, mw int) ([]byte, int, int, error) {
		if grabErr != nil {
			return nil, 0, 0, grabErr
		}
		return jpg, 64, 36, nil
	}, DefaultSettings(), func() int64 { clockMS += 100; return clockMS })
	e.UpdateSessionInfo("ACTIVE", "Default", 1, 2, []int{1, 3})
	e.SetGrabMetaProvider(func() CaptureMeta { return meta })

	if _, err := e.CaptureNow(1000); err != nil {
		t.Fatalf("首次抓帧失败: %v", err)
	}
	h := e.Health()
	// helper 内地面真值覆盖服务侧探测：桌面/状态/SessionID/后端都取 helper 上报值。
	if h.State != "ok" || h.SessionState != "LOCKED" || h.Desktop != "Winlogon" || h.Backend != "gdi" || h.SessionID != 2 {
		t.Fatalf("锁屏画面正常采集时应 state=ok 并透传地面真值元数据: %+v", h)
	}
	if h.Sessions != 2 || len(h.Workers) != 2 || h.Workers[1] != 3 {
		t.Fatalf("会话统计字段丢失: %+v", h)
	}
	m := h.ToMap()
	for _, key := range []string{"session_state", "desktop", "backend", "session_id", "error_kind", "at_ms", "sessions", "workers"} {
		if _, ok := m[key]; !ok {
			t.Fatalf("Health.ToMap 缺少键 %s", key)
		}
	}

	// 策略关闭锁屏采集：helper 报 ErrSecureDesktopDisabled → state=locked + error_kind=disabled_by_policy。
	meta = CaptureMeta{Backend: BackendGDI, Desktop: "Winlogon", SessionID: 2, SessionState: "LOCKED"}
	grabErr = ErrSecureDesktopDisabled
	if _, err := e.CaptureNow(2000); err == nil {
		t.Fatal("锁屏策略关闭时应返回错误")
	}
	h = e.Health()
	if h.State != "locked" || h.ErrorKind != ErrKindDisabledByPolicy {
		t.Fatalf("锁屏采集被策略关闭时应为 state=locked: %+v", h)
	}

	// 解锁事件立即清退避与策略标记，下一轮 Poll 立刻抓帧恢复 ok。
	HandleEventUnlock := func() {
		e.HandleSessionEvent("unlock")
	}
	HandleEventUnlock()
	grabErr = nil
	meta = CaptureMeta{Backend: BackendDXGI, Desktop: "Default", SessionID: 2, SessionState: "ACTIVE"}
	h = e.Health()
	if h.ConsecutiveFailures != 0 || h.ErrorKind != ErrKindNone {
		t.Fatalf("unlock 事件未清失败退避状态: %+v", h)
	}
	clockMS += 10_000
	frame := e.Poll(clockMS)
	if frame == nil {
		t.Fatal("unlock 后 Poll 应立即抓帧而不是继续等退避")
	}
	if frame.Backend != BackendDXGI || frame.SessionID != 2 {
		t.Fatalf("Frame 未携带后端/会话元数据: %+v", frame)
	}
	if h = e.Health(); h.State != "ok" {
		t.Fatalf("恢复抓帧后 state 应为 ok: %+v", h)
	}

	// 控制流只更新桌面状态时不应冲掉会话统计（helper meta 为空时回落到服务侧快照字段）。
	meta = CaptureMeta{}
	e.UpdateControlMetaState("SECURE_DESKTOP", "Winlogon", 2)
	if h = e.Health(); h.Sessions != 2 || h.Desktop != "Winlogon" || h.SessionState != "SECURE_DESKTOP" || h.SessionID != 2 {
		t.Fatalf("UpdateControlMetaState 破坏会话统计或兜底桌面名: %+v", h)
	}
}

func TestEngineNoSessionVsBitBltClassification(t *testing.T) {
	grabErr := ErrNoSession
	e := NewEngine(func(q, mw int) ([]byte, int, int, error) { return nil, 0, 0, grabErr }, DefaultSettings(), nil)
	if _, err := e.CaptureNow(1); !errors.Is(err, ErrNoSession) {
		t.Fatalf("期望 ErrNoSession，实际 %v", err)
	}
	if h := e.Health(); h.State != "no_session" || h.ErrorKind != ErrKindNoSession || h.SessionState != "NO_SESSION" {
		t.Fatalf("无会话健康快照不正确: %+v", h)
	}

	grabErr = errors.New("BitBlt 拒绝访问")
	e.SetGrabMetaProvider(func() CaptureMeta { return CaptureMeta{Desktop: "Default", SessionState: "ACTIVE"} })
	_, _ = e.CaptureNow(2)
	if h := e.Health(); h.State != "blocked" || h.ErrorKind != ErrKindBitBlt {
		t.Fatalf("GDI BitBlt 失败应归类 blocked/bitblt，实际 %+v", h)
	}
}

func TestEngineSessionEpochPreventsStaleOkAndMeta(t *testing.T) {
	jpg := solidJPEG(t, color.RGBA{R: 30, G: 60, B: 90, A: 255})
	grabErr := error(nil)
	meta := CaptureMeta{Backend: BackendDXGI, Desktop: "Default", SessionID: 2, SessionState: "ACTIVE"}
	attemptMeta := meta
	clockMS := int64(1000)

	e := NewEngine(func(q, mw int) ([]byte, int, int, error) {
		if grabErr != nil {
			return nil, 0, 0, grabErr
		}
		return jpg, 64, 36, nil
	}, DefaultSettings(), func() int64 { clockMS += 100; return clockMS })
	e.UpdateSessionInfo("ACTIVE", "Default", 2, 1, []int{2})
	e.SetGrabMetaProvider(func() CaptureMeta { return meta })
	e.SetGrabAttemptMetaProvider(func() CaptureMeta { return attemptMeta })
	if _, err := e.CaptureNow(1000); err != nil {
		t.Fatalf("首次抓帧失败: %v", err)
	}
	if h := e.Health(); h.State != "ok" || h.SessionState != "ACTIVE" || h.Desktop != "Default" {
		t.Fatalf("正常桌面应为 ok/ACTIVE/Default: %+v", h)
	}

	// 锁屏事件后、下一帧前：旧帧/旧元数据不能报 ok，也不能覆盖新桌面状态。
	e.UpdateSessionInfo("LOCKED", "Winlogon", 2, 1, []int{2})
	e.HandleSessionEvent("lock")
	if h := e.Health(); h.State != "starting" || h.SessionState != "LOCKED" || h.Desktop != "Winlogon" {
		t.Fatalf("锁屏事件后下一帧前应为 starting/LOCKED/Winlogon: %+v", h)
	}

	// 失败尝试：使用 attemptMeta 分类并透传真实桌面，不闪 ok。
	attemptMeta = CaptureMeta{Backend: BackendGDI, Desktop: "Winlogon", SessionID: 2, SessionState: "LOCKED"}
	grabErr = ErrSecureDesktopDisabled
	if _, err := e.CaptureNow(1100); err == nil {
		t.Fatal("策略关闭锁屏采集时应返回错误")
	}
	if h := e.Health(); h.State != "locked" || h.ErrorKind != ErrKindDisabledByPolicy || h.SessionState != "LOCKED" || h.Desktop != "Winlogon" {
		t.Fatalf("锁屏策略关闭健康快照不正确: %+v", h)
	}

	// 解锁事件清失败后、新帧前：应回到 starting，且不沿用上次失败元数据。
	e.UpdateSessionInfo("ACTIVE", "Default", 2, 1, []int{2})
	e.HandleSessionEvent("unlock")
	if h := e.Health(); h.State != "starting" || h.SessionState != "ACTIVE" || h.Desktop != "Default" {
		t.Fatalf("解锁后下一帧前应为 starting/ACTIVE/Default: %+v", h)
	}

	grabErr = nil
	meta = CaptureMeta{Backend: BackendDXGI, Desktop: "Default", SessionID: 2, SessionState: "ACTIVE"}
	if _, err := e.CaptureNow(1200); err != nil {
		t.Fatalf("解锁后抓帧失败: %v", err)
	}
	if h := e.Health(); h.State != "ok" || h.SessionState != "ACTIVE" || h.Desktop != "Default" {
		t.Fatalf("新帧产出后应恢复 ok/ACTIVE/Default: %+v", h)
	}
}
