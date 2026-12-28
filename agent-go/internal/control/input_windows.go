// Windows 输入注入（agent/observatory_agent/tasks/input.py 的 Go 对齐）。
//
// 关键语义与 Python 版一致：
//   - SendInput 坐标按虚拟桌面（多屏并集，原点可能为负）换算到 0..65535；
//   - 支持 normalized(0..1)、norm(0..10000) 与原始像素三种坐标约定；
//   - 触控板模式 relative=true 发相对鼠标增量；
//   - InputState 记录按下的键/鼠标按钮，控制结束/失联/租约到期统一释放，
//     避免远端 Ctrl/鼠标左键卡住。
package control

import (
	"encoding/json"
	"log"
	"math"
	"runtime"
	"strconv"
	"sync"
	"unicode/utf16"
	"unsafe"

	"github.com/H2O-ME/observatory/agent-go/internal/session"
	"golang.org/x/sys/windows"
)

const (
	smXVirtualScreen  = 76
	smYVirtualScreen  = 77
	smCxVirtualScreen = 78
	smCyVirtualScreen = 79
	smCxScreen        = 0
	smCyScreen        = 1

	inputMouse    = 0
	inputKeyboard = 1

	mouseMove        = 0x0001
	mouseLeftDown    = 0x0002
	mouseLeftUp      = 0x0004
	mouseRightDown   = 0x0008
	mouseRightUp     = 0x0010
	mouseMiddleDown  = 0x0020
	mouseMiddleUp    = 0x0040
	mouseWheel       = 0x0800
	mouseHWheel      = 0x1000
	mouseAbsolute    = 0x8000
	mouseVirtualDesk = 0x4000

	keyEventExtended = 0x0001
	keyEventUp       = 0x0002
	keyEventUnicode  = 0x0004

	wheelDelta    = 120
	maxInputBatch = 64
)

var (
	controlUser32        = windows.NewLazySystemDLL("user32.dll")
	procSendInput        = controlUser32.NewProc("SendInput")
	procGetSystemMetrics = controlUser32.NewProc("GetSystemMetrics")
)

type mouseInput struct {
	DX        int32
	DY        int32
	MouseData uint32
	Flags     uint32
	Time      uint32
	_         uint32
	ExtraInfo uintptr
}

type keybdInput struct {
	Vk        uint16
	Scan      uint16
	Flags     uint32
	Time      uint32
	_         uint32
	ExtraInfo uintptr
}

// inputUnion 保持与 Win32 INPUT 一致的 8 字节对齐/32 字节联合体大小。
type inputUnion struct {
	Data [4]uint64
}

type winInput struct {
	Type uint32
	_    uint32
	U    inputUnion
}

var extendedKeys = map[uint32]bool{
	0x21: true, 0x22: true, 0x23: true, 0x24: true, 0x25: true, 0x26: true, 0x27: true, 0x28: true,
	0x2D: true, 0x2E: true, 0x5B: true, 0x5C: true, 0x5D: true, 0x6F: true, 0x90: true, 0x91: true,
	0xA3: true, 0xA5: true,
}

var buttonFlags = map[int][2]uint32{
	1: {mouseLeftDown, mouseLeftUp},
	2: {mouseRightDown, mouseRightUp},
	3: {mouseMiddleDown, mouseMiddleUp},
}

type virtualDesktop struct {
	Left, Top, Width, Height int
}

func readVirtualDesktop() virtualDesktop {
	width := int(getSystemMetrics(smCxVirtualScreen))
	height := int(getSystemMetrics(smCyVirtualScreen))
	left := int(getSystemMetrics(smXVirtualScreen))
	top := int(getSystemMetrics(smYVirtualScreen))
	if width <= 0 || height <= 0 {
		width = int(getSystemMetrics(smCxScreen))
		height = int(getSystemMetrics(smCyScreen))
		left, top = 0, 0
		if width <= 0 {
			width = 1
		}
		if height <= 0 {
			height = 1
		}
	}
	return virtualDesktop{Left: left, Top: top, Width: width, Height: height}
}

func getSystemMetrics(index int) int32 {
	r, _, _ := procGetSystemMetrics.Call(uintptr(index))
	return int32(r)
}

func clampUnit(value float64) (float64, bool) {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, false
	}
	if value < 0 {
		return 0, true
	}
	if value > 1 {
		return 1, true
	}
	return value, true
}

func normalizedToVirtual(nx, ny float64, d virtualDesktop) (int, int, bool) {
	cx, ok := clampUnit(nx)
	if !ok {
		return 0, 0, false
	}
	cy, ok := clampUnit(ny)
	if !ok {
		return 0, 0, false
	}
	x := cx * float64(d.Width-1)
	y := cy * float64(d.Height-1)
	return d.Left + int(math.Round(x)), d.Top + int(math.Round(y)), true
}

