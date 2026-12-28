package app

import (
	"testing"

	"github.com/H2O-ME/observatory/agent-go/internal/session"
)

func TestShouldAutoUnlock(t *testing.T) {
	locked := session.Snapshot{
		SessionID:    2,
		Username:     "Administrator",
		SessionState: session.StateLocked,
		Desktop:      session.WinlogonDesktop,
		UserSession:  true,
		LockKnown:    true,
		Locked:       true,
	}
	cases := []struct {
		name    string
		snap    session.Snapshot
		enabled bool
		want    bool
	}{
		{"锁屏默认自动解锁", locked, true, true},
		{"设置关闭后不自动解锁", locked, false, false},
		{"普通用户桌面不触发", session.Snapshot{
			SessionID: 2, Username: "Administrator", SessionState: session.StateActive,
			Desktop: session.DefaultDesktop, UserSession: true,
		}, true, false},
		{"登录界面无登录用户不触发", session.Snapshot{
			SessionID: 1, SessionState: session.StateLogonUI, Desktop: session.WinlogonDesktop,
		}, true, false},
		{"RDP 断开会话触发（helper 再确认锁屏桌面）", session.Snapshot{
			SessionID: 2, Username: "Administrator", SessionState: session.StateDisconnected,
			Desktop: session.WinlogonDesktop, UserSession: true,
		}, true, true},
		{"无会话不触发", session.Snapshot{SessionState: session.StateNoSession}, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldAutoUnlock(tc.snap, tc.enabled); got != tc.want {
				t.Fatalf("shouldAutoUnlock=%v, want %v", got, tc.want)
			}
		})
	}
}
