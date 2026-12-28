package control

import (
	"testing"

	"github.com/H2O-ME/observatory/agent-go/internal/session"
)

func TestUnlockDecision(t *testing.T) {
	base := session.Snapshot{
		SessionID:    2,
		Username:     "Administrator",
		SessionState: session.StateLocked,
		Desktop:      session.WinlogonDesktop,
		UserSession:  true,
		LockKnown:    true,
		Locked:       true,
	}
	cases := []struct {
		name   string
		snap   session.Snapshot
		procs  map[string]bool
		expect bool
	}{
		{
			name:   "锁屏界面允许发送回车",
			snap:   base,
			procs:  map[string]bool{"logonui.exe": true},
			expect: true,
		},
		{
			name:   "Locked 标志已知也允许",
			snap:   base,
			procs:  map[string]bool{},
			expect: true,
		},
		{
			name: "Default 桌面无需解锁",
			snap: session.Snapshot{
				SessionID: 2, Username: "Administrator", Desktop: session.DefaultDesktop, UserSession: true,
			},
			procs:  map[string]bool{"explorer.exe": true},
			expect: false,
		},
		{
			name: "无登录用户（登录界面）不解锁",
			snap: session.Snapshot{
				SessionID: 1, Desktop: session.WinlogonDesktop, SessionState: session.StateLogonUI,
			},
			procs:  map[string]bool{"logonui.exe": true},
			expect: false,
		},
		{
			name: "UAC 安全桌面绝不自动输入",
			snap: base,
			procs: map[string]bool{
				"consent.exe": true,
				"logonui.exe": true,
			},
			expect: false,
		},
		{
			name: "非 Default 且无锁屏证据时保守跳过",
			snap: session.Snapshot{
				SessionID: 2, Username: "Administrator", Desktop: session.WinlogonDesktop, UserSession: true,
			},
			procs:  map[string]bool{},
			expect: false,
		},
		{
			name:   "无会话跳过",
			snap:   session.Snapshot{SessionState: session.StateNoSession},
			procs:  nil,
			expect: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, reason := unlockDecision(tc.snap, tc.procs)
			if got != tc.expect {
				t.Fatalf("unlockDecision=%v reason=%q, want %v", got, reason, tc.expect)
			}
			if !got && reason == "" {
				t.Fatal("拒绝时必须给出原因")
			}
		})
	}
}