func normalized10000ToVirtual(nx, ny float64, d virtualDesktop) (int, int, bool) {
	return normalizedToVirtual(nx/10000.0, ny/10000.0, d)
}

func virtualToAbsolute(x, y int, d virtualDesktop) (int, int) {
	absoluteX := 0
	if d.Width > 1 {
		clamped := x
		if clamped < d.Left {
			clamped = d.Left
		}
		if clamped > d.Left+d.Width-1 {
			clamped = d.Left + d.Width - 1
		}
		absoluteX = int(math.Round(float64(clamped-d.Left) * 65535.0 / float64(d.Width-1)))
	}
	absoluteY := 0
	if d.Height > 1 {
		clamped := y
		if clamped < d.Top {
			clamped = d.Top
		}
		if clamped > d.Top+d.Height-1 {
			clamped = d.Top + d.Height - 1
		}
		absoluteY = int(math.Round(float64(clamped-d.Top) * 65535.0 / float64(d.Height-1)))
	}
	if absoluteX < 0 {
		absoluteX = 0
	} else if absoluteX > 65535 {
		absoluteX = 65535
	}
	if absoluteY < 0 {
		absoluteY = 0
	} else if absoluteY > 65535 {
		absoluteY = 65535
	}
	return absoluteX, absoluteY
}

func textToUTF16Units(text string) []uint16 {
	if text == "" {
		return nil
	}
	return utf16.Encode([]rune(text))
}

func eventTarget(ev map[string]any, d virtualDesktop) (int, int, bool) {
	x := toFloat(ev["x"])
	y := toFloat(ev["y"])
	if toBool(ev["normalized"]) {
		return normalizedToVirtual(x, y, d)
	}
	if toBool(ev["norm"]) {
		return normalized10000ToVirtual(x, y, d)
	}
	return int(math.Round(x)), int(math.Round(y)), true
}

func newMouseInput(flags uint32, dx, dy, data int32) winInput {
	var in winInput
	in.Type = inputMouse
	mi := (*mouseInput)(unsafe.Pointer(&in.U))
	*mi = mouseInput{DX: dx, DY: dy, MouseData: uint32(data), Flags: flags}
	return in
}

func newKeyInput(vk uint32, down bool, scan uint16, unicode bool) winInput {
	var in winInput
	in.Type = inputKeyboard
	flags := uint32(0)
	if unicode {
		flags |= keyEventUnicode
	} else if extendedKeys[vk] {
		flags |= keyEventExtended
	}
	if !down {
		flags |= keyEventUp
	}
	ki := (*keybdInput)(unsafe.Pointer(&in.U))
	*ki = keybdInput{Vk: uint16(vk), Scan: scan, Flags: flags}
	return in
}

func sendInputs(inputs []winInput) bool {
	if len(inputs) == 0 {
		return false
	}
	// SendInput 注入目标是调用线程当前附加的输入桌面；锁定 OS 线程并跟随到
	// 当前输入桌面（Default / Winlogon 锁屏 / 登录界面 / UAC 安全桌面）。
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := session.AttachThreadToInputDesktop(); err != nil {
		log.Printf("附加输入桌面失败（沿用当前线程桌面重试）: %v", err)
	}
	for start := 0; start < len(inputs); start += maxInputBatch {
		end := start + maxInputBatch
		if end > len(inputs) {
			end = len(inputs)
		}
		batch := inputs[start:end]
		sent, _, _ := procSendInput.Call(
			uintptr(len(batch)),
			uintptr(unsafe.Pointer(&batch[0])),
			unsafe.Sizeof(winInput{}),
		)
		if int(sent) != len(batch) {
			log.Printf("SendInput sent %d/%d events", sent, len(batch))
			return false
		}
	}
	return true
}

type senderFunc func([]winInput) bool

// InputState 已按下键/鼠标按钮账本；控制结束统一释放。
type InputState struct {
	mu      sync.Mutex
	keys    map[uint32]bool
	buttons map[int]bool
	sender  senderFunc
}

// NewInputState 构建账本（默认走真实 SendInput；单测可替换 sender）。
func NewInputState() *InputState {
	return &InputState{
		keys:    map[uint32]bool{},
		buttons: map[int]bool{},
		sender:  sendInputs,
	}
}

func (s *InputState) send(inputs []winInput) bool {
	sender := s.sender
	if sender == nil {
		sender = sendInputs
	}
	return sender(inputs)
}

// ReleaseAll 抬起所有按住的键与鼠标按钮；失败保留记录供下次清理重试。
func (s *InputState) ReleaseAll() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	released := 0
	remainingKeys := map[uint32]bool{}
	remainingButtons := map[int]bool{}
	for vk := range s.keys {
		if s.send([]winInput{newKeyInput(vk, false, 0, false)}) {
			released++
		} else {
			remainingKeys[vk] = true
		}
	}
	for button := range s.buttons {
		flags, ok := buttonFlags[button]
		if ok && s.send([]winInput{newMouseInput(flags[1], 0, 0, 0)}) {
			released++
		} else {
			remainingButtons[button] = true
		}
	}
	s.keys = remainingKeys
	s.buttons = remainingButtons
	return released
}

