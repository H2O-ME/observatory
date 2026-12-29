// 受控端重启机制：纯 SCM 主动拉起（win/service.py 的 scm-recovery 主路径）。
//
// restart_agent 先确保 SCM recovery（含非崩溃恢复标志）生效，再起一个不依赖
// 父进程生命周期的短命 detached 拉起器（循环 sc start），父进程随后以正常退出码 0
// 退出。不触发 SCM 失败退避（失败次数在 24h 内累计会把延迟卡在 60s 档），
// 也不创建任何 schtasks 计划任务（避免 Defender 持久化驻留检测）。
package service

import (
	"log"
	"os"
	"path/filepath"
	"unsafe"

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

// scheduleSCMStart 拉起一个不继承控制台/句柄、无日志文件的短命 detached cmd 子进程：
// 等 3 秒让主进程退出回执，然后最多尝试 5 次 sc start（服务已在跑时 sc start 返回 1056 无害）。
// 返回是否成功创建拉起进程。
func scheduleSCMStart() bool {
	cmdExe := system32Exe("cmd.exe")
	script := "timeout /t 3 /nobreak >nul & for /L %i in (1,1,5) do (sc start " + Name + " >nul 2>&1 & timeout /t 2 /nobreak >nul)"
	cmdLine, err := windows.UTF16PtrFromString(cmdExe + ` /c "` + script + `"`)
	if err != nil {
		return false
	}
	appName, _ := windows.UTF16PtrFromString(cmdExe)
	var si windows.StartupInfo
	si.Cb = uint32(unsafe.Sizeof(si))
	var pi windows.ProcessInformation
	flags := uint32(windows.CREATE_NO_WINDOW | windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_UNICODE_ENVIRONMENT)
	err = windows.CreateProcess(appName, cmdLine, nil, nil, false, flags, nil, nil, &si, &pi)
	if err != nil {
		log.Printf("schedule sc start failed: %v", err)
		return false
	}
	_ = windows.CloseHandle(pi.Thread)
	_ = windows.CloseHandle(pi.Process)
	return true
}

// CommitRestart 先确保 SCM 崩溃恢复已配置，再安排一次性 sc start 主动拉起；绝不建计划任务。
func CommitRestart() (registered bool, recovery bool) {
	recovery = EnsureRecovery()
	scheduled := scheduleSCMStart()
	return scheduled, recovery
}
