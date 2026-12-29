// Package lifecycle 受控端生命周期命令：log_tail / reload_config /
// restart_agent / reboot / poweroff（agent Python runtime.py 同名处理器对齐）。
//
// 语义要点：
//   - log_tail：读 agent.log 尾部，返回 {"lines": [...]}；role=agent 读
//     LogPath，role=worker-<n> 按 %SystemDrive%\Users\*\AppData\Local\
//     Observatory\logs\worker-<n>.log 查找存在文件（对齐 Python
//     runtime.py:1465-1487）；其他角色或非法角色按 BAD_REQUEST 拒绝。
//   - reload_config：返回当前生效设置快照 {"config": {...}}（Python 同语义）。
//   - restart_agent：先确保 SCM failure recovery（含非崩溃恢复标志）生效，
//     成功后回执并以非 0 退出码退出，交给 SCM 重启（不使用计划任务）。
//   - reboot / poweroff：同步执行 shutdown.exe /r|/s /t 5，按真实退出码回执；
//     失败额外上报 power_failed 事件（破坏性动作必须可观测）。
package lifecycle

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/H2O-ME/observatory/agent-go/internal/command"
	"github.com/H2O-ME/observatory/agent-go/internal/winproc"
)

// DefaultTailLines / MaxTailLines 与 Python log_tail 及服务端校验一致。
const (
	DefaultTailLines = 200
	MaxTailLines     = 5000
	tailBlockBytes   = 256 * 1024
	defaultFlushWait = 1500 * time.Millisecond
	defaultPowerWait = 30 * time.Second
)

var (
	roleRE       = regexp.MustCompile(`^[A-Za-z0-9._-]{1,40}$`)
	workerRoleRE = regexp.MustCompile(`^worker-(\d+)$`)
)

// RestartOutcome 重启机制提交结果（对应 Python commit_restart 返回）。
type RestartOutcome struct {
	Registered bool // 一次性计划任务
	Recovery   bool // SCM 失败恢复
}

// Options 生命周期命令处理器的注入面。
type Options struct {
	// LogPath agent 日志文件路径。
	LogPath string
	// ConfigSnapshot 返回当前生效设置快照（线程安全拷贝）。
	ConfigSnapshot func() map[string]any
	// RestartBlocker 返回非空原因时拒绝 restart_agent（更新/卸载进行中）。
	// 对齐 Python F34g：更新中重启会把后台更新任务与 helper 状态一起带走。
	RestartBlocker func() string
	// CommitRestart 登记重启机制；至少一个为 true 才算提交成功。
	CommitRestart func() (RestartOutcome, error)
	// Exit 退出进程（生产 os.Exit）；收到 1 表示异常退出让 SCM recovery 接管。
	Exit func(code int)
	// FlushWait 回执发出后的退出等待（默认 1.5s；Python RESULT_FLUSH_S=1.0s）。
	FlushWait time.Duration
	// RunPower 执行重关机（测试注入）；默认调 shutdown.exe。
	RunPower func(reboot bool, timeout time.Duration) (string, error)
	// Emit 上报事件（power_failed 等）。
	Emit func(event string, data map[string]any)
	// Now 时钟注入（默认 time.Now）。
	Now func() time.Time
}

