//go:build windows

package session

import (
	"fmt"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	wtsInfoUserName       = 5
	wtsInfoWinStationName = 1
	wtsSessionInfoEx      = 25

	wtsSessionStateUnknown = -1
	wtsSessionStateLock    = 1

	uoiName = 2

	genericAll  = 0x10000000
	genericRead = 0x80000000
	// DESKTOP_SWITCHDESKTOP = 0x0100, DESKTOP_READOBJECTS = 0x0001
	desktopSwitchAndRead = 0x0100 | 0x0001
)

var (
	sessKernel32 = windows.NewLazySystemDLL("kernel32.dll")
	sessWTS32    = windows.NewLazySystemDLL("wtsapi32.dll")
	sessUser32   = windows.NewLazySystemDLL("user32.dll")

	procWTSEnumerateSessionsW        = sessWTS32.NewProc("WTSEnumerateSessionsW")
	procWTSFreeMemory                = sessWTS32.NewProc("WTSFreeMemory")
	procWTSQuerySessionInformationW  = sessWTS32.NewProc("WTSQuerySessionInformationW")
	procWTSQueryUserToken            = sessWTS32.NewProc("WTSQueryUserToken")
	procWTSGetActiveConsoleSessionId = sessKernel32.NewProc("WTSGetActiveConsoleSessionId")
	procWTSEnumerateProcessesW       = sessWTS32.NewProc("WTSEnumerateProcessesW")

	procOpenInputDesktop          = sessUser32.NewProc("OpenInputDesktop")
	procSetThreadDesktop          = sessUser32.NewProc("SetThreadDesktop")
	procGetUserObjectInformationW = sessUser32.NewProc("GetUserObjectInformationW")
	procCloseDesktop              = sessUser32.NewProc("CloseDesktop")
	procGetCurrentProcessId       = sessKernel32.NewProc("GetCurrentProcessId")
	procProcessIdToSessionId      = sessKernel32.NewProc("ProcessIdToSessionId")
)

type wtsSessionInfoW struct {
	SessionID      uint32
	WinStationName *uint16
	State          uint32
}

type wtsProcessInfoW struct {
	SessionID   uint32
	ProcessID   uint32
	ProcessName *uint16
	UserSID     uintptr
}

// wtsInfoExW 严格对应 dxgi/wtsapi32 WTS_INFO_EXW（x64 sizeof=272，SessionFlags 偏移 16）。
type wtsInfoExW struct {
	Level                   uint32
	_                       uint32 // 8 字节对齐填充
	SessionID               uint32
	SessionState            uint32
	SessionFlags            int32
	WinStationName          [32]uint16
	UserName                [20]uint16
	DomainName              [40]uint16
	LogonTime               uint64
	ConnectTime             uint64
	DisconnectTime          uint64
	LastInputTime           uint64
	CurrentTime             uint64
	IncomingBytes           uint32
	OutgoingBytes           uint32
	IncomingFrames          uint32
	OutgoingFrames          uint32
	IncomingCompressedBytes uint32
	OutgoingCompressedBytes uint32
}

// ListWTSSessions 枚举所有 WTS 会话（含 session 0 与无用户名的登录界面会话）。
func ListWTSSessions() ([]Candidate, error) {
	var pInfo *wtsSessionInfoW
	var count uint32
	r, _, err := procWTSEnumerateSessionsW.Call(0, 0, 1, uintptr(unsafe.Pointer(&pInfo)), uintptr(unsafe.Pointer(&count)))
	if r == 0 {
		return nil, fmt.Errorf("WTSEnumerateSessionsW 失败: %w", err)
	}
	defer procWTSFreeMemory.Call(uintptr(unsafe.Pointer(pInfo)))
	if pInfo == nil || count == 0 {
		return nil, nil
	}
	raw := unsafe.Slice(pInfo, int(count))
	out := make([]Candidate, 0, len(raw))
	for _, item := range raw {
		station := ""
		if item.WinStationName != nil {
			station = windows.UTF16PtrToString(item.WinStationName)
		}
		c := Candidate{ID: item.SessionID, State: item.State, WinStation: station}
		if c.ID != 0 {
			c.User = querySessionUser(c.ID)
		}
		out = append(out, c)
	}
	return out, nil
}

