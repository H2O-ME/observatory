package control

import (
	"math"
	"strings"
	"testing"
	"unsafe"
)

func TestWinInputLayoutMatchesWindowsABI(t *testing.T) {
	if unsafe.Sizeof(winInput{}) != 40 {
		t.Fatalf("winInput 大小应为 40，实际 %d", unsafe.Sizeof(winInput{}))
	}
	if unsafe.Sizeof(mouseInput{}) != 32 {
		t.Fatalf("mouseInput 大小应为 32，实际 %d", unsafe.Sizeof(mouseInput{}))
	}
	if unsafe.Sizeof(keybdInput{}) != 24 {
		t.Fatalf("keybdInput 大小应为 24，实际 %d", unsafe.Sizeof(keybdInput{}))
	}
}

func TestNormalizedCoordinatesMultiMonitor(t *testing.T) {
	desktop := virtualDesktop{Left: -1920, Top: 0, Width: 3840, Height: 1080}
	x, y, ok := normalizedToVirtual(0, 0, desktop)
	if !ok || x != -1920 || y != 0 {
		t.Fatalf("左上角映射不符: (%d,%d) ok=%v", x, y, ok)
	}
	x, y, ok = normalizedToVirtual(1, 1, desktop)
	if !ok || x != 1919 || y != 1079 {
		t.Fatalf("右下角映射不符: (%d,%d) ok=%v", x, y, ok)
	}
	// 超出 [0,1] 被夹紧。
	x, y, ok = normalizedToVirtual(-1, 2, desktop)
	if !ok || x != -1920 || y != 1079 {
		t.Fatalf("越界钳制不符: (%d,%d)", x, y)
	}
	if _, _, ok := normalizedToVirtual(math.NaN(), 0.5, desktop); ok {
		t.Fatal("NaN 坐标应失败")
	}

	ax, ay := virtualToAbsolute(-1920, 0, desktop)
	if ax != 0 || ay != 0 {
		t.Fatalf("虚拟桌面原点绝对坐标应为 0,0: (%d,%d)", ax, ay)
	}
	ax, ay = virtualToAbsolute(1919, 1079, desktop)
	if ax != 65535 || ay != 65535 {
		t.Fatalf("虚拟桌面右下角绝对坐标应为 65535,65535: (%d,%d)", ax, ay)
	}
	ax, ay = virtualToAbsolute(100000, -100000, desktop)
	if ax != 65535 || ay != 0 {
		t.Fatalf("绝对坐标应钳制: (%d,%d)", ax, ay)
	}
}

func TestEventTargetConventions(t *testing.T) {
	desktop := virtualDesktop{Left: 0, Top: 0, Width: 1920, Height: 1080}
	x, y, ok := eventTarget(map[string]any{"x": float64(5000), "y": float64(5000), "norm": true}, desktop)
	if !ok || x != 960 || y != 540 {
		t.Fatalf("norm 坐标换算不符: (%d,%d)", x, y)
	}
	x, y, ok = eventTarget(map[string]any{"x": float64(0.25), "y": float64(0.75), "normalized": true}, desktop)
	if !ok || x != 480 || y != 809 {
		t.Fatalf("normalized 坐标换算不符: (%d,%d)", x, y)
	}
	x, y, ok = eventTarget(map[string]any{"x": float64(123), "y": float64(456)}, desktop)
	if !ok || x != 123 || y != 456 {
		t.Fatalf("像素坐标换算不符: (%d,%d)", x, y)
	}
}

func TestTextToUTF16UnitsIncludesSurrogatePairs(t *testing.T) {
	units := textToUTF16Units("A😀")
	if len(units) != 3 || units[0] != 0x41 || units[1] != 0xD83D || units[2] != 0xDE00 {
		t.Fatalf("UTF-16 编码不符: %#v", units)
	}
	if got := textToUTF16Units(""); got != nil {
		t.Fatalf("空文本应为 nil: %#v", got)
	}
}

func TestInputStateLedgerAndReleaseAll(t *testing.T) {
	state := NewInputState()
	var sent []winInput
	state.sender = func(inputs []winInput) bool {
		sent = append(sent, inputs...)
		return true
	}
	if !state.HandleEvent(map[string]any{"kind": "key", "code": float64(0x11), "down": true}) {
		t.Fatal("key down 失败")
	}
	if !state.HandleEvent(map[string]any{
		"kind": "mouse", "action": "down", "button": float64(1),
		"x": float64(10), "y": float64(20),
	}) {
		t.Fatal("mouse down 失败")
	}
	if state.PendingCount() != 2 {
		t.Fatalf("按住账本应为 2，实际 %d", state.PendingCount())
	}
	sent = sent[:0]
	if released := state.ReleaseAll(); released != 2 || state.PendingCount() != 0 {
		t.Fatalf("ReleaseAll 结果不符: released=%d pending=%d", released, state.PendingCount())
	}
	if len(sent) != 2 {
		t.Fatalf("应发送 2 个抬起事件，实际 %d", len(sent))
	}
	// key up 标记与 mouse left up 标记检查。
	if sent[0].Type != inputKeyboard || sent[1].Type != inputMouse {
		t.Fatalf("释放事件类型不符: %+v", sent)
	}
	// key up 的 flags 包含 KEYEVENTF_KEYUP。
	ki := (*keybdInput)(unsafe.Pointer(&sent[0].U))
	if ki.Flags&keyEventUp == 0 || uint32(ki.Vk) != 0x11 {
		t.Fatalf("key up 字段不符: %+v", *ki)
	}
	mi := (*mouseInput)(unsafe.Pointer(&sent[1].U))
	if mi.Flags != mouseLeftUp {
		t.Fatalf("mouse up flags 不符: %#x", mi.Flags)
	}
}

func TestInputStateReleaseFailureKeepsLedger(t *testing.T) {
	state := NewInputState()
	state.keys[0x41] = true
	calls := 0
	state.sender = func(inputs []winInput) bool {
		calls++
		return false
	}
	if released := state.ReleaseAll(); released != 0 || state.PendingCount() != 1 || calls != 1 {
		t.Fatalf("释放失败应保留账本: released=%d pending=%d calls=%d", released, state.PendingCount(), calls)
	}
}

func TestReleaseAllWithRetryRetriesUntilCleared(t *testing.T) {
	state := NewInputState()
	state.keys[0x41] = true
	state.buttons[1] = true
	failures := 2
	calls := 0
	state.sender = func(inputs []winInput) bool {
		calls++
		if failures > 0 {
			failures--
			return false
		}
		return true
	}
	releaseAllWithRetry(state, 3)
	if state.PendingCount() != 0 {
		t.Fatalf("重试后应全部释放，仍有 %d 个按下", state.PendingCount())
	}
	if calls != 4 { // 第 1/2 次失败（每次两个键各调一次 sender），第 3 次成功
		t.Fatalf("sender 调用次数异常: %d", calls)
	}
}

func TestHandleUnsupportedEventLogsNotPanics(t *testing.T) {
	state := NewInputState()
	state.sender = func(inputs []winInput) bool { return true }
	if state.HandleEvent(map[string]any{"kind": "nope"}) {
		t.Fatal("未知事件应返回 false")
	}
	if state.HandleEvent(nil) {
		t.Fatal("nil 事件应返回 false")
	}
	if !strings.Contains("mouse/key/wheel/text", "mouse") {
		t.Fatal("sanity")
	}
}
