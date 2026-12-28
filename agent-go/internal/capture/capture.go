// Package capture Go 受控端采集引擎：采集策略、帧指纹、JPEG 质量/分辨率钳制、
// 失败退避与健康快照（agent/observatory_agent/tasks/capture.py 的 Go 对齐）。
//
// 与 Python 版同样的三条纪律：
//  1. 抓屏发生在交互式用户会话（helper 子进程），服务进程只做策略与上传；
//  2. 周期采集与命令截图共用同一个抓屏实现（Grabber 注入，单测无需真实桌面）；
//  3. 健康状态（state/reason/last_frame_ms/...）由引擎自己产出，服务端不二次推断。
package capture

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"image/color"
	"image/jpeg"
	"math"
	"sort"
	"sync"
	"time"
)

// 指纹/策略常量（capture.py:37-66 逐项对齐）。
const (
	SignatureWidth   = 64
	SignatureHeight  = 36
	SignatureTopK    = 32
	SignatureChanged = 255

	DefaultJPEGQuality = 80
	MinJPEGQuality     = 30
	MaxJPEGQuality     = 95
	DefaultMaxWidth    = 1600
	MinMaxWidth        = 320
	MaxMaxWidth        = 3840

	FailuresLogEvery = 30
)

var (
	// ChangeIntervalsS 静止画面检查间隔阶梯（秒）。
	ChangeIntervalsS = []int{5, 20, 60}
	// ForcedIntervalsS 静止画面强制出帧间隔阶梯（秒）。
	ForcedIntervalsS = []int{60, 240, 300}
	// FailureBackoffMS 连续采集失败退避阶梯（毫秒）。
	FailureBackoffMS = []int{500, 2000, 10000}
)

// ErrNoSession 当前没有已登录的交互式桌面会话可采集（服务端能力位据此降级）。
var ErrNoSession = errors.New("没有已登录的交互式桌面会话")

// Grabber 抓一帧并编码为 JPEG；quality/maxWidth 由调用方按配置钳制后传入。
// 返回的 width/height 是编码后的像素尺寸（不含缩放前原图尺寸）。
type Grabber func(quality, maxWidth int) (jpegData []byte, width, height int, err error)

// Settings 采集相关配置的不可变快照（来自服务端设置，落地时做钳制）。
type Settings struct {
	Enabled         bool
	IntervalS       int
	OnChangeOnly    bool
	ChangeThreshold int
	JPEGQuality     int
	MaxWidth        int
}

// DefaultSettings 默认设置（capture.py CaptureSettings 默认值）。
func DefaultSettings() Settings {
	return Settings{
		Enabled:         true,
		IntervalS:       30,
		OnChangeOnly:    false,
		ChangeThreshold: 8,
		JPEGQuality:     DefaultJPEGQuality,
		MaxWidth:        DefaultMaxWidth,
	}
}

// SettingsFromMap 从服务端设置字典构造；缺键/类型错回落默认值，不抛异常。
func SettingsFromMap(values map[string]any) Settings {
	s := DefaultSettings()
	if values == nil {
		return s
	}
	s.Enabled = mapBool(values, "capture_enabled", s.Enabled)
	s.IntervalS = clampInt(mapInt(values, "capture_interval_s", s.IntervalS), 5, 3600)
	s.OnChangeOnly = mapBool(values, "capture_on_change_only", s.OnChangeOnly)
	s.ChangeThreshold = clampInt(mapInt(values, "capture_change_threshold", s.ChangeThreshold), 1, 64)
	s.JPEGQuality = clampInt(mapInt(values, "jpeg_quality", s.JPEGQuality), MinJPEGQuality, MaxJPEGQuality)
	s.MaxWidth = clampInt(mapInt(values, "max_width", s.MaxWidth), MinMaxWidth, MaxMaxWidth)
	return s
}

