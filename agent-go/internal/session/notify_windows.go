//go:build windows

package session

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// WTS 会话变更事件类型（随 Watcher 回调推送，字符串便于日志与单测阅读）。
const (
	EventLogon         = "logon"
	EventLogoff        = "logoff"
	EventLock          = "lock"
	EventUnlock        = "unlock"
	EventConnect       = "connect"
	EventDisconnect    = "disconnect"
	EventRemoteConnect = "remote_connect"
	EventRemoteDisconn = "remote_disconnect"
	EventStateChanged  = "state_poll"
)

// WTS 会话事件常量（winnt/wtsapi32）。
const (
	wtsConsoleConnect    = 0x1
	wtsConsoleDisconnect = 0x2
	wtsRemoteConnect     = 0x3
	wtsRemoteDisconnect  = 0x4
	wtsSessionLogon      = 0x5
	wtsSessionLogoff     = 0x6
	wtsSessionLock       = 0x7
	wtsSessionUnlock     = 0x8
)

// Event 一条会话变更事实。
type Event struct {
	Type      string
	SessionID uint32
}

const (
	wmWtsSessionChange             = 0x02B1
	notifyForAllSessions           = 1
	hwndMessage                    = ^uintptr(2) // (HWND)-3
	pmRemove                       = 0x0001
	wmDestroy                      = 0x0002
	wmClose                        = 0x0010
	errorClassAlreadyExists uint32 = 1410
)

var (
	notifyUser32 = windows.NewLazySystemDLL("user32.dll")
	notifyWTS32  = windows.NewLazySystemDLL("wtsapi32.dll")
	notifyK32    = windows.NewLazySystemDLL("kernel32.dll")

	procRegisterClassExW                 = notifyUser32.NewProc("RegisterClassExW")
	procCreateWindowExW                  = notifyUser32.NewProc("CreateWindowExW")
	procDestroyWindow                    = notifyUser32.NewProc("DestroyWindow")
	procDefWindowProcW                   = notifyUser32.NewProc("DefWindowProcW")
	procPeekMessageW                     = notifyUser32.NewProc("PeekMessageW")
	procTranslateMessage                 = notifyUser32.NewProc("TranslateMessage")
	procDispatchMessageW                 = notifyUser32.NewProc("DispatchMessageW")
	procPostQuitMessage                  = notifyUser32.NewProc("PostQuitMessage")
	procGetModuleHandleW                 = notifyK32.NewProc("GetModuleHandleW")
	procWTSRegisterSessionNotification   = notifyWTS32.NewProc("WTSRegisterSessionNotification")
	procWTSUnRegisterSessionNotification = notifyWTS32.NewProc("WTSUnRegisterSessionNotification")
)

type wndClassExW struct {
	Size       uint32
	Style      uint32
	WndProc    uintptr
	ClsExtra   int32
	WndExtra   int32
	Instance   windows.Handle
	Icon       windows.Handle
	Cursor     windows.Handle
	Background windows.Handle
	MenuName   *uint16
	ClassName  *uint16
	IconSm     windows.Handle
}

type winMsg struct {
	HWnd    windows.Handle
	Message uint32
	_       uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	PtX     int32
	PtY     int32
	_       uint32
}

type notifyWindowClass struct {
	once sync.Once
	err  error
	name *uint16
}

var (
	globalClass     notifyWindowClass
	wndProcCallback = windows.NewCallback(sessionNotifyWndProc) // 常驻防 GC 回收
	activeEvents    atomic.Pointer[chan Event]
)

func sessionNotifyWndProc(hwnd uintptr, msg uint32, wParam, lParam uintptr) uintptr {
	if msg == wmWtsSessionChange {
		if p := activeEvents.Load(); p != nil {
			if ev, ok := mapWtsEvent(uint32(wParam), uint32(lParam)); ok {
				select {
				case *p <- ev:
				default:
					// 队列满时丢弃突发中间事件，2s 状态指纹轮询兜底纠偏。
				}
			}
		}
		return 0
	}
	if msg == wmClose || msg == wmDestroy {
		_, _, _ = procPostQuitMessage.Call(0)
		return 0
	}
	r, _, _ := procDefWindowProcW.Call(hwnd, uintptr(msg), wParam, lParam)
	return r
}

func mapWtsEvent(wtsCode uint32, sessionID uint32) (Event, bool) {
	switch wtsCode {
	case wtsSessionLogon:
		return Event{Type: EventLogon, SessionID: sessionID}, true
	case wtsSessionLogoff:
		return Event{Type: EventLogoff, SessionID: sessionID}, true
	case wtsSessionLock:
		return Event{Type: EventLock, SessionID: sessionID}, true
	case wtsSessionUnlock:
		return Event{Type: EventUnlock, SessionID: sessionID}, true
	case wtsConsoleConnect:
		return Event{Type: EventConnect, SessionID: sessionID}, true
	case wtsConsoleDisconnect:
		return Event{Type: EventDisconnect, SessionID: sessionID}, true
	case wtsRemoteConnect:
		return Event{Type: EventRemoteConnect, SessionID: sessionID}, true
	case wtsRemoteDisconnect:
		return Event{Type: EventRemoteDisconn, SessionID: sessionID}, true
	default:
		return Event{}, false
	}
}

