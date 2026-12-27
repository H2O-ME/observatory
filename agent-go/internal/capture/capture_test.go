package capture

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"testing"
)

func makeTestJPEG(t *testing.T, width, height int, shade uint8) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			img.SetRGBA(x, y, color.RGBA{R: shade, G: uint8((x + y) % 256), B: shade / 2, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 80}); err != nil {
		t.Fatalf("生成测试 JPEG 失败: %v", err)
	}
	return buf.Bytes()
}

func TestSettingsFromMapClampsAndDefaults(t *testing.T) {
	def := SettingsFromMap(nil)
	if !def.Enabled || def.IntervalS != 30 || def.OnChangeOnly || def.ChangeThreshold != 8 ||
		def.JPEGQuality != DefaultJPEGQuality || def.MaxWidth != DefaultMaxWidth {
		t.Fatalf("默认设置不符: %+v", def)
	}
	s := SettingsFromMap(map[string]any{
		"capture_enabled":          false,
		"capture_interval_s":       float64(1),
		"capture_on_change_only":   true,
		"capture_change_threshold": float64(999),
		"jpeg_quality":             float64(200),
		"max_width":                float64(10),
	})
	if s.Enabled {
		t.Fatal("capture_enabled=false 未生效")
	}
	if s.IntervalS != 5 || s.ChangeThreshold != 64 || s.JPEGQuality != MaxJPEGQuality || s.MaxWidth != MinMaxWidth {
		t.Fatalf("钳制不符: %+v", s)
	}
	if !s.OnChangeOnly {
		t.Fatalf("布尔设置未生效: %+v", s)
	}
}

func TestEngineIntervalPolicyAndHealth(t *testing.T) {
	jpegData := makeTestJPEG(t, 32, 24, 120)
	grabs := 0
	var emitted []Frame
	engine := NewEngine(func(quality, maxWidth int) ([]byte, int, int, error) {
		grabs++
		return jpegData, 32, 24, nil
	}, Settings{Enabled: true, IntervalS: 5, ChangeThreshold: 8, JPEGQuality: 80, MaxWidth: 1600}, func() int64 { return 0 })
	engine.SetOnFrame(func(frame Frame) { emitted = append(emitted, frame) })
	// 固定时钟由参数注入：clock 仅在 CaptureNow 内部默认用到，Poll 用显式 nowMS。
	if health := engine.Health(); health.State != "starting" {
		t.Fatalf("初始健康应为 starting: %+v", health)
	}
	if frame := engine.Poll(1000); frame == nil {
		t.Fatal("首次 Poll 应出帧")
	}
	if grabs != 1 || len(emitted) != 1 {
		t.Fatalf("首次抓屏计数不符 grabs=%d emitted=%d", grabs, len(emitted))
	}
	stamp := emitted[0].DeviceTSMS
	if stamp != 1000 || emitted[0].Width != 32 || emitted[0].Height != 24 || len(emitted[0].JPEG) == 0 {
		t.Fatalf("帧字段不符: %+v", emitted[0])
	}
	if frame := engine.Poll(2000); frame != nil || grabs != 1 {
		t.Fatalf("间隔未到不应抓屏: grabs=%d", grabs)
	}
	if health := engine.Health(); health.State != "ok" || health.Frames != 1 {
		t.Fatalf("健康状态不符: %+v", health)
	}
	if due := engine.NextDueInMS(2000); due != 4000 {
		t.Fatalf("NextDueInMS(2000) 应为 4000，实际 %d", due)
	}
	if frame := engine.Poll(6001); frame == nil || grabs != 2 {
		t.Fatalf("到间隔应抓屏 grabs=%d", grabs)
	}
	engine.UpdateSettings(Settings{Enabled: false, IntervalS: 5, ChangeThreshold: 8, JPEGQuality: 80, MaxWidth: 1600})
	if frame := engine.Poll(70000); frame != nil {
		t.Fatal("禁用后不应抓屏")
	}
	if health := engine.Health(); health.State != "disabled" {
		t.Fatalf("禁用后健康应为 disabled: %+v", health)
	}
}

