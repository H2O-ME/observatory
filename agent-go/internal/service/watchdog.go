package service

import (
	"time"

	"golang.org/x/sys/windows"

	"github.com/H2O-ME/observatory/agent-go/internal/winproc"
)

// LegacyWatchdogTaskName 是 0.3.60 曾短暂引入的周期计划任务看门狗名称。
// 实测 Windows Defender 行为引擎会把该「SYSTEM 每 2 分钟 sc start 持久化拉起」
// 行为判为 Behavior:Win32/Persistence.A!ml，连带删除服务与 exe。
// 因此彻底取消计划任务保活，回归 SCM 原生自启 + 失败恢复（5s/15s/60s），
// 启动时仅清理一次历史残留任务，保证受控端零额外持久化计划任务。
const LegacyWatchdogTaskName = Name + "Watchdog"

// LegacyRestartTaskName 是旧版 restart_agent 曾注册的一次性重启任务名。
const LegacyRestartTaskName = Name + "-Restart"

// RemoveLegacyWatchdog best-effort 删除旧版计划任务并兜底非崩溃恢复标志；绝不创建任何计划任务。
//
// 仅允许安装器/更新 helper 调用（含服务安装/卸载清理路径）；运行期 agent 主循环
// 不应再调用（app.go 中的运行期调用已移除），避免运行期 schtasks 清理被 Defender
// 判为持久化驻留行为。
func RemoveLegacyWatchdog() {
	for _, name := range []string{LegacyWatchdogTaskName, LegacyRestartTaskName} {
		_, _, _ = winproc.RunExe(
			system32Exe("schtasks.exe"),
			[]string{"/Delete", "/TN", name, "/F"},
			10*time.Second,
		)
	}
	// 仅请求 QUERY_CONFIG | CHANGE_CONFIG 权限，避免非管理员上下文因 ALL_ACCESS 失败。
	if s, cleanup, err := openService(windows.SERVICE_CHANGE_CONFIG | windows.SERVICE_QUERY_CONFIG); err == nil {
		_ = s.SetRecoveryActionsOnNonCrashFailures(true)
		s.Close()
		cleanup()
	}
}
