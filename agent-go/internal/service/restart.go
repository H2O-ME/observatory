// 受控端重启机制：纯 SCM 失败恢复（win/service.py 的 scm-recovery 主路径）。
//
// restart_agent 先确保 SCM recovery（含非崩溃退出恢复标志）生效，回执发出后
// 以非 0 退出码退出进程，由 Windows SCM 自动拉起。
// 不再创建任何一次性计划任务（schtasks /Create 会触发 Defender 持久化驻留检测）。
package service

import (
	"log"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

func system32Exe(name string) string {
	root := os.Getenv("SystemRoot")
	if root == "" {
		root = `C:\Windows`
	}
	return filepath.Join(root, "System32", name)
}

// EnsureRecovery 重新确认服务失败恢复动作（含非崩溃退出恢复标志）；失败返回 false。
func EnsureRecovery() bool {
	s, cleanup, err := openService(windows.SERVICE_ALL_ACCESS)
	if err != nil {
		log.Printf("ensure recovery: open service failed: %v", err)
		return false
	}
	defer cleanup()
	if err := configureRecovery(s); err != nil {
		log.Printf("ensure recovery: %v", err)
		return false
	}
	return true
}

// CommitRestart 确保 SCM 失败恢复生效；Registered 恒 false（不再注册计划任务）。
func CommitRestart() (registered bool, recovery bool) {
	return false, EnsureRecovery()
}