func mapBool(values map[string]any, key string, def bool) bool {
	value, ok := values[key]
	if !ok || value == nil {
		return def
	}
	switch v := value.(type) {
	case bool:
		return v
	case float64:
		return v != 0
	case int:
		return v != 0
	case int64:
		return v != 0
	case string:
		switch v {
		case "1", "true", "TRUE", "True", "yes", "on":
			return true
		case "0", "false", "FALSE", "False", "no", "off":
			return false
		}
	}
	return def
}

func mapInt(values map[string]any, key string, def int) int {
	value, ok := values[key]
	if !ok || value == nil {
		return def
	}
	switch v := value.(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	case string:
		var parsed int
		if _, err := fmt.Sscanf(v, "%d", &parsed); err == nil {
			return parsed
		}
	}
	return def
}

func clampInt(value, minimum, maximum int) int {
	if value < minimum {
		return minimum
	}
	if value > maximum {
		return maximum
	}
	return value
}

// Frame 一帧待上传画面（与 Python CaptureFrame 字段对齐）。
type Frame struct {
	ID         string
	JPEG       []byte
	Width      int
	Height     int
	DeviceTSMS int64
	Score      int
	Kind       string
	Quality    int
	SessionID  int
	Backend    string
}

// Health 采集健康快照（heartbeat 的 state.capture 原样上报）。
type Health struct {
	State               string
	Reason              string
	LastFrameMS         int64
	LastError           string
	ConsecutiveFailures int
	Frames              int
	// 扩展字段（0.3.56 起）：会话/输入桌面/采集后端真实状态。
	SessionState string
	Desktop      string
	Backend      string
	SessionID    int
	Sessions     int
	Workers      []int
	ErrorKind    string
	AtMS         int64
}

// ToMap 转 heartbeat state.capture 字典。
func (h Health) ToMap() map[string]any {
	workers := make([]any, 0, len(h.Workers))
	for _, w := range h.Workers {
		workers = append(workers, w)
	}
	return map[string]any{
		"state":                h.State,
		"reason":               h.Reason,
		"last_frame_ms":        h.LastFrameMS,
		"last_error":           h.LastError,
		"consecutive_failures": h.ConsecutiveFailures,
		"frames":               h.Frames,
		"workers":              workers,
		"sessions":             h.Sessions,
		"session_state":        h.SessionState,
		"desktop":              h.Desktop,
		"backend":              h.Backend,
		"session_id":           h.SessionID,
		"error_kind":           h.ErrorKind,
		"at_ms":                h.AtMS,
	}
}

// Engine 采集引擎：策略 + 抓屏 + 指纹 + 健康。
type Engine struct {
	// opMu 串行化抓屏动作：周期采集与命令截图不能同时抓屏。
	opMu sync.Mutex

	mu              sync.Mutex
	settings        Settings
	grab            Grabber
	clock           func() int64
	onFrame         func(Frame)
	signature       []byte
	streak          int
	lastCheckMS     int64
	lastCaptureMS   int64
	lastFrameMS     int64
	controlActive   bool
	lastError       string
	failures        int
	backoffFailures int
	lastFailureMS   int64
	frames          int
	noSession       bool
	lastLoggedError string

	// 会话/桌面/后端状态（由 SetGrabMetaProvider + UpdateSessionInfo 维护）。
	grabMetaFn     func() CaptureMeta
	attemptMetaFn  func() CaptureMeta
	sessionState   string
	sessionDesktop string
	sessionBackend string
	sessionID      int
	sessions       int
	workers        []int
	errorKind      string
	lockedByPolicy bool
	// sessionEpoch 每次会话/桌面事件递增；frameEpoch 记录最近成功帧对应的代次。
	// 两者不等说明当前帧/元数据属于旧桌面，Health 不得据此报 ok。
	sessionEpoch uint64
	frameEpoch   uint64
}

