package session

import "testing"

func TestPickSessionPrefersActiveOverDisconnectedRDP(t *testing.T) {
	// 历史 bug 场景：物理控制台 Session 2 正在活跃使用，断开的 RDP Session 5 残留。
	// 旧实现「优先非 console」会错误选中 Session 5（断开状态）抓出冻结画面。
	cands := []Candidate{
		{ID: 0, State: WTSListen, WinStation: "Services"},
		{ID: 2, State: WTSActive, User: "classroom", WinStation: "Console"},
		{ID: 5, State: WTSDisconnected, User: "admin", WinStation: "RDP-Tcp#1"},
		{ID: 7, State: WTSListen, User: "ghost", WinStation: "RDP-Tcp"},
	}
	if got, ok := PickSession(cands, 2, "session"); !ok || got != 2 {
		t.Fatalf("scope=session 应选活跃控制台 2，实际 %d ok=%v", got, ok)
	}
	if got, ok := PickSession(cands, 2, "console"); !ok || got != 2 {
		t.Fatalf("scope=console 应选活跃控制台 2，实际 %d ok=%v", got, ok)
	}
}

func TestPickSessionScopesAndFallbacks(t *testing.T) {
	cands := []Candidate{
		{ID: 3, State: WTSActive, User: "local", WinStation: "Console"},
		{ID: 8, State: WTSActive, User: "rdpuser", WinStation: "RDP-Tcp#2"},
	}
	// session scope：两个都 Active 时保留非 console（RDP 交互会话）优先的历史意图。
	if got, ok := PickSession(cands, 3, "session"); !ok || got != 8 {
		t.Fatalf("双 Active 时 session scope 应优先非 console 8，实际 %d ok=%v", got, ok)
	}
	if got, ok := PickSession(cands, 3, "console"); !ok || got != 3 {
		t.Fatalf("双 Active 时 console scope 应优先物理控制台 3，实际 %d ok=%v", got, ok)
	}

	// 只剩断开用户会话时仍可选（Disconnected 会话内 helper 能起，但会如实标 DISCONNECTED）。
	onlyDisc := []Candidate{{ID: 4, State: WTSDisconnected, User: "u", WinStation: "Console"}}
	if got, ok := PickSession(onlyDisc, 4, "console"); !ok || got != 4 {
		t.Fatalf("仅有断开用户会话时应返回 4，实际 %d ok=%v", got, ok)
	}

	// 没有登录用户时返回 false，交由 PickLogonSession 走登录界面。
	emptyUser := []Candidate{
		{ID: 0, State: WTSListen, WinStation: "Services"},
		{ID: 1, State: WTSActive, User: "", WinStation: "Console"},
	}
	if _, ok := PickSession(emptyUser, 1, "console"); ok {
		t.Fatal("无用户名会话不能被当成用户会话选中")
	}
	if got, ok := PickLogonSession(emptyUser, 1); !ok || got != 1 {
		t.Fatalf("PickLogonSession 应选中登录界面会话 1，实际 %d ok=%v", got, ok)
	}
	if _, ok := PickLogonSession([]Candidate{{ID: 0, State: WTSListen}}, 0); ok {
		t.Fatal("无 Active 登录会话时不应伪造会话 ID")
	}
}

func TestClassifyDesktop(t *testing.T) {
	cases := []struct {
		desktop, user string
		lockKnown     bool
		locked        bool
		want          string
	}{
		{"Default", "alice", true, false, StateActive},
		{"Default", "alice", true, true, StateActive}, // 桌面名优先：输入桌面已是 Default 就是解锁态
		{"Winlogon", "alice", true, true, StateLocked},
		{"Winlogon", "alice", true, false, StateSecureDesktop}, // UAC 提示（已登录且未锁屏）
		{"Winlogon", "alice", false, false, StateSecureDesktop},
		{"Winlogon", "", true, true, StateLogonUI},
		{"Winlogon", "", false, false, StateLogonUI},
		{"SecureDesktop#1", "alice", false, false, StateSecureDesktop},
	}
	for _, tc := range cases {
		if got := ClassifyDesktop(tc.desktop, tc.user, tc.lockKnown, tc.locked); got != tc.want {
			t.Errorf("ClassifyDesktop(%q,%q,%v,%v) = %q, want %q", tc.desktop, tc.user, tc.lockKnown, tc.locked, got, tc.want)
		}
	}
}