// Register 把 5 个生命周期命令处理器注册进 dispatcher。
func Register(d *command.Dispatcher, opts Options) {
	if d == nil {
		return
	}
	if opts.Exit == nil {
		opts.Exit = os.Exit
	}
	if opts.FlushWait <= 0 {
		opts.FlushWait = defaultFlushWait
	}
	if opts.RunPower == nil {
		opts.RunPower = runShutdown
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	d.Register("log_tail", func(cmd *command.Command) *command.Result {
		return handleLogTail(cmd, opts)
	})
	d.Register("reload_config", func(_ *command.Command) *command.Result {
		return handleReloadConfig(opts)
	})
	d.Register("restart_agent", func(_ *command.Command) *command.Result {
		return handleRestartAgent(opts)
	})
	d.Register("reboot", func(cmd *command.Command) *command.Result {
		return handlePower(cmd, true, opts)
	})
	d.Register("poweroff", func(cmd *command.Command) *command.Result {
		return handlePower(cmd, false, opts)
	})
}

func handleLogTail(cmd *command.Command, opts Options) *command.Result {
	lines := clampLines(intValue(cmd.Payload["lines"], DefaultTailLines))
	rawRole := stringValue(cmd.Payload["role"])
	if rawRole == "" {
		rawRole = "agent"
	}
	role := strings.TrimSpace(rawRole)
	if !roleRE.MatchString(role) {
		return &command.Result{
			OK:        false,
			Error:     fmt.Sprintf("非法的日志角色: %q", role),
			ErrorCode: command.ERROR_BAD_REQUEST,
		}
	}
	if role == "agent" {
		output, err := ReadTail(opts.LogPath, lines)
		if err != nil {
			log.Printf("读取日志尾部失败 %s: %v", opts.LogPath, err)
			return &command.Result{OK: true, Result: map[string]any{"lines": []string{}}}
		}
		return &command.Result{OK: true, Result: map[string]any{"lines": output}}
	}
	matched := workerRoleRE.FindStringSubmatch(role)
	if matched == nil {
		return &command.Result{
			OK:        false,
			Error:     fmt.Sprintf("不支持的日志角色: %q", role),
			ErrorCode: command.ERROR_BAD_REQUEST,
		}
	}
	sessionID, err := strconv.Atoi(matched[1])
	if err != nil {
		return &command.Result{
			OK:        false,
			Error:     fmt.Sprintf("非法的日志角色: %q", role),
			ErrorCode: command.ERROR_BAD_REQUEST,
		}
	}
	output := []string{}
	for _, candidate := range workerLogCandidates(sessionID) {
		tail, readErr := ReadTail(candidate, lines)
		if readErr != nil {
			log.Printf("读取 worker 日志尾部失败 %s: %v", candidate, readErr)
			continue
		}
		if len(tail) > 0 {
			output = tail
			break
		}
	}
	return &command.Result{OK: true, Result: map[string]any{"lines": output}}
}

// workerLogCandidates 返回 worker-<n> 日志候选路径：对齐 Python 用户 profile
// 还原思路，在 %SystemDrive%\Users\*\AppData\Local\Observatory\logs\ 下查找
// 存在的 worker-<n>.log（SystemDrive 缺失时回退 C:）。
func workerLogCandidates(sessionID int) []string {
	drive := strings.TrimSpace(os.Getenv("SystemDrive"))
	if drive == "" {
		drive = "C:"
	}
	pattern := filepath.Join(
		drive, "Users", "*", "AppData", "Local", "Observatory", "logs",
		fmt.Sprintf("worker-%d.log", sessionID),
	)
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(matches))
	for _, match := range matches {
		if info, statErr := os.Stat(match); statErr == nil && info.Mode().IsRegular() {
			out = append(out, match)
		}
	}
	return out
}

func handleReloadConfig(opts Options) *command.Result {
	snapshot := map[string]any{}
	if opts.ConfigSnapshot != nil {
		snapshot = opts.ConfigSnapshot()
	}
	return &command.Result{OK: true, Result: map[string]any{"config": snapshot}}
}

func handleRestartAgent(opts Options) *command.Result {
	if opts.RestartBlocker != nil {
		if reason := strings.TrimSpace(opts.RestartBlocker()); reason != "" {
			log.Printf("拒绝 restart_agent：%s", reason)
			return &command.Result{OK: false, Error: reason, ErrorCode: command.ERROR_BAD_REQUEST}
		}
	}
	if opts.CommitRestart == nil {
		return &command.Result{OK: false, Error: "重启组件不可用", ErrorCode: command.ERROR_INTERNAL}
	}
	outcome, err := opts.CommitRestart()
	if err != nil {
		log.Printf("重启提交失败：%v", err)
		return &command.Result{
			OK:        false,
			Error:     "重启提交失败: " + err.Error(),
			ErrorCode: command.ERROR_INTERNAL,
		}
	}
	mechanisms := make([]string, 0, 2)
	if outcome.Recovery {
		mechanisms = append(mechanisms, "scm-recovery")
	}
	if outcome.Registered {
		mechanisms = append(mechanisms, "scm-start")
	}
	sort.Strings(mechanisms)
	if len(mechanisms) == 0 {
		return &command.Result{
			OK:        false,
			Error:     "无法注册任何重启机制（sc start 拉起器与 SCM recovery 都失败），未重启",
			ErrorCode: command.ERROR_INTERNAL,
		}
	}
	delay := opts.FlushWait
	if delay <= 0 {
		delay = defaultFlushWait
	}
	exit := opts.Exit
	if exit == nil {
		exit = os.Exit
	}
	// 等回执落盘出链路后退出：已安排 sc start 时以正常码 0 退出（不累加 SCM 失败退避），
	// 仅当只有 SCM failure recovery 可用时才用退出码 1 让 SCM 拉起。
	exitCode := 1
	if outcome.Registered {
		exitCode = 0
	}
	time.AfterFunc(delay, func() { exit(exitCode) })
	return &command.Result{
		OK: true,
		Result: map[string]any{
			"restarting": true,
			"mechanisms": mechanisms,
			"commit":     true,
		},
	}
}