// NewEngine 构建引擎；clock 为 nil 时用系统时钟（单测注入固定时钟）。
func NewEngine(grab Grabber, settings Settings, clock func() int64) *Engine {
	if clock == nil {
		clock = func() int64 { return time.Now().UnixMilli() }
	}
	return &Engine{settings: settings, grab: grab, clock: clock}
}

// SetOnFrame 设置帧产出回调（周期采集与命令截图产出帧后都会调用）。
func (e *Engine) SetOnFrame(fn func(Frame)) {
	e.mu.Lock()
	e.onFrame = fn
	e.mu.Unlock()
}

// Settings 当前设置快照。
func (e *Engine) Settings() Settings {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.settings
}

// UpdateSettings 应用新配置；关掉再打开采集时清空指纹，避免跨配置误判。
func (e *Engine) UpdateSettings(settings Settings) {
	e.mu.Lock()
	e.settings = settings
	if !settings.Enabled {
		e.signature = nil
	}
	e.mu.Unlock()
}

// SetControlActive 视频控制流期间暂停周期采集（两次抓屏会互相抢 CPU/带宽；
// 与 Python set_control_active 同语义）。命令触发的一次性截图不受影响。
func (e *Engine) SetControlActive(active bool) {
	e.mu.Lock()
	e.controlActive = active
	e.mu.Unlock()
}

// evaluateLocked 判断此刻该做什么（调用方持 mu）。
func (e *Engine) evaluateLocked(now int64) (string, string) {
	s := e.settings
	if !s.Enabled {
		return "skip", "disabled"
	}
	if e.controlActive {
		return "skip", "control_active"
	}
	// 失败退避在引擎内也兜一层：即使调用方没按 NextDueInMS 睡够，也不会
	// 以 500ms 节奏空转抓屏（与 Python worker 的退避语义一致）。
	if e.backoffFailures > 0 {
		idx := clampInt(e.backoffFailures-1, 0, len(FailureBackoffMS)-1)
		if now-e.lastFailureMS < int64(FailureBackoffMS[idx]) {
			return "skip", "backoff"
		}
	}
	if s.OnChangeOnly {
		if e.lastCaptureMS == 0 || now-e.lastCaptureMS >= int64(nextForcedIntervalS(e.streak))*1000 {
			return "capture", "forced"
		}
		if e.lastCheckMS == 0 || now-e.lastCheckMS >= int64(nextChangeIntervalS(e.streak))*1000 {
			return "check", "change_check"
		}
		return "skip", "waiting"
	}
	if e.lastCaptureMS == 0 || now-e.lastCaptureMS >= int64(s.IntervalS)*1000 {
		return "capture", "interval"
	}
	return "skip", "waiting"
}

func nextChangeIntervalS(streak int) int {
	idx := clampInt(streak, 0, len(ChangeIntervalsS)-1)
	return ChangeIntervalsS[idx]
}

func nextForcedIntervalS(streak int) int {
	idx := clampInt(streak, 0, len(ForcedIntervalsS)-1)
	return ForcedIntervalsS[idx]
}

