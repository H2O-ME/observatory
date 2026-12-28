package control

import (
	"testing"
	"unsafe"
)

func keyVKAndFlags(in winInput) (uint32, uint32) {
	ki := (*keybdInput)(unsafe.Pointer(&in.U))
	return uint32(ki.Vk), ki.Flags
}

func TestAsciiKeySpecUSLayout(t *testing.T) {
	cases := []struct {
		ch     rune
		vk     uint32
		shift  bool
		wantOK bool
	}{
		{'a', 0x41, false, true},
		{'A', 0x41, true, true},
		{'0', 0x30, false, true},
		{'9', 0x39, false, true},
		{'!', 0x31, true, true},
		{'@', 0x32, true, true},
		{'_', 0xBD, true, true},
		{'-', 0xBD, false, true},
		{'?', 0xBF, true, true},
		{'/', 0xBF, false, true},
		{' ', 0x20, false, true},
		{'\n', 0x0D, false, true},
		{'中', 0, false, false},
	}
	for _, c := range cases {
		vk, shift, ok := asciiKeySpec(c.ch)
		if ok != c.wantOK || (ok && (vk != c.vk || shift != c.shift)) {
			t.Errorf("asciiKeySpec(%q) = (%#x,%v,%v), want (%#x,%v,%v)", c.ch, vk, shift, ok, c.vk, c.shift, c.wantOK)
		}
	}
}

func TestTextToKeyInputsShiftHandling(t *testing.T) {
	// 未按 Shift："A!" → Shift+A 与 Shift+1 两组。
	events := textToKeyInputs("A!", false)
	if len(events) != 8 {
		t.Fatalf("A! 应产生 8 个事件，实际 %d", len(events))
	}
	wantVK := []uint32{0x10, 0x41, 0x41, 0x10, 0x10, 0x31, 0x31, 0x10}
	wantUp := []bool{false, false, true, true, false, false, true, true}
	for i, ev := range events {
		vk, flags := keyVKAndFlags(ev)
		if vk != wantVK[i] || (flags&keyEventUp != 0) != wantUp[i] {
			t.Fatalf("事件 %d = vk=%#x flags=%#x, want vk=%#x up=%v", i, vk, flags, wantVK[i], wantUp[i])
		}
	}

	// 已按住 Shift 时输入小写 'a'：需临时抬起再恢复 Shift，不能把 Shift 弄丢。
	events = textToKeyInputs("a", true)
	if len(events) != 4 {
		t.Fatalf("shiftHeld 下 a 应产生 4 个事件，实际 %d", len(events))
	}
	wantVK = []uint32{0x10, 0x41, 0x41, 0x10}
	wantUp = []bool{true, false, true, false}
	for i, ev := range events {
		vk, flags := keyVKAndFlags(ev)
		if vk != wantVK[i] || (flags&keyEventUp != 0) != wantUp[i] {
			t.Fatalf("shiftHeld 事件 %d = vk=%#x flags=%#x, want vk=%#x up=%v", i, vk, flags, wantVK[i], wantUp[i])
		}
	}

	// 已按住 Shift 时输入 'A'：直接按 A，不重复发 Shift。
	events = textToKeyInputs("A", true)
	if len(events) != 2 {
		t.Fatalf("shiftHeld 下 A 应产生 2 个事件，实际 %d", len(events))
	}
	if vk, _ := keyVKAndFlags(events[0]); vk != 0x41 {
		t.Fatalf("shiftHeld 下 A 首个事件应为 VK_A，实际 %#x", vk)
	}
}

func TestTextToKeyInputsNonASCIIFallsBackUnicode(t *testing.T) {
	events := textToKeyInputs("中", false)
	if len(events) != 2 {
		t.Fatalf("非 ASCII 字符应回退 Unicode 2 个事件，实际 %d", len(events))
	}
	vk, flags := keyVKAndFlags(events[0])
	if vk != 0 || flags&keyEventUnicode == 0 {
		t.Fatalf("非 ASCII 首个事件应为 Unicode 注入: vk=%#x flags=%#x", vk, flags)
	}
}

func TestHandleEventTextVKFlagAndSecureDesktopAuto(t *testing.T) {
	orig := currentInputDesktopName
	defer func() { currentInputDesktopName = orig }()

	state := NewInputState()
	var sent []winInput
	state.sender = func(inputs []winInput) bool {
		sent = append(sent, inputs...)
		return true
	}

	// 显式 vk=true：即使当前是 Default 也走 VK（密码框场景）。
	currentInputDesktopName = func() string { return "Default" }
	sent = nil
	if !state.HandleEvent(map[string]any{"kind": "text", "text": "A", "vk": true}) {
		t.Fatal("vk text 事件处理失败")
	}
	if len(sent) != 4 {
		t.Fatalf("vk text A 应产生 Shift+A 4 个事件，实际 %d", len(sent))
	}
	if vk, flags := keyVKAndFlags(sent[1]); vk != 0x41 || flags&keyEventUnicode != 0 {
		t.Fatalf("vk text 应发送真实 VK_A，实际 vk=%#x flags=%#x", vk, flags)
	}

	// 未指定 vk 且 Default：保持原有 Unicode 注入。
	sent = nil
	if !state.HandleEvent(map[string]any{"kind": "text", "text": "A"}) {
		t.Fatal("普通 text 事件处理失败")
	}
	if len(sent) != 2 {
		t.Fatalf("Default 普通 text 应产生 2 个 Unicode 事件，实际 %d", len(sent))
	}
	if _, flags := keyVKAndFlags(sent[0]); flags&keyEventUnicode == 0 {
		t.Fatalf("Default 普通 text 应走 Unicode: flags=%#x", flags)
	}

	// 安全桌面（Winlogon）自动转 VK。
	currentInputDesktopName = func() string { return "Winlogon" }
	sent = nil
	if !state.HandleEvent(map[string]any{"kind": "text", "text": "a"}) {
		t.Fatal("安全桌面 text 事件处理失败")
	}
	if len(sent) != 2 {
		t.Fatalf("安全桌面 a 应产生 2 个 VK 事件，实际 %d", len(sent))
	}
	if vk, flags := keyVKAndFlags(sent[0]); vk != 0x41 || flags&keyEventUnicode != 0 {
		t.Fatalf("安全桌面应自动走 VK_A，实际 vk=%#x flags=%#x", vk, flags)
	}
}