// ConsoleSessionID 当前物理控制台会话 ID（0 表示无控制台会话）。
func ConsoleSessionID() uint32 {
	r, _, _ := procWTSGetActiveConsoleSessionId.Call()
	return uint32(r)
}

// CurrentProcessSessionID 当前进程所在的 WTS 会话 ID。
func CurrentProcessSessionID() uint32 {
	var pid uint32 = uint32(osGetpid())
	sid := uint32(0)
	r, _, _ := procProcessIdToSessionId.Call(uintptr(pid), uintptr(unsafe.Pointer(&sid)))
	if r == 0 {
		return 0
	}
	return sid
}

func osGetpid() int { return syscall.Getpid() }

func querySessionUser(sessionID uint32) string {
	var pBuf *uint16
	var bytesReturned uint32
	r, _, _ := procWTSQuerySessionInformationW.Call(
		0, uintptr(sessionID), wtsInfoUserName,
		uintptr(unsafe.Pointer(&pBuf)), uintptr(unsafe.Pointer(&bytesReturned)),
	)
	if r == 0 || pBuf == nil {
		return ""
	}
	defer procWTSFreeMemory.Call(uintptr(unsafe.Pointer(pBuf)))
	return strings.TrimSpace(windows.UTF16PtrToString(pBuf))
}

// SessionLockState 查询会话锁屏标志（WTSSessionInfoEx SessionFlags）。
// known=false 表示系统不支持或查询失败，调用方需用其它信号兜底。
func SessionLockState(sessionID uint32) (locked bool, known bool) {
	if sessionID == 0 {
		return false, false
	}
	var pBuf *wtsInfoExW
	var bytesReturned uint32
	r, _, _ := procWTSQuerySessionInformationW.Call(
		0, uintptr(sessionID), wtsSessionInfoEx,
		uintptr(unsafe.Pointer(&pBuf)), uintptr(unsafe.Pointer(&bytesReturned)),
	)
	if r == 0 || pBuf == nil {
		return false, false
	}
	defer procWTSFreeMemory.Call(uintptr(unsafe.Pointer(pBuf)))
	if pBuf.Level != 1 {
		return false, false
	}
	switch pBuf.SessionFlags {
	case wtsSessionStateLock:
		return true, true
	case 0: // WTS_SESSIONSTATE_UNLOCK
		return false, true
	default:
		return false, false
	}
}

// querySessionProcesses 返回指定会话内的进程名列表（小写化）。
func sessionProcessNames(sessionID uint32) map[string]bool {
	out := make(map[string]bool)
	var pInfo *wtsProcessInfoW
	var count uint32
	r, _, _ := procWTSEnumerateProcessesW.Call(0, 0, 1, uintptr(unsafe.Pointer(&pInfo)), uintptr(unsafe.Pointer(&count)))
	if r == 0 || pInfo == nil || count == 0 {
		return out
	}
	defer procWTSFreeMemory.Call(uintptr(unsafe.Pointer(pInfo)))
	for _, p := range unsafe.Slice(pInfo, int(count)) {
		if p.SessionID != sessionID || p.ProcessName == nil {
			continue
		}
		out[strings.ToLower(windows.UTF16PtrToString(p.ProcessName))] = true
	}
	return out
}

// SessionProcessNames 暴露指定会话内的进程名集合（小写化），供解锁 helper
// 判断锁屏界面（logonui.exe）与 UAC 安全桌面（consent.exe）。
func SessionProcessNames(sessionID uint32) map[string]bool {
	return sessionProcessNames(sessionID)
}