// Poll 周期采集入口：按策略决定抓/不抓，返回要上传的帧或 nil。
func (e *Engine) Poll(nowMS int64) *Frame {
	e.opMu.Lock()
	defer e.opMu.Unlock()

	e.mu.Lock()
	action, _ := e.evaluateLocked(nowMS)
	settings := e.settings
	e.mu.Unlock()
	if action == "skip" {
		return nil
	}
	if e.grab == nil {
		e.mu.Lock()
		e.markFailureLocked(nowMS, errors.New("采集实现未配置"))
		e.mu.Unlock()
		return nil
	}
	jpegData, width, height, err := e.grab(settings.JPEGQuality, settings.MaxWidth)
	if err != nil {
		e.mu.Lock()
		e.markFailureLocked(nowMS, err)
		e.mu.Unlock()
		return nil
	}
	sig, err := signatureOf(jpegData)
	if err != nil {
		e.mu.Lock()
		e.markFailureLocked(nowMS, fmt.Errorf("生成变化指纹失败: %w", err))
		e.mu.Unlock()
		return nil
	}
	e.mu.Lock()
	score := signatureDiff(e.signature, sig)
	e.signature = sig
	if action == "check" && !isChanged(score, settings.ChangeThreshold) {
		e.lastCheckMS = nowMS
		e.streak++
		e.markGrabOKLocked()
		e.mu.Unlock()
		return nil
	}
	changed := isChanged(score, settings.ChangeThreshold)
	e.lastCheckMS = nowMS
	e.lastCaptureMS = nowMS
	if changed {
		e.streak = 0
	} else {
		e.streak++
	}
	frame := e.markFrameLocked(nowMS, jpegData, width, height, score, "screen", settings.JPEGQuality)
	cb := e.onFrame
	e.mu.Unlock()
	if cb != nil {
		cb(frame)
	}
	return &frame
}

// CaptureNow 命令触发的一次性截图（screenshot/collect_now）：总是出帧。
func (e *Engine) CaptureNow(nowMS int64) (*Frame, error) {
	e.opMu.Lock()
	defer e.opMu.Unlock()

	e.mu.Lock()
	settings := e.settings
	e.mu.Unlock()
	if e.grab == nil {
		return nil, errors.New("采集实现未配置")
	}
	jpegData, width, height, err := e.grab(settings.JPEGQuality, settings.MaxWidth)
	if err != nil {
		e.mu.Lock()
		e.markFailureLocked(nowMS, err)
		e.mu.Unlock()
		return nil, err
	}
	sig, err := signatureOf(jpegData)
	if err != nil {
		werr := fmt.Errorf("编码帧失败: %w", err)
		e.mu.Lock()
		e.markFailureLocked(nowMS, werr)
		e.mu.Unlock()
		return nil, werr
	}
	e.mu.Lock()
	score := signatureDiff(e.signature, sig)
	e.signature = sig
	e.lastCheckMS = nowMS
	e.lastCaptureMS = nowMS
	e.streak = 0
	frame := e.markFrameLocked(nowMS, jpegData, width, height, score, "screen", settings.JPEGQuality)
	cb := e.onFrame
	e.mu.Unlock()
	if cb != nil {
		cb(frame)
	}
	return &frame, nil
}

// SetGrabMetaProvider 注入最近一次抓屏 helper 的真实元数据来源（后端/桌面/会话状态）。
func (e *Engine) SetGrabMetaProvider(fn func() CaptureMeta) {
	e.mu.Lock()
	e.grabMetaFn = fn
	e.mu.Unlock()
}

// SetGrabAttemptMetaProvider 注入最近一次抓屏尝试（含失败）的元数据来源，
// 用于失败原因分类（例如 BitBlt 失败时判断是否处于 Winlogon 安全桌面）。
func (e *Engine) SetGrabAttemptMetaProvider(fn func() CaptureMeta) {
	e.mu.Lock()
	e.attemptMetaFn = fn
	e.mu.Unlock()
}

// UpdateSessionInfo 由会话监听/周期探测更新当前会话数、worker 列表和兜底会话状态。
func (e *Engine) UpdateSessionInfo(sessionState, desktop string, sessionID, sessions int, workers []int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.sessionState = sessionState
	e.sessionDesktop = desktop
	e.sessionID = sessionID
	e.sessions = sessions
	if workers == nil {
		e.workers = nil
	} else {
		e.workers = append([]int(nil), workers...)
	}
}

// UpdateControlMetaState 只更新会话/桌面状态字段，保留已有的会话数量统计。
func (e *Engine) UpdateControlMetaState(sessionState, desktop string, sessionID int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.sessionState = sessionState
	if desktop != "" {
		e.sessionDesktop = desktop
	}
	if sessionID != 0 {
		e.sessionID = sessionID
	}
}