func TestEngineOnChangeOnlySkipsUnchangedButForces(t *testing.T) {
	same := makeTestJPEG(t, 48, 27, 100)
	changed := makeTestJPEG(t, 48, 27, 220)
	current := same
	grabs := 0
	emitted := 0
	engine := NewEngine(func(quality, maxWidth int) ([]byte, int, int, error) {
		grabs++
		return current, 48, 27, nil
	}, Settings{Enabled: true, IntervalS: 30, OnChangeOnly: true, ChangeThreshold: 8, JPEGQuality: 80, MaxWidth: 1600}, nil)
	engine.SetOnFrame(func(frame Frame) { emitted++ })

	if frame := engine.Poll(1000); frame == nil {
		t.Fatal("首帧应强制出帧")
	}
	// 5s 后检查：画面未变 → 不出帧、streak+1。
	if frame := engine.Poll(6000); frame != nil {
		t.Fatal("未变化不应出帧")
	}
	if emitted != 1 || grabs != 2 {
		t.Fatalf("未变化处理不符 emitted=%d grabs=%d", emitted, grabs)
	}
	// streak=1 → 检查间隔 20s；15s 后（t=21000）未到，等待。
	if frame := engine.Poll(21000); frame != nil || grabs != 2 {
		t.Fatalf("20s 间隔未到不应检查: grabs=%d", grabs)
	}
	// t=26000 到 20s（6000+20000）→ 变化图像出帧。
	current = changed
	if frame := engine.Poll(26000); frame == nil {
		t.Fatal("画面变化应出帧")
	}
	if emitted != 2 {
		t.Fatalf("变化后出帧计数不符: %d", emitted)
	}
	// 强制帧：即使画面不变，静止超过 60s（streak 0 → 60s）也要出帧。
	if frame := engine.Poll(86001); frame == nil {
		t.Fatal("到强制间隔应出帧")
	}
}

func TestEngineNoSessionAndFailureBackoff(t *testing.T) {
	grabs := 0
	engine := NewEngine(func(quality, maxWidth int) ([]byte, int, int, error) {
		grabs++
		return nil, 0, 0, fmt.Errorf("%w: no desktop", ErrNoSession)
	}, DefaultSettings(), nil)
	if frame := engine.Poll(1000); frame != nil {
		t.Fatal("无会话不应出帧")
	}
	health := engine.Health()
	if health.State != "no_session" || health.ConsecutiveFailures != 1 {
		t.Fatalf("无会话健康不符: %+v", health)
	}
	if grabs != 1 {
		t.Fatalf("应尝试一次抓屏: %d", grabs)
	}
	if due := engine.NextDueInMS(1000); due != int64(FailureBackoffMS[0]) {
		t.Fatalf("首次失败退避应为 %dms，实际 %d", FailureBackoffMS[0], due)
	}
	// 退避期内不应再次抓屏。
	if frame := engine.Poll(1100); frame != nil || grabs != 1 {
		t.Fatalf("退避期内不应重试: grabs=%d", grabs)
	}
	if due := engine.NextDueInMS(1100); due != 400 {
		t.Fatalf("退避剩余应为 400ms，实际 %d", due)
	}
	if frame := engine.Poll(1600); frame != nil || grabs != 2 {
		t.Fatalf("退避到期应重试: grabs=%d", grabs)
	}
}

func TestEngineBlockedError(t *testing.T) {
	engine := NewEngine(func(quality, maxWidth int) ([]byte, int, int, error) {
		return nil, 0, 0, errors.New("BitBlt 失败")
	}, DefaultSettings(), nil)
	if frame := engine.Poll(100); frame != nil {
		t.Fatal("失败不应出帧")
	}
	health := engine.Health()
	if health.State != "blocked" || health.LastError != "BitBlt 失败" {
		t.Fatalf("blocked 健康不符: %+v", health)
	}
}

func TestEngineCaptureNowIgnoresDisabled(t *testing.T) {
	jpegData := makeTestJPEG(t, 32, 24, 90)
	engine := NewEngine(func(quality, maxWidth int) ([]byte, int, int, error) {
		return jpegData, 32, 24, nil
	}, Settings{Enabled: false, IntervalS: 30, ChangeThreshold: 8, JPEGQuality: 72, MaxWidth: 1600}, nil)
	emitted := 0
	engine.SetOnFrame(func(frame Frame) { emitted++ })
	frame, err := engine.CaptureNow(5000)
	if err != nil || frame == nil {
		t.Fatalf("CaptureNow 失败: frame=%v err=%v", frame, err)
	}
	if frame.Quality != 72 || frame.DeviceTSMS != 5000 || frame.Width != 32 || len(frame.JPEG) == 0 {
		t.Fatalf("CaptureNow 帧字段不符: %+v", frame)
	}
	if emitted != 1 {
		t.Fatalf("CaptureNow 应触发 OnFrame: %d", emitted)
	}
	if health := engine.Health(); health.State != "disabled" {
		t.Fatalf("CaptureNow 不应改变禁用健康状态: %+v", health)
	}
}