// PendingCount 当前按住数量（诊断/测试）。
func (s *InputState) PendingCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.keys) + len(s.buttons)
}

// HandleEvent 执行一条控制台输入事件。
func (s *InputState) HandleEvent(ev map[string]any) bool {
	if ev == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	kind := toString(ev["kind"])
	switch kind {
	case "mouse":
		if toBool(ev["relative"]) {
			dx := int(math.Round(toFloat(ev["dx"])))
			dy := int(math.Round(toFloat(ev["dy"])))
			if dx != 0 || dy != 0 {
				if !s.send([]winInput{newMouseInput(mouseMove, int32(dx), int32(dy), 0)}) {
					return false
				}
			}
		} else {
			desktop := readVirtualDesktop()
			x, y, ok := eventTarget(ev, desktop)
			if !ok {
				return false
			}
			ax, ay := virtualToAbsolute(x, y, desktop)
			flags := uint32(mouseMove | mouseAbsolute | mouseVirtualDesk)
			if !s.send([]winInput{newMouseInput(flags, int32(ax), int32(ay), 0)}) {
				return false
			}
		}
		action := toString(ev["action"])
		if action == "" {
			action = "move"
		}
		if action == "move" {
			return true
		}
		button := toInt(ev["button"])
		if button == 0 {
			button = 1
		}
		flags, ok := buttonFlags[button]
		if !ok {
			log.Printf("unsupported mouse button: %d", button)
			return false
		}
		switch action {
		case "click":
			pressed := s.send([]winInput{newMouseInput(flags[0], 0, 0, 0)})
			if pressed {
				s.buttons[button] = true
			}
			released := s.send([]winInput{newMouseInput(flags[1], 0, 0, 0)})
			if released {
				delete(s.buttons, button)
			}
			return pressed && released
		case "down":
			if !s.send([]winInput{newMouseInput(flags[0], 0, 0, 0)}) {
				return false
			}
			s.buttons[button] = true
			return true
		case "up":
			if !s.send([]winInput{newMouseInput(flags[1], 0, 0, 0)}) {
				return false
			}
			delete(s.buttons, button)
			return true
		}
		log.Printf("unsupported mouse action: %s", action)
		return false
	case "wheel":
		delta := toInt(ev["delta"])
		flag := uint32(mouseWheel)
		if toBool(ev["horizontal"]) {
			flag = mouseHWheel
		}
		return s.send([]winInput{newMouseInput(flag, 0, 0, int32(delta*wheelDelta))})
	case "key":
		code := uint32(toInt(ev["code"]))
		if code == 0 {
			return false
		}
		down := true
		if raw, ok := ev["down"]; ok {
			down = toBool(raw)
		}
		if !s.send([]winInput{newKeyInput(code, down, 0, false)}) {
			return false
		}
		if down {
			s.keys[code] = true
		} else {
			delete(s.keys, code)
		}
		return true
	case "text":
		text := toString(ev["text"])
		if text == "" {
			return false
		}
		var events []winInput
		if toBool(ev["vk"]) || isSecureInputDesktop() {
			// Winlogon/锁屏密码框不接受 Unicode 注入：显式 vk 或安全桌面自动转 VK。
			events = textToKeyInputs(text, s.keys[vkShift])
		} else {
			units := textToUTF16Units(text)
			if len(units) == 0 {
				return false
			}
			events = make([]winInput, 0, len(units)*2)
			for _, unit := range units {
				events = append(events, newKeyInput(0, true, unit, true))
				events = append(events, newKeyInput(0, false, unit, true))
			}
		}
		if len(events) == 0 {
			return false
		}
		for start := 0; start < len(events); start += maxInputBatch {
			end := start + maxInputBatch
			if end > len(events) {
				end = len(events)
			}
			if !s.send(events[start:end]) {
				return false
			}
		}
		return true
	}
	log.Printf("unsupported input event kind: %v", ev["kind"])
	return false
}

// —— 容错类型转换（json.Unmarshal 数字统一为 float64） ————————————————

func toFloat(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case float32:
		return float64(n)
	case int:
		return float64(n)
	case int64:
		return float64(n)
	case json.Number:
		f, _ := n.Float64()
		return f
	case string:
		if f, err := strconv.ParseFloat(n, 64); err == nil {
			return f
		}
	}
	return 0
}

func toInt(v any) int {
	return int(math.Round(toFloat(v)))
}

func toBool(v any) bool {
	switch b := v.(type) {
	case bool:
		return b
	case float64:
		return b != 0
	case int:
		return b != 0
	case string:
		return b == "1" || b == "true" || b == "TRUE" || b == "True" || b == "yes" || b == "on"
	}
	return false
}

func toString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}