// HandleSessionEvent 会话锁屏/解锁/登录/注销/连接事件入口：清指纹与静止计时，
// 让下一轮 Poll 立即重抓；解锁/登录/连接同时清退避与失败计数，实现秒级恢复。
func (e *Engine) HandleSessionEvent(evType string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.sessionEpoch++
	e.signature = nil
	e.streak = 0
	e.lastCaptureMS = 0
	e.lastCheckMS = 0
	e.backoffFailures = 0
	e.lastFailureMS = 0
	switch evType {
	case "unlock", "logon", "connect", "remote_connect":
		e.failures = 0
		e.noSession = false
		e.lockedByPolicy = false
		e.errorKind = ErrKindNone
	}
}

// Health 当前健康快照。
func (e *Engine) Health() Health {
	e.mu.Lock()
	health := Health{
		LastFrameMS:         e.lastFrameMS,
		LastError:           e.lastError,
		ConsecutiveFailures: e.failures,
		Frames:              e.frames,
		AtMS:                e.clock(),
		SessionState:        e.sessionState,
		Desktop:             e.sessionDesktop,
		SessionID:           e.sessionID,
		Sessions:            e.sessions,
		Workers:             append([]int(nil), e.workers...),
		ErrorKind:           e.errorKind,
	}
	grabMetaFn := e.grabMetaFn
	attemptMetaFn := e.attemptMetaFn
	controlActive := e.controlActive
	failures := e.failures
	stale := e.frameEpoch != e.sessionEpoch
	e.mu.Unlock()

	// helper 在会话内通过 OpenInputDesktop 拿到的桌面/后端是地面真值，优先采用。
	// 失败时用最近一次尝试的元数据（含失败），正常时用最近成功帧元数据；
	// 会话切换后到新帧产出前（stale）不沿用旧元数据，避免锁屏/解锁瞬间闪回旧状态。
	applyMeta := func(m CaptureMeta) {
		if m.Desktop != "" {
			health.Desktop = m.Desktop
		}
		if m.SessionState != "" {
			health.SessionState = m.SessionState
		}
		if m.Backend != "" {
			health.Backend = m.Backend
		}
		if m.SessionID != 0 {
			health.SessionID = int(m.SessionID)
		}
	}
	switch {
	case controlActive:
		if grabMetaFn != nil {
			applyMeta(grabMetaFn())
		}
	case failures > 0:
		if attemptMetaFn != nil {
			applyMeta(attemptMetaFn())
		} else if grabMetaFn != nil {
			applyMeta(grabMetaFn())
		}
	case !stale && grabMetaFn != nil:
		applyMeta(grabMetaFn())
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	switch {
	case !e.settings.Enabled:
		health.State = "disabled"
		health.Reason = "采集已关闭"
	case e.controlActive:
		// 实时控制流期间周期采屏暂停，但 helper 上报的桌面/锁屏状态仍然有效。
		health.State = "paused"
		if health.SessionState != "" {
			health.Reason = "实时控制进行中（" + sessionStateLabel(health.SessionState) + "）"
		} else {
			health.Reason = "实时控制进行中，周期采集暂停"
		}
	case e.failures > 0:
		switch {
		case e.noSession:
			health.State = "no_session"
			health.Reason = e.lastError
			if health.Reason == "" {
				health.Reason = "当前没有可采集的交互式桌面会话（设备仍在线，可执行远程命令）"
			}
			if health.SessionState == "" {
				health.SessionState = "NO_SESSION"
			}
		case e.lockedByPolicy:
			health.State = "locked"
			health.Reason = e.lastError
			if health.Reason == "" {
				health.Reason = "桌面已锁屏，且锁屏画面采集已在设备设置中关闭"
			}
		default:
			health.State = "blocked"
			health.Reason = e.lastError
			if health.Reason == "" {
				health.Reason = "采集持续失败"
			}
		}
	case e.lastFrameMS == 0:
		health.State = "starting"
		health.Reason = "尚未产出首帧"
	case e.frameEpoch != e.sessionEpoch:
		// 会话/桌面刚变化：旧帧属于旧桌面，等下一帧确认前保持 starting，
		// 既不误报 ok，也不触发服务端把 control 能力位关掉。
		health.State = "starting"
		health.Reason = "桌面状态变化，等待新帧确认"
	default:
		health.State = "ok"
		health.Reason = ""
	}
	return health
}

func sessionStateLabel(s string) string {
	switch s {
	case "LOCKED":
		return "桌面已锁屏，正在采集锁屏画面"
	case "LOGON_UI":
		return "系统登录界面画面"
	case "SECURE_DESKTOP":
		return "安全桌面提示"
	case "ACTIVE":
		return "用户桌面正常"
	default:
		return s
	}
}

// NextDueInMS 距离下一次需要动作还有多少毫秒（含失败退避）。
func (e *Engine) NextDueInMS(nowMS int64) int64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	s := e.settings
	if !s.Enabled || e.controlActive {
		return 60000
	}
	var due int64
	if e.lastCaptureMS == 0 {
		// 尚未成功出过帧：下一下降沿就是现在（真实墙钟下 lastCapture=0 的
		// 算术结果也是 0，显式写出来同时兼容单测的合成时钟）。
		due = 0
	} else if s.OnChangeOnly {
		nextForced := e.lastCaptureMS + int64(nextForcedIntervalS(e.streak))*1000
		nextCheck := e.lastCheckMS + int64(nextChangeIntervalS(e.streak))*1000
		next := nextForced
		if nextCheck < next {
			next = nextCheck
		}
		due = next - nowMS
	} else {
		due = e.lastCaptureMS + int64(s.IntervalS)*1000 - nowMS
	}
	if due < 0 {
		due = 0
	}
	if e.backoffFailures > 0 {
		idx := clampInt(e.backoffFailures-1, 0, len(FailureBackoffMS)-1)
		remaining := int64(FailureBackoffMS[idx]) - (nowMS - e.lastFailureMS)
		if remaining < 0 {
			remaining = 0
		}
		if remaining > due {
			due = remaining
		}
	}
	return due
}

