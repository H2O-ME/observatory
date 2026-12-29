package service

import (
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/H2O-ME/observatory/agent-go/internal/winproc"
)

// WatchdogTaskName 是 Go 受控端专属系统级保活计划任务（与 Python 的 \Observatory 完全独立）。
// SCM 失败恢复只能拉起“非正常退出”的服务；被人手动 sc stop、被清理工具停服、
// 或被安全策略禁用自启时 SCM 不会救。该任务每 2 分钟以 SYSTEM 运行一次轻量检查：
//   - 服务不存在 → 立即退出（卸载后绝不复活）；
//   - 存在维护暂停标记（更新 helper swap / 卸载窗口） → 立即退出；
//   - 服务启动类型非自动 → 恢复自动启动；
//   - 状态非 RUNNING / START_PENDING → sc start。
const (
	WatchdogTaskName    = Name + "Watchdog"
	MaintenanceFlagName = ".obs-maint-pause"
)

// MaintenanceFlagPath 返回维护窗口标记路径（供 update helper 与卸载流程写入）。
func MaintenanceFlagPath() string {
	pd := os.Getenv("ProgramData")
	if pd == "" {
		pd = `C:\ProgramData`
	}
	return filepath.Join(pd, "ObservatoryGo", MaintenanceFlagName)
}

// SetMaintenancePause 写入或清除维护暂停标记（看门狗在此期间绝不拉起服务）。
func SetMaintenancePause(pause bool) {
	p := MaintenanceFlagPath()
	if pause {
		_ = os.MkdirAll(filepath.Dir(p), 0o700)
		_ = os.WriteFile(p, []byte("pause\n"), 0o600)
		return
	}
	_ = os.Remove(p)
}

// WatchdogTaskXML 生成 SYSTEM 周期看门狗任务 XML（纯函数，可单测）。
func WatchdogTaskXML() string {
	// 内联命令：先看维护标记，再检查 sc qc 自启类型与 sc query 状态，只在 STOPPED 时拉起。
	// 用 sc.exe 查询文本过滤，避免启动 PowerShell（PowerShell 冷启动 ~200ms 与杀软脚本扫描开销高）。
	cmd := `cmd.exe`
	args := `/c sc.exe query ` + Name + ` >nul 2>&1 || exit /b 0 & ` +
		`if exist "%ProgramData%\ObservatoryGo\` + MaintenanceFlagName + `" exit /b 0 & ` +
		`sc.exe qc ` + Name + ` | findstr /i "AUTO_START" >nul || sc.exe config ` + Name + ` start= auto >nul 2>&1 & ` +
		`sc.exe query ` + Name + ` | findstr /i "RUNNING START_PENDING STOP_PENDING" >nul || sc.exe start ` + Name + ` >nul 2>&1`
	return `<?xml version="1.0" encoding="UTF-16"?>` + "\n" +
		`<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">` + "\n" +
		"  <RegistrationInfo>\n" +
		"    <Description>" + xmlEscape(DisplayName) + " keepalive watchdog</Description>\n" +
		"    <URI>\\" + xmlEscape(WatchdogTaskName) + "</URI>\n" +
		"  </RegistrationInfo>\n" +
		"  <Triggers>\n" +
		"    <TimeTrigger>\n" +
		"      <StartBoundary>2026-01-01T00:00:00</StartBoundary>\n" +
		"      <Repetition>\n" +
		"        <Interval>PT2M</Interval>\n" +
		"        <StopAtDurationEnd>false</StopAtDurationEnd>\n" +
		"      </Repetition>\n" +
		"      <Enabled>true</Enabled>\n" +
		"    </TimeTrigger>\n" +
		"  </Triggers>\n" +
		"  <Principals>\n" +
		`    <Principal id="Author">` + "\n" +
		"      <UserId>S-1-5-18</UserId>\n" +
		"      <RunLevel>HighestAvailable</RunLevel>\n" +
		"    </Principal>\n" +
		"  </Principals>\n" +
		"  <Settings>\n" +
		"    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>\n" +
		"    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>\n" +
		"    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>\n" +
		"    <AllowHardTerminate>true</AllowHardTerminate>\n" +
		"    <StartWhenAvailable>true</StartWhenAvailable>\n" +
		"    <ExecutionTimeLimit>PT1M</ExecutionTimeLimit>\n" +
		"    <Enabled>true</Enabled>\n" +
		"  </Settings>\n" +
		`  <Actions Context="Author">` + "\n" +
		"    <Exec>\n" +
		"      <Command>" + xmlEscape(cmd) + "</Command>\n" +
		"      <Arguments>" + xmlEscape(args) + "</Arguments>\n" +
		"    </Exec>\n" +
		"  </Actions>\n" +
		"</Task>\n"
}

// InstallWatchdog 注册/覆盖周期保活计划任务。失败只记日志返回 false，不影响服务安装主路径。
func InstallWatchdog(tmpDir string) bool {
	if strings.TrimSpace(tmpDir) == "" {
		tmpDir = os.TempDir()
	}
	xmlPath := filepath.Join(tmpDir, WatchdogTaskName+".xml")
	if err := os.WriteFile(xmlPath, encodeUTF16LE(WatchdogTaskXML()), 0o600); err != nil {
		return false
	}
	defer os.Remove(xmlPath)
	out, code, err := winproc.RunExe(
		system32Exe("schtasks.exe"),
		[]string{"/Create", "/TN", WatchdogTaskName, "/XML", xmlPath, "/F"},
		30*time.Second,
	)
	if err != nil || code != 0 {
		return false
	}
	_ = out
	return true
}

// RemoveWatchdog 卸载服务时移除保活任务并清理维护标记（best-effort，绝不阻塞卸载）。
func RemoveWatchdog() {
	_, _, _ = winproc.RunExe(
		system32Exe("schtasks.exe"),
		[]string{"/Delete", "/TN", WatchdogTaskName, "/F"},
		15*time.Second,
	)
	_ = os.Remove(MaintenanceFlagPath())
}
