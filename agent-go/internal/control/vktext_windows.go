package control

import (
	"strings"
	"unicode/utf16"

	"github.com/H2O-ME/observatory/agent-go/internal/session"
)

const vkShift = 0x10

// asciiKeySpec 返回 US 布局下 ASCII 可打印字符对应的虚拟键码与是否需要 Shift。
// Winlogon/锁屏密码框不接受 KEYEVENTF_UNICODE 文本注入，必须发送真实 VK 按键；
// 非 ASCII 或不可打印字符返回 ok=false，由调用方回退 Unicode 注入。
func asciiKeySpec(ch rune) (vk uint32, shift bool, ok bool) {
	switch {
	case ch >= 'a' && ch <= 'z':
		return uint32(ch-'a') + 'A', false, true
	case ch >= 'A' && ch <= 'Z':
		return uint32(ch), true, true
	case ch >= '0' && ch <= '9':
		return uint32(ch), false, true
	}
	switch ch {
	case ' ':
		return 0x20, false, true
	case '\t':
		return 0x09, false, true
	case '\n', '\r':
		return 0x0D, false, true
	case '`':
		return 0xC0, false, true
	case '~':
		return 0xC0, true, true
	case '-':
		return 0xBD, false, true
	case '_':
		return 0xBD, true, true
	case '=':
		return 0xBB, false, true
	case '+':
		return 0xBB, true, true
	case '[':
		return 0xDB, false, true
	case '{':
		return 0xDB, true, true
	case ']':
		return 0xDD, false, true
	case '}':
		return 0xDD, true, true
	case '\\':
		return 0xDC, false, true
	case '|':
		return 0xDC, true, true
	case ';':
		return 0xBA, false, true
	case ':':
		return 0xBA, true, true
	case '\'':
		return 0xDE, false, true
	case '"':
		return 0xDE, true, true
	case ',':
		return 0xBC, false, true
	case '<':
		return 0xBC, true, true
	case '.':
		return 0xBE, false, true
	case '>':
		return 0xBE, true, true
	case '/':
		return 0xBF, false, true
	case '?':
		return 0xBF, true, true
	case '!':
		return 0x31, true, true
	case '@':
		return 0x32, true, true
	case '#':
		return 0x33, true, true
	case '$':
		return 0x34, true, true
	case '%':
		return 0x35, true, true
	case '^':
		return 0x36, true, true
	case '&':
		return 0x37, true, true
	case '*':
		return 0x38, true, true
	case '(':
		return 0x39, true, true
	case ')':
		return 0x30, true, true
	}
	return 0, false, false
}

// currentInputDesktopName 返回当前窗口站的输入桌面名（可在单测替换）。
// 空串表示无法判定，调用方按 Default 处理。
var currentInputDesktopName = func() string {
	name, h, err := session.OpenCurrentInputDesktop()
	if err != nil {
		return ""
	}
	session.CloseDesktopHandle(h)
	return strings.TrimSpace(name)
}

func isSecureInputDesktop() bool {
	name := currentInputDesktopName()
	return name != "" && !strings.EqualFold(name, "Default")
}

// textToKeyInputs 把文本转成 VK 按键序列。shiftHeld 表示调用方当前已按住
// Shift（InputState.keys 中的记录）；转换时只在需要时临时按下/抬起 Shift，
// 并在字符前后恢复调用方原有状态，避免污染按住的修饰键。
func textToKeyInputs(text string, shiftHeld bool) []winInput {
	if text == "" {
		return nil
	}
	events := make([]winInput, 0, len(text)*4)
	for _, r := range text {
		if vk, needShift, ok := asciiKeySpec(r); ok {
			switch {
			case shiftHeld && needShift:
				events = appendKeyPair(events, vk)
			case shiftHeld && !needShift:
				events = append(events, newKeyInput(vkShift, false, 0, false))
				events = appendKeyPair(events, vk)
				events = append(events, newKeyInput(vkShift, true, 0, false))
			case !shiftHeld && needShift:
				events = append(events, newKeyInput(vkShift, true, 0, false))
				events = appendKeyPair(events, vk)
				events = append(events, newKeyInput(vkShift, false, 0, false))
			default:
				events = appendKeyPair(events, vk)
			}
			continue
		}
		// 非 ASCII 字符回退 Unicode 注入（Winlogon 密码框可能不接受，但普通桌面可用）。
		for _, unit := range utf16.Encode([]rune{r}) {
			events = append(events, newKeyInput(0, true, unit, true))
			events = append(events, newKeyInput(0, false, unit, true))
		}
	}
	return events
}

func appendKeyPair(events []winInput, vk uint32) []winInput {
	return append(events,
		newKeyInput(vk, true, 0, false),
		newKeyInput(vk, false, 0, false),
	)
}