func (e *Engine) markGrabOKLocked() {
	e.failures = 0
	e.backoffFailures = 0
	e.lastError = ""
	e.noSession = false
	e.lockedByPolicy = false
	e.errorKind = ErrKindNone
}

func (e *Engine) markFrameLocked(nowMS int64, jpegData []byte, width, height, score int, kind string, quality int) Frame {
	e.markGrabOKLocked()
	e.lastFrameMS = nowMS
	e.frameEpoch = e.sessionEpoch
	e.frames++
	frame := Frame{
		ID:         newFrameID(),
		JPEG:       jpegData,
		Width:      width,
		Height:     height,
		DeviceTSMS: nowMS,
		Score:      score,
		Kind:       kind,
		Quality:    quality,
		SessionID:  e.sessionID,
	}
	if e.grabMetaFn != nil {
		m := e.grabMetaFn()
		if m.SessionID != 0 {
			frame.SessionID = int(m.SessionID)
			e.sessionID = int(m.SessionID)
		}
		if m.Backend != "" {
			frame.Backend = m.Backend
		}
	}
	return frame
}

func (e *Engine) markFailureLocked(nowMS int64, err error) {
	e.failures++
	e.lastError = err.Error()
	e.noSession = errors.Is(err, ErrNoSession)
	e.lockedByPolicy = errors.Is(err, ErrSecureDesktopDisabled)
	if e.noSession {
		e.errorKind = ErrKindNoSession
	} else if e.lockedByPolicy {
		e.errorKind = ErrKindDisabledByPolicy
	} else {
		desktop := e.sessionDesktop
		metaFn := e.attemptMetaFn
		if metaFn == nil {
			metaFn = e.grabMetaFn
		}
		if metaFn != nil {
			if m := metaFn(); m.Desktop != "" {
				desktop = m.Desktop
			}
		}
		e.errorKind = ClassifyCaptureErrorKind(err, desktop)
	}
	e.backoffFailures++
	e.lastFailureMS = nowMS
}