// Snapshot 服务侧会话/桌面状态快照（用于心跳、事件监听和抓屏目标选择）。
type Snapshot struct {
	SessionID    uint32 `json:"session_id"`
	Username     string `json:"username"`
	SessionState string `json:"session_state"`
	WTSState     uint32 `json:"wts_state"`
	Sessions     int    `json:"sessions"`
	ConsoleID    uint32 `json:"console_id"`
	LockKnown    bool   `json:"-"`
	Locked       bool   `json:"-"`
	Desktop      string `json:"desktop"`
	// UserSession=true 表示目标是有登录用户名的会话；false 且 SessionID!=0 表示登录界面会话。
	UserSession bool `json:"-"`
}

// TargetSession 按 scope 选择目标会话：优先已登录用户会话，其次停留在登录
// 界面的活动控制台会话（预登录画面采集），都没有则 SessionID=0。
func TargetSession(scope string) (Snapshot, error) {
	candidates, err := ListWTSSessions()
	if err != nil {
		return Snapshot{SessionState: StateNoSession}, err
	}
	consoleID := ConsoleSessionID()
	snap := Snapshot{ConsoleID: consoleID}
	for _, c := range candidates {
		if c.ID != 0 && strings.TrimSpace(c.User) != "" {
			snap.Sessions++
		}
	}
	if sid, ok := PickSession(candidates, consoleID, scope); ok {
		snap.SessionID = sid
		snap.UserSession = true
		for _, c := range candidates {
			if c.ID == sid {
				snap.Username = c.User
				snap.WTSState = c.State
				break
			}
		}
		snap.Locked, snap.LockKnown = SessionLockState(sid)
		snap.Desktop = DefaultDesktop
		switch {
		case snap.LockKnown && snap.Locked:
			snap.SessionState = StateLocked
			snap.Desktop = WinlogonDesktop
		case snap.LockKnown && !snap.Locked:
			snap.SessionState = StateActive
		default:
			// WTSSessionInfoEx 不可用时用 LogonUI.exe 进程兜底判断锁屏。
			if procs := sessionProcessNames(sid); procs["logonui.exe"] {
				snap.SessionState = StateLocked
				snap.Desktop = WinlogonDesktop
			} else if snap.WTSState == WTSDisconnected {
				snap.SessionState = StateDisconnected
			} else {
				snap.SessionState = StateActive
			}
		}
		return snap, nil
	}
	if sid, ok := PickLogonSession(candidates, consoleID); ok {
		snap.SessionID = sid
		snap.UserSession = false
		snap.WTSState = WTSActive
		snap.SessionState = StateLogonUI
		snap.Desktop = WinlogonDesktop
		return snap, nil
	}
	snap.SessionState = StateNoSession
	snap.Desktop = ""
	return snap, nil
}

// ---- 会话内真实输入桌面（必须在目标会话的进程里调用） -----------------------

// OpenCurrentInputDesktop 打开当前进程窗口站的输入桌面并返回其句柄与名称。
// 调用者负责用 CloseDesktopHandle 关闭返回的句柄。
func OpenCurrentInputDesktop() (string, uintptr, error) {
	h, _, err := procOpenInputDesktop.Call(0, 0, genericAll)
	if h == 0 {
		h, _, err = procOpenInputDesktop.Call(0, 0, genericRead|desktopSwitchAndRead)
	}
	if h == 0 {
		return "", 0, fmt.Errorf("OpenInputDesktop 失败: %w", err)
	}
	name, nameErr := desktopObjectName(h)
	if nameErr != nil {
		CloseDesktopHandle(h)
		return "", 0, nameErr
	}
	return name, h, nil
}

func desktopObjectName(hDesk uintptr) (string, error) {
	buf := make([]uint16, 256)
	var needed uint32
	r, _, err := procGetUserObjectInformationW.Call(
		hDesk, uoiName,
		uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)*2),
		uintptr(unsafe.Pointer(&needed)),
	)
	if r == 0 {
		return "", fmt.Errorf("GetUserObjectInformationW(UOI_NAME) 失败: %w", err)
	}
	return strings.TrimSpace(windows.UTF16PtrToString(&buf[0])), nil
}

