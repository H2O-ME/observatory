package winproc

import (
	"bytes"
	"strings"
	"testing"
	"unicode/utf8"
)

// ① GBK 双字节 CE BB 在 OEMCP=936 下是「位」，不能被误判成 UTF-8 的 λ。
func TestDecodeGBKAmbiguousBytesOnCP936(t *testing.T) {
	raw := []byte{0xce, 0xbb, '\r', '\n'}
	if got := decodeOutputWithCP(raw, 936); got != "位\r\n" {
		t.Fatalf("OEMCP=936 应把 CE BB 解码为 位: %q", got)
	}
	if currentOEMCP() == 936 {
		if got := decodeOutput(raw); got != "位\r\n" {
			t.Fatalf("当前主机 OEMCP=936，decodeOutput 应解码为 位: %q", got)
		}
	}
	// 非中文 OEM 代码页不做 GBK 歧义改写，保持合法 UTF-8。
	if got := decodeOutputWithCP(raw, 437); got != "λ\r\n" {
		t.Fatalf("非 936 代码页不应按 GBK 重解: %q", got)
	}
}

// ② 纯 UTF-8「位」以及正常 UTF-8 中文/ASCII 必须始终判为 UTF-8。
func TestDecodePureUTF8Untouched(t *testing.T) {
	for _, cp := range []uint32{936, 437, 0} {
		if got := decodeOutputWithCP([]byte("位"), cp); got != "位" {
			t.Fatalf("OEMCP=%d 纯 UTF-8 位 应原样解码: %q", cp, got)
		}
	}
	cases := []string{
		"hello ascii only",
		"正常 UTF-8 中文输出，12345！",
		"中文 mixed with λ and é? no-ascii-only-check",
	}
	for _, want := range cases {
		if got := decodeOutputWithCP([]byte(want), 936); got != want {
			t.Fatalf("正常 UTF-8 被误判为 GBK: want=%q got=%q", want, got)
		}
	}
}

// ③ 256KiB 截断切在多字节 UTF-8 中间：仍按 UTF-8 解码，不得整段变 GBK 乱码。
func TestDecodeTruncatedUTF8At256KiB(t *testing.T) {
	full := bytes.Repeat([]byte("中"), 87382) // 262146 字节
	if len(full) != 3*87382 {
		t.Fatalf("构造长度异常: %d", len(full))
	}
	cut := append([]byte(nil), full[:StdoutLimit]...)
	check := func(label, got string) {
		t.Helper()
		if !utf8.ValidString(got) {
			t.Fatalf("%s: 截断解码结果应为合法 UTF-8", label)
		}
		if strings.ContainsRune(got, utf8.RuneError) {
			t.Fatalf("%s: 不应含 U+FFFD 替换字符", label)
		}
		if strings.ContainsRune(got, '\u6d93') {
			t.Fatalf("%s: 整段被误判为 GBK（出现 U+6D93 乱码）", label)
		}
		n := utf8.RuneCountInString(got)
		if n < 87379 || n > 87381 {
			t.Fatalf("%s: 截断后汉字数量异常: %d", label, n)
		}
		if strings.Trim(got, "中") != "" {
			t.Fatalf("%s: 截断后应全部为 中", label)
		}
	}
	buf := truncBuffer{buf: cut, truncated: true}
	check("truncBuffer.result", buf.result())
	check("decodeOutputWithCP(936)", decodeOutputWithCP(cut, 936))
}

// ④ ASCII 大输出截断：长度与内容保持精确的前 256KiB。
func TestDecodeTruncatedASCIIBuffer(t *testing.T) {
	full := bytes.Repeat([]byte("abcdefghijklmn"), 30000) // 420000 字节
	if len(full) <= StdoutLimit {
		t.Fatalf("构造长度不足: %d", len(full))
	}
	cut := append([]byte(nil), full[:StdoutLimit]...)
	buf := truncBuffer{buf: cut, truncated: true}
	got := buf.result()
	if len(got) != StdoutLimit {
		t.Fatalf("ASCII 截断长度应为 %d，实际 %d", StdoutLimit, len(got))
	}
	if got != string(full[:StdoutLimit]) {
		t.Fatal("ASCII 截断内容不应改变")
	}
}

// 非法 UTF-8 的典型 GBK 输出仍回退 GBK。
func TestDecodeGBKInvalidUTF8Fallback(t *testing.T) {
	raw := []byte{0xd6, 0xd0, 0xce, 0xc4, 0xb2, 0xe2, 0xca, 0xd4} // GBK「中文测试」
	if utf8.Valid(raw) {
		t.Fatal("测试样本应是非法 UTF-8")
	}
	if got := decodeOutputWithCP(raw, 437); got != "中文测试" {
		t.Fatalf("GBK 回退失败: %q", got)
	}
}