// —— 纯函数（可单测） ————————————————————————————————————————————————

func isChanged(score, threshold int) bool {
	if threshold < 1 {
		threshold = 1
	}
	return score >= threshold
}

func signatureDiff(previous, current []byte) int {
	if previous == nil || len(current) == 0 || len(previous) != len(current) {
		return SignatureChanged
	}
	diffs := make([]int, len(current))
	var fullSum int
	for i := range current {
		d := int(current[i]) - int(previous[i])
		if d < 0 {
			d = -d
		}
		diffs[i] = d
		fullSum += d
	}
	sort.Sort(sort.Reverse(sort.IntSlice(diffs)))
	topK := SignatureTopK
	if topK > len(diffs) {
		topK = len(diffs)
	}
	topSum := 0
	for i := 0; i < topK; i++ {
		topSum += diffs[i]
	}
	fullAvg := float64(fullSum) / float64(len(diffs))
	topAvg := float64(topSum) / float64(topK)
	if topAvg > fullAvg {
		return int(topAvg)
	}
	return int(fullAvg)
}

// signatureOf JPEG 解码 → 64×36 灰度指纹（双线性采样）。
func signatureOf(jpegData []byte) ([]byte, error) {
	img, err := jpeg.Decode(bytes.NewReader(jpegData))
	if err != nil {
		return nil, err
	}
	bounds := img.Bounds()
	width, height := bounds.Dx(), bounds.Dy()
	if width <= 0 || height <= 0 {
		return nil, errors.New("图像尺寸无效")
	}
	sig := make([]byte, SignatureWidth*SignatureHeight)
	grayAt := func(x, y int) float64 {
		if x < 0 {
			x = 0
		} else if x >= width {
			x = width - 1
		}
		if y < 0 {
			y = 0
		} else if y >= height {
			y = height - 1
		}
		gray := color.GrayModel.Convert(img.At(bounds.Min.X+x, bounds.Min.Y+y)).(color.Gray)
		return float64(gray.Y)
	}
	for y := 0; y < SignatureHeight; y++ {
		sy := (float64(y)+0.5)*float64(height)/float64(SignatureHeight) - 0.5
		y0 := int(math.Floor(sy))
		ty := sy - float64(y0)
		y1 := y0 + 1
		if y1 >= height {
			y1 = height - 1
		}
		for x := 0; x < SignatureWidth; x++ {
			sx := (float64(x)+0.5)*float64(width)/float64(SignatureWidth) - 0.5
			x0 := int(math.Floor(sx))
			tx := sx - float64(x0)
			x1 := x0 + 1
			if x1 >= width {
				x1 = width - 1
			}
			top := grayAt(x0, y0)*(1-tx) + grayAt(x1, y0)*tx
			bottom := grayAt(x0, y1)*(1-tx) + grayAt(x1, y1)*tx
			value := top*(1-ty) + bottom*ty
			if value < 0 {
				value = 0
			}
			if value > 255 {
				value = 255
			}
			sig[y*SignatureWidth+x] = byte(math.Round(value))
		}
	}
	return sig, nil
}

func newFrameID() string {
	var buf [16]byte
	_, _ = rand.Read(buf[:])
	buf[6] = (buf[6] & 0x0f) | 0x40
	buf[8] = (buf[8] & 0x3f) | 0x80
	encoded := hex.EncodeToString(buf[:])
	return fmt.Sprintf("%s-%s-%s-%s-%s", encoded[0:8], encoded[8:12], encoded[12:16], encoded[16:20], encoded[20:32])
}