func handlePower(cmd *command.Command, reboot bool, opts Options) *command.Result {
	timeout := defaultPowerWait
	if remaining := cmd.RemainingMS(opts.Now().UnixMilli()); remaining > 0 {
		candidate := time.Duration(remaining) * time.Millisecond
		if candidate < time.Second {
			candidate = time.Second
		}
		if candidate < timeout {
			timeout = candidate
		}
	}
	detail, err := opts.RunPower(reboot, timeout)
	if err != nil {
		log.Printf("重启/关机提交失败 reboot=%v: %v", reboot, err)
		label := "关机"
		if reboot {
			label = "重启"
		}
		if opts.Emit != nil {
			opts.Emit("power_failed", map[string]any{"reboot": reboot, "error": err.Error()})
		}
		return &command.Result{
			OK:        false,
			Error:     label + "提交失败: " + err.Error(),
			ErrorCode: command.ERROR_INTERNAL,
		}
	}
	_ = detail
	return &command.Result{
		OK: true,
		Result: map[string]any{
			"ok":     true,
			"reboot": reboot,
			"commit": true,
		},
	}
}

// runShutdown 执行 shutdown.exe /r|/s /t 5（Python _shutdown_machine 同参数：
// 刻意不带 /f，与应用层保存/阻止语义一致）。
func runShutdown(reboot bool, timeout time.Duration) (string, error) {
	flag := "/s"
	if reboot {
		flag = "/r"
	}
	output, code, err := winproc.RunExe(shutdownExe(), []string{flag, "/t", "5"}, timeout)
	if err != nil {
		return output, err
	}
	if code != 0 {
		return output, fmt.Errorf("rc=%d %s", code, strings.TrimSpace(output))
	}
	return output, nil
}

func shutdownExe() string {
	root := os.Getenv("SystemRoot")
	if root == "" {
		root = `C:\Windows`
	}
	return filepath.Join(root, "System32", "shutdown.exe")
}

// ReadTail 读文件尾部最多 lines 行（最多回看 256KiB，UTF-8 容错解码）。
func ReadTail(path string, lines int) ([]string, error) {
	if lines < 1 {
		lines = 1
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	size := info.Size()
	block := size
	if block > tailBlockBytes {
		block = tailBlockBytes
	}
	if block <= 0 {
		return []string{}, nil
	}
	buf := make([]byte, block)
	if _, err := file.ReadAt(buf, size-block); err != nil {
		return nil, err
	}
	text := strings.ToValidUTF8(string(buf), "\uFFFD")
	text = strings.ReplaceAll(text, "\r\n", "\n")
	parts := strings.Split(text, "\n")
	if len(parts) > 0 && parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}
	if len(parts) > lines {
		parts = parts[len(parts)-lines:]
	}
	if parts == nil {
		parts = []string{}
	}
	return parts, nil
}

func clampLines(value int) int {
	if value < 1 {
		return 1
	}
	if value > MaxTailLines {
		return MaxTailLines
	}
	return value
}

func stringValue(raw any) string {
	switch value := raw.(type) {
	case string:
		return value
	case fmt.Stringer:
		return value.String()
	case nil:
		return ""
	default:
		return fmt.Sprintf("%v", value)
	}
}

func intValue(raw any, fallback int) int {
	switch value := raw.(type) {
	case int:
		return value
	case int64:
		return int(value)
	case float64:
		return int(value)
	case json.Number:
		if parsed, err := value.Int64(); err == nil {
			return int(parsed)
		}
	case string:
		if parsed, err := strconv.Atoi(strings.TrimSpace(value)); err == nil {
			return parsed
		}
	}
	return fallback
}