func (c *notifyWindowClass) ensure() error {
	c.once.Do(func() {
		name, err := windows.UTF16PtrFromString("ObservatorySessionNotifyWnd")
		if err != nil {
			c.err = err
			return
		}
		c.name = name
		hInst, _, _ := procGetModuleHandleW.Call(0)
		wc := wndClassExW{
			Size:      uint32(unsafe.Sizeof(wndClassExW{})),
			WndProc:   wndProcCallback,
			Instance:  windows.Handle(hInst),
			ClassName: c.name,
		}
		r, _, regErr := procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))
		if r == 0 {
			if errors.Is(regErr, syscall.Errno(errorClassAlreadyExists)) {
				return
			}
			c.err = fmt.Errorf("RegisterClassExW 失败: %w", regErr)
		}
	})
	return c.err
}

// Watcher 会话变更监听器：WM_WTSSESSION_CHANGE 消息窗口 + 周期性状态指纹核对兜底。
type Watcher struct {
	// ScopeFn 返回 capture_scope（"session"/"console"），用于状态轮询指纹比对。
	ScopeFn func() string
}

// Run 阻塞运行监听循环直到 ctx 结束；callback 在独立派发协程串行执行。
func (w *Watcher) Run(ctx context.Context, callback func(Event)) {
	if callback == nil {
		return
	}
	events := make(chan Event, 128)
	dispatchDone := make(chan struct{})
	go func() {
		defer close(dispatchDone)
		for ev := range events {
			callback(ev)
		}
	}()

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer func() {
		// 先摘 sink 再关 channel，保证不会有关闭后写入。
		activeEvents.Store(nil)
		close(events)
		<-dispatchDone
	}()

	if err := globalClass.ensure(); err != nil {
		w.pumpOnlyLoop(ctx, events)
		return
	}
	title, _ := windows.UTF16PtrFromString("obs-session-notify")
	hInst, _, _ := procGetModuleHandleW.Call(0)
	hwnd, _, _ := procCreateWindowExW.Call(
		0,
		uintptr(unsafe.Pointer(globalClass.name)),
		uintptr(unsafe.Pointer(title)),
		0,
		0, 0, 0, 0,
		hwndMessage,
		0,
		hInst,
		0,
	)
	if hwnd == 0 {
		w.pumpOnlyLoop(ctx, events)
		return
	}
	activeEvents.Store(&events)
	reg, _, _ := procWTSRegisterSessionNotification.Call(hwnd, notifyForAllSessions)

	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	var lastKey string
	if snap, err := TargetSession(w.scope()); err == nil {
		lastKey = stateKey(snap)
	}
	for {
		w.pumpMessages(hwnd)
		select {
		case <-ctx.Done():
			if reg != 0 {
				_, _, _ = procWTSUnRegisterSessionNotification.Call(hwnd)
			}
			_, _, _ = procDestroyWindow.Call(hwnd)
			return
		case <-ticker.C:
			lastKey = w.checkStateTick(lastKey, events)
		default:
			time.Sleep(100 * time.Millisecond)
		}
	}
}

// pumpOnlyLoop 在窗口创建失败（极少见的受限桌面/调试环境）时退化为纯轮询监听。
func (w *Watcher) pumpOnlyLoop(ctx context.Context, events chan Event) {
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()
	var lastKey string
	if snap, err := TargetSession(w.scope()); err == nil {
		lastKey = stateKey(snap)
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			lastKey = w.checkStateTick(lastKey, events)
		}
	}
}

func (w *Watcher) pumpMessages(hwnd uintptr) {
	var msg winMsg
	for {
		r, _, _ := procPeekMessageW.Call(uintptr(unsafe.Pointer(&msg)), hwnd, 0, 0, pmRemove)
		if r == 0 {
			return
		}
		_, _, _ = procTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
		_, _, _ = procDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
	}
}

func (w *Watcher) checkStateTick(lastKey string, events chan<- Event) string {
	snap, err := TargetSession(w.scope())
	if err != nil {
		return lastKey
	}
	key := stateKey(snap)
	if key != lastKey {
		select {
		case events <- Event{Type: EventStateChanged, SessionID: snap.SessionID}:
		default:
		}
	}
	return key
}

func (w *Watcher) scope() string {
	if w.ScopeFn == nil {
		return "session"
	}
	s := strings.TrimSpace(w.ScopeFn())
	if s == "" {
		return "session"
	}
	return s
}

func stateKey(snap Snapshot) string {
	return fmt.Sprintf("%d|%d|%d|%s|%s|%d", snap.SessionID, snap.WTSState, snap.Sessions, snap.SessionState, snap.Desktop, snap.ConsoleID)
}
