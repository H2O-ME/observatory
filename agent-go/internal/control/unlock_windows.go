// 锁屏自动/手动空密码解锁 helper（--unlock-once）。
//
// 由服务进程跨会话拉进目标会话的 winsta0\Winlogon 桌面运行：
//  1. 确认当前确有已登录用户且处于非 Default 的锁屏安全桌面；
//  2. 排除 UAC 安全桌面（consent.exe），避免回车误触 UAC 对话框；
//  3. 发送回车序列：第一次唤出/聚焦登录框，第二次提交空密码；每次后重查
//     输入桌面，已回到 Default 就立即结束（不额外向桌面注入按键）。
package control

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/H2O-ME/observatory/agent-go/internal/session"
)

const (
	vkReturn        = 0x0D
	unlockEnterWait = 800 * time.Millisecond
	unlockMaxTries  = 2
)

// unlockDecision 判断当前快照/进程是否适合发送空密码回车（纯逻辑，可单测）。
func unlockDecision(snap session.Snapshot, procs map[string]bool) (bool, string) {
	if snap.SessionID == 0 {
		return false, "无可用会话"
	}
	if strings.TrimSpace(snap.Username) == "" {
		return false, "无已登录用户会话"
	}
	if snap.Desktop == "" || strings.EqualFold(snap.Desktop, session.DefaultDesktop) {
		return false, "桌面已处于 Default"
	}
	if procs["consent.exe"] {
		return false, "检测到 UAC 安全桌面（consent.exe）"
	}
	if !procs["logonui.exe"] && !(snap.LockKnown && snap.Locked) {
		return false, "未检测到锁屏界面（logonui.exe）"
	}
	return true, ""
}

// sendUnlockEnter 向当前输入桌面发送一次真实 VK 回车。
func sendUnlockEnter(state *InputState) error {
	if !state.HandleEvent(map[string]any{"kind": "key", "code": float64(vkReturn), "down": true}) {
		return errors.New("发送回车按下失败")
	}
	if !state.HandleEvent(map[string]any{"kind": "key", "code": float64(vkReturn), "down": false}) {
		return errors.New("发送回车抬起失败")
	}
	return nil
}

// RunUnlockOnce 执行一次空密码解锁尝试；只发回车，不涉及任何密码存储。
func RunUnlockOnce(stderr io.Writer) error {
	snap := session.LocalSnapshot()
	procs := session.SessionProcessNames(snap.SessionID)
	ok, reason := unlockDecision(snap, procs)
	if !ok {
		fmt.Fprintln(stderr, "自动解锁跳过："+reason)
		return nil
	}
	state := NewInputState()
	defer state.ReleaseAll()
	for attempt := 0; attempt < unlockMaxTries; attempt++ {
		if err := sendUnlockEnter(state); err != nil {
			return err
		}
		time.Sleep(unlockEnterWait)
		if after := session.LocalSnapshot(); strings.EqualFold(after.Desktop, session.DefaultDesktop) {
			fmt.Fprintln(stderr, "自动解锁成功：已回到 Default 桌面")
			return nil
		}
	}
	fmt.Fprintln(stderr, "自动解锁未完成：账号可能设有密码，需手动输入密码解锁")
	return nil
}
