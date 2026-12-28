// 锁屏自动空密码解锁：会话状态进入锁屏/断开的安全桌面时，拉起 --unlock-once
// helper（跨会话进入目标用户会话）发送回车；一次锁屏只尝试一次，密码账号失败
// 后等待人工手动解锁，不会循环刷回车。
package app

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"time"

	"github.com/H2O-ME/observatory/agent-go/internal/capture"
	"github.com/H2O-ME/observatory/agent-go/internal/session"
)

const autoUnlockHelperTimeout = 10 * time.Second

// shouldAutoUnlock 判断会话快照是否触发一次锁屏自动解锁尝试（纯逻辑，可单测）。
// 只在“有已登录用户 + 非 Default 安全桌面/锁屏/断开会话”时触发；登录界面
// （无用户名）与普通桌面不触发，UAC 安全桌面最终由 helper 的 consent.exe 检查跳过。
func shouldAutoUnlock(snap session.Snapshot, enabled bool) bool {
	if !enabled || !snap.UserSession || snap.SessionID == 0 {
		return false
	}
	switch snap.SessionState {
	case session.StateLocked, session.StateSecureDesktop, session.StateDisconnected:
		return true
	}
	return snap.Desktop != "" && !strings.EqualFold(snap.Desktop, session.DefaultDesktop)
}

// maybeAutoUnlock 会话快照变化或配置打开时调用；按锁屏 episode 去重。
// 会话快照探测不到锁屏（如 RDP 断开后 WTS 状态为 Disconnected、Locked 标志未知）
// 时，用采集健康里的真实输入桌面（Winlogon）兜底触发；是否真的发送
// 回车由 --unlock-once helper 内的 logonui/consent 守卫二次确认。
func (a *App) maybeAutoUnlock(snap session.Snapshot) {
	enabled := a.autoUnlock.Load()
	trigger := false
	sessionID := snap.SessionID
	state := snap.SessionState
	desktop := snap.Desktop
	// 采集健康里的真实输入桌面（Winlogon）优先：RDP 断开会话上
	// WTS 快照可能误报 Active/Default，但 helper 抓屏元数据仍能看到锁屏桌面。
	if enabled && a.captureEngine != nil {
		if h := a.captureEngine.Health(); h.SessionID > 0 &&
			h.Desktop != "" && !strings.EqualFold(h.Desktop, session.DefaultDesktop) {
			trigger = true
			sessionID = uint32(h.SessionID)
			state = h.SessionState
			desktop = h.Desktop
		}
	}
	if !trigger && enabled && shouldAutoUnlock(snap, enabled) {
		trigger = true
	}
	if !trigger {
		a.autoUnlockMu.Lock()
		a.autoUnlockKey = ""
		a.autoUnlockMu.Unlock()
		return
	}
	key := fmt.Sprintf("%d|%s|%s", sessionID, state, desktop)
	a.autoUnlockMu.Lock()
	if a.autoUnlockRunning || a.autoUnlockKey == key {
		a.autoUnlockMu.Unlock()
		return
	}
	a.autoUnlockKey = key
	a.autoUnlockRunning = true
	a.autoUnlockMu.Unlock()
	go a.runAutoUnlock(key)
}

// checkAutoUnlock 主动重查当前会话快照（auto_unlock_enabled 刚被打开时）。
func (a *App) checkAutoUnlock() {
	if !a.autoUnlock.Load() {
		return
	}
	a.maybeAutoUnlock(a.probeSessionSnapshot())
}

// autoUnlockLoop 2s 周期兜底：启动时首帧采集尚未产出元数据、锁屏后 WTS
// 事件缺失或快照 Desktop 失真的场景（RDP 断开会话）也能在看采集健康后触发。
func (a *App) autoUnlockLoop(ctx context.Context) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if a.autoUnlock.Load() {
				a.maybeAutoUnlock(a.probeSessionSnapshot())
			}
		}
	}
}

// runAutoUnlock 跨会话启动 --unlock-once helper 并记录结果。
func (a *App) runAutoUnlock(key string) {
	defer func() {
		a.autoUnlockMu.Lock()
		a.autoUnlockRunning = false
		a.autoUnlockMu.Unlock()
	}()
	if !a.autoUnlock.Load() {
		return
	}
	exePath, err := os.Executable()
	if err != nil {
		log.Printf("锁屏自动解锁：获取可执行路径失败: %v", err)
		return
	}
	log.Printf("锁屏自动解锁：启动解锁 helper（会话 %s）", key)
	proc, err := capture.StartUserProcessScope(
		exePath,
		[]string{"--unlock-once"},
		a.localSession,
		a.captureScopeValue(),
	)
	if err != nil {
		log.Printf("锁屏自动解锁：启动 helper 失败: %v", err)
		return
	}
	_ = proc.CloseStdin()
	stderrCh := make(chan string, 1)
	go func() {
		blob, _ := io.ReadAll(io.LimitReader(proc.Stderr, 8192))
		stderrCh <- strings.TrimSpace(string(blob))
	}()
	select {
	case <-proc.Done():
		var msg string
		select {
		case msg = <-stderrCh:
		case <-time.After(500 * time.Millisecond):
		}
		if msg != "" {
			log.Printf("锁屏自动解锁：%s", msg)
		} else if perr := proc.Err(); perr != nil {
			log.Printf("锁屏自动解锁：helper 退出异常: %v", perr)
		}
	case <-time.After(autoUnlockHelperTimeout):
		proc.Kill()
		log.Printf("锁屏自动解锁：helper 超时已结束")
	}
}
