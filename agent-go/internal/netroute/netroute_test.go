package netroute

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestExtractECHFromSVCB(t *testing.T) {
	raw := []byte{0x00, 0x06, 0xfe, 0x0d, 0x01, 0x02}
	enc := base64.StdEncoding.EncodeToString(raw)
	cases := []struct {
		in   string
		want string
	}{
		{`1 . alpn="h3,h2" ech="` + enc + `" ipv4hint="1.1.1.1"`, string(raw)},
		{"1 . ech=" + enc + " alpn=h2", string(raw)},
		{`1 . alpn="h3,h2"`, ""},
		{`ech=""`, ""},
	}
	for _, tc := range cases {
		got := ExtractECHFromSVCB(tc.in)
		if string(got) != tc.want {
			t.Fatalf("ExtractECHFromSVCB(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestDefaultsAndParse(t *testing.T) {
	if NormalizeECHMode("bogus") != ECHModeAuto || NormalizeECHMode("OFF") != ECHModeOff {
		t.Fatal("ECH mode default must be auto")
	}
	if got := ParseList("a.example, b.example;a.example"); strings.Join(got, ",") != "a.example,b.example" {
		t.Fatalf("ParseList=%v", got)
	}
	ips := orderCandidates([]string{"1.1.1.1", "2.2.2.2", "3.3.3.3"}, []string{"3.3.3.3"})
	if strings.Join(ips, ",") != "3.3.3.3,1.1.1.1,2.2.2.2" {
		t.Fatalf("orderCandidates 不应丢弃后备 IP: %v", ips)
	}
}

func TestNoHardcodedDefaults(t *testing.T) {
	if DefaultCFBaseURL != "" || DefaultDoHURL != "" || DefaultPreferredDomain != "" {
		t.Fatalf("默认域名常量必须为空: cf=%q doh=%q pref=%q", DefaultCFBaseURL, DefaultDoHURL, DefaultPreferredDomain)
	}
	if got := ParseList(DefaultPreferredDomain); len(got) != 0 {
		t.Fatalf("DefaultPreferredDomain 不应解析出域名: %v", got)
	}
	cfg := normalizeConfig(Config{ECHMode: ECHModeAuto})
	if cfg.CFBaseURL != "" || len(cfg.PreferredDomains) != 0 || len(cfg.DoHURLs) != 0 {
		t.Fatalf("normalizeConfig 不应回填默认域名: %+v", cfg)
	}
	if cfg.ECHMode != ECHModeAuto {
		t.Fatalf("ECHMode 默认仍应归一化为 auto: %q", cfg.ECHMode)
	}
}

func TestUnconfiguredUploadSkipsNetwork(t *testing.T) {
	cases := []Config{
		{Enabled: true},
		{Enabled: true, CFBaseURL: "https://cf.example"},
		{Enabled: true, PreferredDomains: []string{"pref.example"}},
	}
	for _, cfg := range cases {
		m := NewManager(cfg, nil)
		calls := 0
		m.lookupHostIP = func(ctx context.Context, host string) ([]string, error) {
			calls++
			return []string{"1.2.3.4"}, nil
		}
		res, handled := m.UploadFrameCF(context.Background(), "/api/v1/frames", []byte("x"), nil)
		if handled || res != nil {
			t.Fatalf("未配置 CF 线路应返回不可用: res=%+v handled=%v cfg=%+v", res, handled, cfg)
		}
		if calls != 0 {
			t.Fatalf("未配置 CF 线路不应触发 DoH/DNS 解析: calls=%d cfg=%+v", calls, cfg)
		}
		st := m.Status()
		if st.UploadMode != "esa" || st.UploadDetail != "未配置 CF 上传线路" {
			t.Fatalf("状态应标记未配置 CF 上传线路: %+v", st)
		}
	}
}

func TestDohResolveAWithoutDoHURLsReturnsClearError(t *testing.T) {
	m := NewManager(Config{Enabled: true, CFBaseURL: "https://cf.example", PreferredDomains: []string{"pref.example"}}, nil)
	if _, err := m.DohResolveA(context.Background(), "control.example"); !errors.Is(err, ErrDoHNotConfigured) {
		t.Fatalf("未配置 DoH 应返回 ErrDoHNotConfigured，实际 %v", err)
	}
}

func TestDohErrorsDoNotLeakURL(t *testing.T) {
	m := NewManager(Config{DoHURLs: []string{"http://doh.invalid/resolve?token=leak"}}, nil)
	_, err := m.dohQuery(context.Background(), "x.example", 1)
	if err == nil {
		t.Fatal("非法 DoH 地址应报错")
	}
	msg := err.Error()
	if !strings.Contains(msg, "DoH #1") || strings.Contains(msg, "doh.invalid") || strings.Contains(msg, "token=leak") {
		t.Fatalf("错误文本应只含 DoH 序号且不含 URL: %s", msg)
	}

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "bad gateway", http.StatusBadGateway)
	}))
	defer srv.Close()
	m2 := NewManager(Config{DoHURLs: []string{srv.URL + "/resolve?token=leak"}}, nil)
	m2.dohHTTP = srv.Client()
	_, err = m2.dohQuery(context.Background(), "x.example", 1)
	if err == nil {
		t.Fatal("HTTP 502 应报错")
	}
	msg = err.Error()
	if !strings.Contains(msg, "DoH #1") || !strings.Contains(msg, "status=502") {
		t.Fatalf("错误文本应含 DoH #1 与 status=502: %s", msg)
	}
	if strings.Contains(msg, "127.0.0.1") || strings.Contains(msg, "token=leak") || strings.Contains(msg, "/resolve") {
		t.Fatalf("错误文本不应回显 DoH URL: %s", msg)
	}

	ue := &url.Error{Op: "Post", URL: "https://cf.example/api/v1/frames?secret=1", Err: errors.New("boom")}
	if got := sanitizeClientErr(ue).Error(); got != "boom" {
		t.Fatalf("sanitizeClientErr 应剥离 url.Error: %q", got)
	}
}

