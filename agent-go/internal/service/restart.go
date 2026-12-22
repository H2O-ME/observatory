// 受控端重启机制：SCM 失败恢复 + 一次性计划任务（win/service.py
// commit_restart / register_restart_task / restart_task_xml 的 Go 对齐）。
//
// restart_agent 必须先确认至少一个重启机制登记成功，再回执并退出进程；
// 退出用非 0 退出码（不向 SCM 报 STOPPED），让失败恢复动作把服务拉起来，
// 一次性计划任务（sc.exe start）作为第二重保障。
package service

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/windows"

	"github.com/H2O-ME/observatory/agent-go/internal/winproc"
)

const (
	// RestartDelayS 计划任务启动延迟（与 Python plan_restart 默认 10s 一致）。
	RestartDelayS = 10 * time.Second
	// restartTaskTTL 计划任务过期自删窗口（DeleteExpiredTaskAfter=PT2M）。
	restartTaskTTL = 2 * time.Minute
	// restartTaskMins 任务时间窗限制。
	restartTaskMinS = 1
	restartTaskMaxS = 3600
)

// RestartPlan 一次性重启任务的纯数据描述（便于单测）。
type RestartPlan struct {
	TaskName      string
	StartBoundary string
	EndBoundary   string
	Action        []string
	Description   string
}

// PlanRestart 规划一个秒级一次性重启任务；delay 限制在 1..3600 秒。
// now 必须是本地时间（Task Scheduler 的 StartBoundary 不带时区）。
func PlanRestart(now time.Time, delay time.Duration) (RestartPlan, error) {
	seconds := int(delay / time.Second)
	if seconds < restartTaskMinS || seconds > restartTaskMaxS {
		return RestartPlan{}, fmt.Errorf("delay 必须在 1..3600 秒之间，收到 %s", delay)
	}
	boundary := now.Truncate(time.Second).Add(time.Duration(seconds) * time.Second)
	return RestartPlan{
		TaskName:      Name + "-Restart",
		StartBoundary: boundary.Format("2006-01-02T15:04:05"),
		EndBoundary:   boundary.Add(restartTaskTTL).Format("2006-01-02T15:04:05"),
		Action:        []string{"sc.exe", "start", Name},
		Description:   "One-shot restart of " + DisplayName,
	}, nil
}

// quoteArg 按 Windows 命令行规则给含空白的参数加引号。
func quoteArg(value string) string {
	if value == "" || strings.ContainsAny(value, " \t\"") {
		return `"` + strings.ReplaceAll(value, `"`, `\"`) + `"`
	}
	return value
}

func xmlEscape(value string) string {
	return strings.NewReplacer(
		"&", "&amp;",
		"<", "&lt;",
		">", "&gt;",
		`"`, "&quot;",
	).Replace(value)
}

// RestartTaskXML 生成 schtasks /Create /XML 所需的最小任务定义（对齐 Python
// restart_task_xml：SYSTEM 身份、HighestAvailable、EndBoundary 与自删 TTL）。
func RestartTaskXML(plan RestartPlan) string {
	arguments := make([]string, 0, len(plan.Action))
	if len(plan.Action) > 1 {
		for _, part := range plan.Action[1:] {
			arguments = append(arguments, quoteArg(part))
		}
	}
	command := ""
	if len(plan.Action) > 0 {
		command = plan.Action[0]
	}
	args := strings.Join(arguments, " ")
	return `<?xml version="1.0" encoding="UTF-16"?>` + "\n" +
		`<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">` + "\n" +
		"  <RegistrationInfo>\n" +
		"    <Description>" + xmlEscape(plan.Description) + "</Description>\n" +
		"    <URI>\\" + xmlEscape(plan.TaskName) + "</URI>\n" +
		"  </RegistrationInfo>\n" +
		"  <Triggers>\n" +
		"    <TimeTrigger>\n" +
		"      <StartBoundary>" + plan.StartBoundary + "</StartBoundary>\n" +
		"      <EndBoundary>" + plan.EndBoundary + "</EndBoundary>\n" +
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
		"    <ExecutionTimeLimit>PT2M</ExecutionTimeLimit>\n" +
		"    <DeleteExpiredTaskAfter>PT2M</DeleteExpiredTaskAfter>\n" +
		"    <Enabled>true</Enabled>\n" +
		"  </Settings>\n" +
		`  <Actions Context="Author">` + "\n" +
		"    <Exec>\n" +
		"      <Command>" + xmlEscape(command) + "</Command>\n" +
		"      <Arguments>" + xmlEscape(args) + "</Arguments>\n" +
		"    </Exec>\n" +
		"  </Actions>\n" +
		"</Task>\n"
}

// encodeUTF16LE 写 Windows 任务计划 XML（UTF-16 LE + BOM，同 Python encoding="utf-16"）。
func encodeUTF16LE(text string) []byte {
	runes := []rune(text)
	out := make([]byte, 0, 2+len(runes)*2)
	out = append(out, 0xFF, 0xFE)
	for _, r := range runes {
		u := uint16(r)
		if r > 0xFFFF {
			// 非 BMP 字符（本文件不会出现）按替换符处理，保证 UTF-16 合法。
			u = 0xFFFD
		}
		out = append(out, byte(u), byte(u>>8))
	}
	return out
}

func system32Exe(name string) string {
	root := os.Getenv("SystemRoot")
	if root == "" {
		root = `C:\Windows`
	}
	return filepath.Join(root, "System32", name)
}

// RegisterRestartTask 用 schtasks.exe /Create /XML 注册一次性任务，返回是否成功。
// 失败只记日志返回 false（调用方还有 SCM recovery 主路径），绝不 panic。
func RegisterRestartTask(plan RestartPlan, tmpDir string) bool {
	if tmpDir == "" {
		tmpDir = os.TempDir()
	}
	if err := os.MkdirAll(tmpDir, 0o700); err != nil {
		log.Printf("register restart task: mkdir %s failed: %v", tmpDir, err)
		return false
	}
	xmlPath := filepath.Join(tmpDir, plan.TaskName+".xml")
	if err := os.WriteFile(xmlPath, encodeUTF16LE(RestartTaskXML(plan)), 0o600); err != nil {
		log.Printf("register restart task: write xml failed: %v", err)
		return false
	}
	defer os.Remove(xmlPath)
	output, code, err := winproc.RunExe(
		system32Exe("schtasks.exe"),
		[]string{"/Create", "/TN", plan.TaskName, "/XML", xmlPath, "/F"},
		60*time.Second,
	)
	if err != nil {
		log.Printf("register restart task failed: %v", err)
		return false
	}
	if code != 0 {
		log.Printf("schtasks rejected restart task %s (rc=%d): %s", plan.TaskName, code, output)
		return false
	}
	return true
}

// EnsureRecovery 重新确认服务失败恢复动作（A2 主机制）；失败返回 false。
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

// CommitRestart 只做提交：登记计划任务 + SCM 失败恢复，返回两者真实结果。
func CommitRestart(tmpDir string, now time.Time, delay time.Duration) (registered bool, recovery bool) {
	plan, err := PlanRestart(now, delay)
	if err == nil {
		registered = RegisterRestartTask(plan, tmpDir)
	}
	recovery = EnsureRecovery()
	return registered, recovery
}
