//go:build windows

package session

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// 会话变更事件类型（随 Watcher 回调推送，字符串便于日志与单测阅读）。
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

// statePollInterval 会话状态指纹轮询间隔。
// 纯定时器轮询（不再注册 Win32 消息窗口/系统回调），1s 节奏检测延迟 <= 2s。
const statePollInterval = time.Second

// Event 一条会话变更事实。
type Event struct {
	Type      string
	SessionID uint32
}

// Watcher 会话变更监听器：周期轮询会话/桌面状态指纹，指纹变化时推送事件。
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
	defer func() {
		// 轮询协程退出后先关 channel，再等待派发协程收敛，保证不会有关闭后写入。
		close(events)
		<-dispatchDone
	}()

	ticker := time.NewTicker(statePollInterval)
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
			// 队列满时丢弃突发中间事件，下一轮轮询会继续比对并纠偏。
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