// CloseDesktopHandle 关闭 OpenCurrentInputDesktop 返回的句柄。
func CloseDesktopHandle(h uintptr) {
	if h != 0 {
		_, _, _ = procCloseDesktop.Call(h)
	}
}

// AttachThreadToInputDesktop 在调用 OS 线程上附着到当前输入桌面（成功后即可关闭句柄，
// 线程仍保持附加）。调用方必须保证当前 goroutine 已 LockOSThread。
func AttachThreadToInputDesktop() error {
	_, h, err := OpenCurrentInputDesktop()
	if err != nil {
		return err
	}
	defer CloseDesktopHandle(h)
	return SetThreadDesktopHandle(h)
}

// SetThreadDesktopHandle 把调用 OS 线程附加到指定桌面句柄。
// 调用方必须保证线程已锁定（runtime.LockOSThread）且在后续桌面调用期间不切换线程。
func SetThreadDesktopHandle(h uintptr) error {
	r, _, err := procSetThreadDesktop.Call(h)
	if r == 0 {
		return fmt.Errorf("SetThreadDesktop 失败: %w", err)
	}
	return nil
}

// LocalSnapshot 在交互式会话内的进程（helper / console 模式）中读取精确状态。
func LocalSnapshot() Snapshot {
	sid := CurrentProcessSessionID()
	name, h, err := OpenCurrentInputDesktop()
	snap := Snapshot{
		SessionID: sid,
		Desktop:   name,
	}
	if h != 0 {
		CloseDesktopHandle(h)
	}
	if err != nil || name == "" {
		snap.Desktop = DefaultDesktop
	}
	for _, c := range mustListSessions() {
		if c.ID == sid {
			snap.Username = c.User
			snap.WTSState = c.State
			break
		}
	}
	if snap.Username != "" {
		snap.UserSession = true
	}
	snap.Locked, snap.LockKnown = SessionLockState(sid)
	snap.SessionState = ClassifyDesktop(snap.Desktop, snap.Username, snap.LockKnown, snap.Locked)
	return snap
}

func mustListSessions() []Candidate {
	list, err := ListWTSSessions()
	if err != nil {
		return nil
	}
	return list
}

// DesktopTracker 跟踪并跟随当前线程的输入桌面。
// 使用约束：每次 Sync 到后续抓屏/SendInput 必须在同一个已 LockOSThread 的
// OS 线程上执行（由调用方负责 LockOSThread/UnlockOSThread 配对）。
type DesktopTracker struct {
	mu     sync.Mutex
	handle uintptr
	name   string
}

// Sync 打开当前输入桌面；若与上次附加的桌面不同则 SetThreadDesktop 切换。
// 返回当前输入桌面名、是否发生桌面切换以及错误。
func (t *DesktopTracker) Sync() (string, bool, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	name, h, err := OpenCurrentInputDesktop()
	if err != nil {
		return t.name, false, err
	}
	if t.handle != 0 && strings.EqualFold(t.name, name) {
		// 名称没变：沿用已打开的句柄，只保留最新句柄之一避免泄漏。
		CloseDesktopHandle(h)
		return t.name, false, nil
	}
	if err := SetThreadDesktopHandle(h); err != nil {
		CloseDesktopHandle(h)
		return t.name, false, err
	}
	old := t.handle
	t.handle = h
	changed := t.name != "" && !strings.EqualFold(t.name, name)
	t.name = name
	if old != 0 {
		CloseDesktopHandle(old)
	}
	return name, changed, nil
}

// Close 释放 tracker 持有的桌面句柄。
func (t *DesktopTracker) Close() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.handle != 0 {
		CloseDesktopHandle(t.handle)
		t.handle = 0
	}
	t.name = ""
}