func TestProbeSelectionCapsAndSkipsNegative(t *testing.T) {
	ips := make([]string, 0, 24)
	for i := 1; i <= 24; i++ {
		ips = append(ips, fmt.Sprintf("10.0.0.%d", i))
	}
	m := NewManager(Config{}, nil)
	got := m.selectProbeIPs(ips, maxProbeIPs)
	if len(got) != maxProbeIPs || got[0] != ips[0] || got[len(got)-1] != ips[maxProbeIPs-1] {
		t.Fatalf("每轮应只探前 %d 个候选: %v", maxProbeIPs, got)
	}
	m.recordProbeFailure(ips[0])
	got = m.selectProbeIPs(ips, maxProbeIPs)
	if len(got) != maxProbeIPs || got[0] != ips[1] {
		t.Fatalf("负缓存 IP 应让位给后续候选: %v", got)
	}
	for _, ip := range got {
		if ip == ips[0] {
			t.Fatalf("负缓存 IP 不应再次进入探活批次: %v", got)
		}
	}
}

func TestFailureCooldownAndInvalidate(t *testing.T) {
	m := NewManager(Config{
		Enabled:          true,
		CFBaseURL:        "https://cf.example",
		PreferredDomains: []string{"pref.example"},
	}, nil)
	calls := 0
	m.lookupHostIP = func(ctx context.Context, host string) ([]string, error) {
		calls++
		return nil, errors.New("no dns")
	}
	if ips, _ := m.ensureState(context.Background(), false); len(ips) != 0 {
		t.Fatalf("无候选 IP 时应返回空: %v", ips)
	}
	firstCalls := calls
	if firstCalls == 0 {
		t.Fatal("首次应尝试解析候选")
	}
	if ips, _ := m.ensureState(context.Background(), false); len(ips) != 0 {
		t.Fatalf("冷却期内应返回空: %v", ips)
	}
	if calls != firstCalls {
		t.Fatalf("失败冷却窗口内不应重查: calls=%d want=%d", calls, firstCalls)
	}

	// 模拟冷却窗口已过（>= failRefreshCooldown + 抖动），应允许重新解析。
	old := time.Now().Add(-failRefreshCooldown - 10*time.Second)
	m.mu.Lock()
	m.lastFailAll = old
	m.lastTryAt = old
	m.mu.Unlock()
	_, _ = m.ensureState(context.Background(), false)
	if calls == firstCalls {
		t.Fatal("冷却结束后应重新解析候选")
	}

	// 上传全失败后的 invalidatePoolSoon 必须清空池并记录当前失败时刻，不得绕过冷却。
	m.mu.Lock()
	m.cachedIPs = []string{"1.1.1.1"}
	m.resolvedAt = time.Now()
	m.lastFailAll = time.Time{}
	m.mu.Unlock()
	m.invalidatePoolSoon()
	m.mu.Lock()
	cachedLen := len(m.cachedIPs)
	resolvedZero := m.resolvedAt.IsZero()
	failAge := time.Since(m.lastFailAll)
	m.mu.Unlock()
	if cachedLen != 0 || !resolvedZero || failAge > 2*time.Second {
		t.Fatalf("invalidatePoolSoon 状态异常: cached=%d resolvedZero=%v failAge=%s", cachedLen, resolvedZero, failAge)
	}
	prevCalls := calls
	if ips, _ := m.ensureState(context.Background(), false); len(ips) != 0 {
		t.Fatalf("invalidate 后冷却期内应保持空池: %v", ips)
	}
	if calls != prevCalls {
		t.Fatalf("invalidate 后冷却期内不应立即重查: calls=%d want=%d", calls, prevCalls)
	}
}
