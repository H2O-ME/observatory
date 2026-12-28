// Package session 提供 WTS 会话选择、锁屏/安全桌面状态分类与会话变更监听。
//
// 本文件为跨平台纯逻辑（无 Win32 调用），方便单测覆盖各种边界；真实系统调用
// 位于 probe_windows.go / notify_windows.go。
package session

import (
	"sort"
	"strings"
)

// WTS 连接状态常量（wtsapi32 WTS_CONNECTSTATE_CLASS）。
const (
	WTSActive       uint32 = 0
	WTSConnected    uint32 = 1
	WTSConnectQuery uint32 = 2
	WTSShadow       uint32 = 3
	WTSDisconnected uint32 = 4
	WTSIdle         uint32 = 5
	WTSListen       uint32 = 6
	WTSReset        uint32 = 7
	WTSDown         uint32 = 8
	WTSInit         uint32 = 9
)

// 会话/桌面状态（随 heartbeat state.capture.session_state 上报服务端）。
const (
	// StateActive 普通用户桌面（输入桌面 Default）。
	StateActive = "ACTIVE"
	// StateLocked 用户会话已锁屏（Winlogon 桌面，用户仍在登录状态）。
	StateLocked = "LOCKED"
	// StateLogonUI 登录界面（尚无用户登录，Winlogon 桌面）。
	StateLogonUI = "LOGON_UI"
	// StateSecureDesktop 安全桌面提示（如用户已登录但 UAC 安全桌面激活）。
	StateSecureDesktop = "SECURE_DESKTOP"
	// StateDisconnected 目标会话处于断开状态（例如 RDP 断开后残留会话）。
	StateDisconnected = "DISCONNECTED"
	// StateNoSession 没有可用的交互式会话/输入桌面。
	StateNoSession = "NO_SESSION"
)

// DefaultDesktop 普通用户桌面名。
const DefaultDesktop = "Default"

// WinlogonDesktop Windows 安全桌面（锁屏/登录界面/UAC）名。
const WinlogonDesktop = "Winlogon"

// Candidate 一个待选择的 WTS 会话候选。
type Candidate struct {
	ID         uint32
	State      uint32
	User       string
	WinStation string
}

// IsCapturableUserSession 判断会话是否是有登录用户且可采集的用户会话
// （active / disconnected，跳过 session 0、无用户名的残留会话与监听会话）。
func (c Candidate) IsCapturableUserSession() bool {
	if c.ID == 0 || strings.TrimSpace(c.User) == "" {
		return false
	}
	return c.State == WTSActive || c.State == WTSDisconnected
}

// IsLogonSession 判断会话是否是停留在登录界面的控制台会话：
// 未登录用户时 Windows 仍维护一个 State=Active、Station=Console 的会话，
// 只是 WinSta0 上当前输入桌面是 Winlogon。
func (c Candidate) IsLogonSession() bool {
	if c.ID == 0 || c.State != WTSActive {
		return false
	}
	if strings.TrimSpace(c.User) != "" {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(c.WinStation), "Console")
}

// PickSession 选择采集/控制目标会话。
//
// 修复历史漂移：
//  1. 旧实现「优先非 console 会话」，导致物理控制台正在活跃使用、但有 RDP
//     断开残留会话时，选到已断开的 RDP 会话去 BitBlt（冻结画面或失败）。
//     现在先把 Active 排在 Disconnected 之前。
//  2. scope="console" 优先物理控制台；scope="session" 在 Active 会话中保留
//     原有「交互用户会话优先、其次物理控制台」语义（仅当同时存在多个 Active
//     会话时才体现差异），同层按 SessionID 升序保证结果稳定不抖动。
func PickSession(candidates []Candidate, consoleID uint32, scope string) (uint32, bool) {
	scope = strings.ToLower(strings.TrimSpace(scope))
	if scope == "" {
		scope = "session"
	}
	valid := make([]Candidate, 0, len(candidates))
	for _, c := range candidates {
		if c.IsCapturableUserSession() {
			valid = append(valid, c)
		}
	}
	if len(valid) == 0 {
		return 0, false
	}
	sort.SliceStable(valid, func(i, j int) bool { return valid[i].ID < valid[j].ID })

	rank := func(c Candidate) int {
		active := c.State == WTSActive
		isConsole := c.ID == consoleID && consoleID != 0
		if scope == "console" {
			switch {
			case active && isConsole:
				return 0
			case active:
				return 1
			case isConsole:
				return 2
			default:
				return 3
			}
		}
		// scope == "session"
		switch {
		case active && !isConsole:
			return 0
		case active && isConsole:
			return 1
		case !active && isConsole:
			return 2
		default:
			return 3
		}
	}

	best := valid[0]
	bestRank := rank(best)
	for _, c := range valid[1:] {
		r := rank(c)
		if r < bestRank {
			best = c
			bestRank = r
		}
	}
	return best.ID, true
}

// PickLogonSession 当没有任何已登录用户会话时，挑选停留在登录界面的会话 ID。
// 优先 consoleID 对应的 Active 会话，其次任意 IsLogonSession 的会话。
func PickLogonSession(candidates []Candidate, consoleID uint32) (uint32, bool) {
	if consoleID != 0 {
		for _, c := range candidates {
			if c.ID == consoleID && c.State == WTSActive {
				return c.ID, true
			}
		}
	}
	for _, c := range candidates {
		if c.IsLogonSession() {
			return c.ID, true
		}
	}
	return 0, false
}

// ClassifyDesktop 由输入桌面名 + 会话用户名 + 锁屏标志推导统一状态。
func ClassifyDesktop(desktopName, username string, lockKnown, locked bool) string {
	hasUser := strings.TrimSpace(username) != ""
	if desktopName != "" && !strings.EqualFold(desktopName, DefaultDesktop) {
		// 非 Default 桌面（Winlogon 或其它安全桌面）。
		if !hasUser {
			return StateLogonUI
		}
		if lockKnown && locked {
			return StateLocked
		}
		return StateSecureDesktop
	}
	if !hasUser {
		// Default 桌面但会话无用户名属异常残留，交由调用方决定是否回退。
		return StateActive
	}
	return StateActive
}

// Label 给前端的简短中文说明（也用于 reason 前缀，便于一眼定位）。
func Label(state string) string {
	switch state {
	case StateActive:
		return "用户桌面正常"
	case StateLocked:
		return "桌面已锁屏"
	case StateLogonUI:
		return "系统登录界面"
	case StateSecureDesktop:
		return "安全桌面提示（如 UAC）"
	case StateDisconnected:
		return "会话已断开"
	default:
		return "无活动桌面会话"
	}
}
