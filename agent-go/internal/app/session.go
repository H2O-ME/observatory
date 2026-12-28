// 会话/桌面状态同步与 WTS 会话变更事件响应（锁屏/解锁/登录/注销/远程连接）。
package app

import (
	"context"
	"fmt"
	"time"

	"github.com/H2O-ME/observatory/agent-go/internal/capture"
	"github.com/H2O-ME/observatory/agent-go/internal/session"
)

func settingBoolDefault(values map[string]any, key string, def bool) bool {
	if values == nil {
		return def
	}
	v, ok := values[key]
	if !ok || v == nil {
		return def
	}
	switch b := v.(type) {
	case bool:
		return b
	case string:
		switch b {
		case "true", "1", "yes", "on", "True":
			return true
		case "false", "0", "no", "off", "False":
			return false
		}
	case float64:
		return b != 0
	case int:
		return b != 0
	}
	return def
}

func (a *App) captureScopeValue() string {
	v, _ := a.captureScope.Load().(string)
	if v == "" {
		return "session"
	}
	return v
}

// probeSessionSnapshot 非阻塞读取当前会话/桌面快照（WTS 调用均在 1ms 量级）。
func (a *App) probeSessionSnapshot() session.Snapshot {
	if a.localSession {
		return session.LocalSnapshot()
	}
	snap, err := session.TargetSession(a.captureScopeValue())
	if err != nil {
		return session.Snapshot{SessionState: session.StateNoSession}
	}
	return snap
}

// applySessionSnapshot 把快照写进采集健康，并在状态变化时返回 true。
func (a *App) applySessionSnapshot(snap session.Snapshot) bool {
	sessionID := int(snap.SessionID)
	var workers []int
	if sessionID != 0 {
		workers = []int{sessionID}
	}
	if a.captureEngine != nil {
		a.captureEngine.UpdateSessionInfo(snap.SessionState, snap.Desktop, sessionID, snap.Sessions, workers)
	}
	key := fmt.Sprintf("%d|%s|%s|%d", sessionID, snap.SessionState, snap.Desktop, snap.Sessions)
	a.sessSnapMu.Lock()
	changed := a.sessSnapKey != "" && a.sessSnapKey != key
	a.sessSnapKey = key
	a.sessSnapMu.Unlock()
	return changed
}

// startSessionWatcher 启动会话事件监听（锁屏/解锁/登录/注销/断开/重连 + 2s 指纹兜底）。
func (a *App) startSessionWatcher(ctx context.Context) {
	// 首次立即同步一次，让 hello/首轮心跳就带有正确的会话状态。
	snap := a.probeSessionSnapshot()
	a.applySessionSnapshot(snap)
	a.maybeAutoUnlock(snap)
	w := &session.Watcher{ScopeFn: a.captureScopeValue}
	go w.Run(ctx, a.handleSessionEvent)
}

// handleSessionEvent 在 watcher 单派发协程中串行调用。
func (a *App) handleSessionEvent(ev session.Event) {
	if a.captureEngine == nil {
		return
	}
	switch ev.Type {
	case session.EventUnlock, session.EventLogon, session.EventConnect, session.EventRemoteConnect:
		// 桌面恢复可采集：清失败退避与旧指纹，立刻唤醒抓首帧。
		a.captureEngine.HandleSessionEvent(ev.Type)
		a.applySessionSnapshot(a.probeSessionSnapshot())
		a.wakeCapture()
		a.requestHeartbeatSoon()
	case session.EventLock, session.EventLogoff, session.EventDisconnect, session.EventRemoteDisconn:
		// 锁屏/断开：清静止指纹让周期采集立即按新桌面重抓（锁屏画面或策略提示）。
		a.captureEngine.HandleSessionEvent(ev.Type)
		a.applySessionSnapshot(a.probeSessionSnapshot())
		a.wakeCapture()
		a.requestHeartbeatSoon()
	default:
		// state_poll 兜底：仅在快照确实变化时重置指纹并唤醒。
		if a.applySessionSnapshot(a.probeSessionSnapshot()) {
			a.captureEngine.HandleSessionEvent("state_poll")
			a.wakeCapture()
			a.requestHeartbeatSoon()
		}
	}
	a.maybeAutoUnlock(a.probeSessionSnapshot())
}

// onControlCaptureMeta 控制流 helper 上报真实桌面/后端变化（drainStderr goroutine 调用）。
func (a *App) onControlCaptureMeta(meta capture.CaptureMeta) {
	m := meta
	a.liveControlMeta.Store(&m)
	if a.captureEngine != nil && meta.SessionState != "" {
		// 锁屏/桌面状态立即体现在 state.capture，同时保留已知的会话数量与 workers。
		a.captureEngine.UpdateControlMetaState(meta.SessionState, meta.Desktop, int(meta.SessionID))
	}
	a.requestHeartbeatSoon()
}

// requestHeartbeatSoon 防抖请求一次即时心跳：突发锁屏/解锁事件最多合并为一次立即发送
// + 一次 1.5s 后的尾随发送，既不丢最终状态也不打爆链路。
func (a *App) requestHeartbeatSoon() {
	const minInterval = 1500 * time.Millisecond
	a.hbReqMu.Lock()
	now := time.Now()
	if a.lastHBReq.IsZero() || now.Sub(a.lastHBReq) >= minInterval {
		a.lastHBReq = now
		a.hbReqPending = false
		a.hbReqMu.Unlock()
		if a.Link != nil {
			a.Link.RequestHeartbeat()
		}
		return
	}
	if a.hbReqPending {
		a.hbReqMu.Unlock()
		return
	}
	a.hbReqPending = true
	wait := minInterval - now.Sub(a.lastHBReq)
	a.hbReqMu.Unlock()

	time.AfterFunc(wait, func() {
		a.hbReqMu.Lock()
		a.hbReqPending = false
		a.lastHBReq = time.Now()
		a.hbReqMu.Unlock()
		if a.Link != nil {
			a.Link.RequestHeartbeat()
		}
	})
}
