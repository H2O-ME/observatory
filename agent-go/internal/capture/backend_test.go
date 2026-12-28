package capture

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestMetaLineRoundTripAndMalformed(t *testing.T) {
	want := CaptureMeta{
		Backend: BackendDXGI, Desktop: "Winlogon", SessionID: 3,
		SessionState: "LOCKED", Width: 1600, Height: 900, FallbackReason: "",
	}
	line := FormatMetaLine(OnceMetaPrefix, want)
	if !strings.HasPrefix(line, OnceMetaPrefix) || strings.Contains(line, "\n") {
		t.Fatalf("元数据行格式错误: %q", line)
	}
	var got CaptureMeta
	if !ParseMetaLine(line, OnceMetaPrefix, &got) {
		t.Fatalf("解析元数据行失败: %q", line)
	}
	if got != want {
		t.Fatalf("往返不一致: got=%+v want=%+v", got, want)
	}
	// 控制流前缀与单次前缀不能混用；非元数据 stderr 日志不能被吞成元数据。
	if ParseMetaLine(line, CtrlMetaPrefix, &got) {
		t.Fatal("跨前缀解析不应成功")
	}
	if ParseMetaLine(OnceMetaPrefix+"{bad json", OnceMetaPrefix, &got) {
		t.Fatal("坏 JSON 应返回 false")
	}
	if ParseMetaLine(OnceMetaPrefix+"   ", OnceMetaPrefix, &got) {
		t.Fatal("空 JSON 体应返回 false")
	}
	if ParseMetaLine(line, OnceMetaPrefix, nil) {
		t.Fatal("nil 目标指针应返回 false")
	}
}

func TestNormalizeBackendAndSecureDesktop(t *testing.T) {
	for raw, want := range map[string]string{
		"dxgi": BackendDXGI, " DXGI ": BackendDXGI, "gdi": BackendGDI,
		"GDI": BackendGDI, "auto": BackendAuto, "": BackendAuto, "bogus": BackendAuto,
	} {
		if got := NormalizeBackend(raw); got != want {
			t.Errorf("NormalizeBackend(%q) = %q, want %q", raw, got, want)
		}
	}
	if IsSecureDesktopName("Default") || IsSecureDesktopName(" default ") || IsSecureDesktopName("") {
		t.Fatal("Default/空不应判为安全桌面")
	}
	if !IsSecureDesktopName("Winlogon") {
		t.Fatal("Winlogon 应判为安全桌面")
	}
}

func TestClassifyCaptureErrorKind(t *testing.T) {
	cases := []struct {
		err     error
		desktop string
		want    string
	}{
		{nil, "Default", ErrKindNone},
		{ErrNoSession, "", ErrKindNoSession},
		{fmt.Errorf("启动失败: %w", ErrSecureDesktopDisabled), "Winlogon", ErrKindDisabledByPolicy},
		{ErrNoNewFrame, "Default", ErrKindNone},
		{&DXGIError{Op: "AcquireNextFrame", Code: hresultAccessLost}, "Default", ErrKindAccessLost},
		{&DXGIError{Op: "AcquireNextFrame", Code: hresultSessionDisconnected}, "Default", ErrKindAccessLost},
		{&DXGIError{Op: "DuplicateOutput", Code: hresultUnsupported}, "Default", ErrKindBackendInit},
		{errors.New("helper 等待超时"), "Default", ErrKindTimeout},
		{fmt.Errorf("%w（GetLastError=5）", ErrBitBlt), "Default", ErrKindBitBlt},
		{fmt.Errorf("%w（GetLastError=5）", ErrBitBlt), "Winlogon", ErrKindSecureDesktop},
		{errors.New("未知子进程退出"), "Default", ErrKindHelper},
	}
	for _, tc := range cases {
		if got := ClassifyCaptureErrorKind(tc.err, tc.desktop); got != tc.want {
			t.Errorf("ClassifyCaptureErrorKind(%v, %q) = %q, want %q", tc.err, tc.desktop, got, tc.want)
		}
	}
}

func TestDXGIErrorClassification(t *testing.T) {
	e := &DXGIError{Op: "AcquireNextFrame", Code: hresultAccessLost}
	if !e.IsAccessLost() || !e.IsFallbackable() {
		t.Fatalf("ACCESS_LOST 应可识别且可回退: %v", e)
	}
	if e.Error() != "AcquireNextFrame 失败 (HRESULT=0x887A0026)" {
		t.Fatalf("DXGIError 文案不符合预期: %s", e.Error())
	}
	unsup := &DXGIError{Op: "DuplicateOutput", Code: hresultUnsupported}
	if unsup.IsAccessLost() || !unsup.IsFallbackable() {
		t.Fatalf("UNSUPPORTED 应可回退但非 ACCESS_LOST: %v", unsup)
	}
}