// 视频控制流期间暂停周期采集（与 Python set_control_active 同语义）；命令触发
// 的一次性截图与健康判定不受影响，恢复后立刻可以抓屏。
func TestEngineControlActivePausesPeriodicCapture(t *testing.T) {
	jpegData := makeTestJPEG(t, 32, 24, 120)
	grabs := 0
	engine := NewEngine(func(quality, maxWidth int) ([]byte, int, int, error) {
		grabs++
		return jpegData, 32, 24, nil
	}, Settings{Enabled: true, IntervalS: 5, ChangeThreshold: 8, JPEGQuality: 80, MaxWidth: 1600}, nil)
	engine.SetControlActive(true)
	if frame := engine.Poll(1000); frame != nil || grabs != 0 {
		t.Fatalf("控制流期间不应周期抓屏 grabs=%d", grabs)
	}
	if due := engine.NextDueInMS(1000); due != 60000 {
		t.Fatalf("暂停期间 NextDueInMS 应为 60000，实际 %d", due)
	}
	if frame, err := engine.CaptureNow(1000); err != nil || frame == nil {
		t.Fatalf("命令截图不应受控制流影响: %v", err)
	}
	if health := engine.Health(); health.State != "paused" || health.Reason != "实时控制进行中，周期采集暂停" {
		t.Fatalf("控制流期间健康应为 paused: %+v", health)
	}
	engine.SetControlActive(false)
	if health := engine.Health(); health.State != "ok" {
		t.Fatalf("控制结束后健康应恢复 ok: %+v", health)
	}
	if frame := engine.Poll(7000); frame == nil || grabs != 2 {
		t.Fatalf("恢复后应立即抓屏 grabs=%d", grabs)
	}
}

func TestEngineHealthControlActivePriority(t *testing.T) {
	engine := NewEngine(func(quality, maxWidth int) ([]byte, int, int, error) {
		return nil, 0, 0, errors.New("BitBlt 失败")
	}, DefaultSettings(), nil)
	// 失败与控制暂停同时存在时优先报 paused（对齐 Python health）。
	engine.Poll(100)
	engine.SetControlActive(true)
	if h := engine.Health(); h.State != "paused" {
		t.Fatalf("controlActive 应优先于 failures: %+v", h)
	}
	// disabled 优先于 paused。
	s := DefaultSettings()
	s.Enabled = false
	engine.UpdateSettings(s)
	if h := engine.Health(); h.State != "disabled" {
		t.Fatalf("disabled 应优先于 paused: %+v", h)
	}
	if _, ok := map[string]bool{"blocked": true, "no_session": true}[engine.Health().State]; ok {
		t.Fatal("paused/disabled 不得落入服务端阻断状态")
	}
}

func TestSignatureDiffAndJPEGSignature(t *testing.T) {
	if score := signatureDiff(nil, []byte{1, 2}); score != SignatureChanged {
		t.Fatalf("nil 前帧应为 255: %d", score)
	}
	a := make([]byte, SignatureWidth*SignatureHeight)
	b := make([]byte, len(a))
	if score := signatureDiff(a, b); score != 0 {
		t.Fatalf("相同指纹应为 0: %d", score)
	}
	// 只改 32 格（每格差 20）：top-k 平均 = 20。
	for i := 0; i < SignatureTopK; i++ {
		b[i] = 20
	}
	if score := signatureDiff(a, b); score != 20 {
		t.Fatalf("top-k 差异应为 20: %d", score)
	}
	// 全桌平均：全部改 8 → 8。
	for i := range b {
		b[i] = 8
	}
	if score := signatureDiff(a, b); score != 8 {
		t.Fatalf("全桌平均差异应为 8: %d", score)
	}
	if isChanged(7, 8) || !isChanged(8, 8) {
		t.Fatal("isChanged 阈值语义不符")
	}

	sig, err := signatureOf(makeTestJPEG(t, 64, 36, 128))
	if err != nil {
		t.Fatalf("signatureOf 失败: %v", err)
	}
	if len(sig) != SignatureWidth*SignatureHeight {
		t.Fatalf("指纹长度不符: %d", len(sig))
	}
}

func TestNewFrameIDFormat(t *testing.T) {
	id := newFrameID()
	if len(id) != 36 {
		t.Fatalf("frame id 长度不符: %q", id)
	}
	for _, r := range id {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || r == '-') {
			t.Fatalf("frame id 含非法字符: %q", id)
		}
	}
}
