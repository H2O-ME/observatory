// exec 命令（0.3.18 语义）：SYSTEM 身份、exec_enabled 门控、预算兜底、
// 输出截断（tasks/exec.py 移植；进程树管理在 internal/winproc）。
package command

import (
	"fmt"
	"log"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/H2O-ME/observatory/agent-go/internal/winproc"
)

// payload timeout_s 合法区间（exec.py:41-43）。
const (
	MinTimeoutS    = 5
	MaxTimeoutS    = 600
	DefaultTimeout = 60
)

// minExecBudget 有 deadline 预算时，剩余预算低于此硬下限视为排队/重放等待
// 已耗尽预算：直接 TIMEOUT 且不启动子进程，避免起一个注定被杀的进程。
const minExecBudget = 500 * time.Millisecond

// execRunner 实际执行入口（默认 winproc.Run；单测可替换以断言预算/未启动进程）。
var execRunner = winproc.Run

// ExecEnabled 门控函数（服务层注入：读 settings["exec_enabled"]）。
type ExecEnabled func() bool

// RegisterExec 注册 exec 处理器。总开关默认关闭：开关缺失即禁止，不静默放行。
func RegisterExec(d *Dispatcher, enabled ExecEnabled) {
	d.Register("exec", func(cmd *Command) *Result {
		if enabled == nil || !enabled() {
			return &Result{
				OK:        false,
				Error:     "远程命令执行未启用（控制台设置 exec_enabled）",
				ErrorCode: ERROR_UNSUPPORTED,
			}
		}
		text := strings.TrimSpace(stringField(cmd.Payload, "command"))
		if text == "" {
			return &Result{OK: false, Error: "exec 命令缺少 command 字段", ErrorCode: ERROR_BAD_REQUEST}
		}
		timeoutS := parseTimeoutS(cmd.Payload["timeout_s"])
		budget := planExecBudget(cmd, timeoutS, time.Now().UnixMilli())
		if budget.exhausted {
			log.Printf("exec 命令 %s 排队/重放等待耗尽执行预算（queue_wait_ms=%d，remaining_ms=%d，deadline_ms=%d），未执行",
				cmd.ID, budget.queueWaitMS, budget.remainingMS, cmd.DeadlineMS)
			return execBudgetExhaustedResult(cmd, budget.remainingMS, budget.queueWaitMS)
		}
		if budget.tightened && budget.timeout < time.Duration(MinTimeoutS)*time.Second {
			log.Printf("exec 命令 %s 剩余预算 %s 不足 MinTimeoutS=%ds，按实际剩余预算执行（queue_wait_ms=%d）",
				cmd.ID, budget.timeout, MinTimeoutS, budget.queueWaitMS)
		}
		outcome := execRunner(text, budget.timeout)
		body := map[string]any{
			"exit_code":        outcome.ExitCode,
			"stdout":           outcome.Stdout,
			"stderr":           outcome.Stderr,
			"stdout_truncated": outcome.StdoutTruncated,
			"stderr_truncated": outcome.StderrTruncated,
			"duration_ms":      outcome.DurationMS,
			"timed_out":        outcome.TimedOut,
		}
		if outcome.TimedOut {
			timeoutLabel := formatTimeoutSeconds(budget.timeout)
			log.Printf("exec 命令 %s 超时被终止（timeout_s=%s）", cmd.ID, timeoutLabel)
			return &Result{
				OK:        false,
				Error:     fmt.Sprintf("命令超时被终止（timeout_s=%s）", timeoutLabel),
				ErrorCode: ERROR_TIMEOUT,
				Result:    body,
			}
		}
		return &Result{OK: true, Result: body}
	})
}

// execBudget 一次 exec 的实际超时计划：deadline 剩余预算只收紧不放大。
type execBudget struct {
	timeout     time.Duration
	remainingMS int64
	queueWaitMS int64
	exhausted   bool // 排队/重放等待耗尽预算：不启动子进程
	tightened   bool // deadline 剩余预算小于请求的 timeout_s
}

// planExecBudget 计算 exec 实际执行超时：
//   - 无 deadline（RemainingMS<0）：沿用 timeout_s（缺失默认 60s），不受 0.5s
//     硬下限影响；
//   - 有 deadline 且剩余 < 500ms：视为排队/重放耗尽预算，不启动子进程；
//   - 有 deadline 且剩余 >= 500ms：timeout = min(请求 timeout_s, 真实剩余预算)，
//     剩余不足 MinTimeoutS(5s) 时按真实剩余执行，绝不硬抬回 5s。
func planExecBudget(cmd *Command, timeoutS int, nowMS int64) execBudget {
	requested := time.Duration(timeoutS) * time.Second
	remaining := cmd.RemainingMS(nowMS)
	if remaining < 0 {
		return execBudget{timeout: requested}
	}
	var queueWait int64
	if cmd.ReceivedAt > 0 {
		queueWait = nowMS - cmd.ReceivedAt
		if queueWait < 0 {
			queueWait = 0
		}
	}
	plan := execBudget{remainingMS: remaining, queueWaitMS: queueWait}
	if remaining < int64(minExecBudget/time.Millisecond) {
		plan.exhausted = true
		return plan
	}
	requestedMS := int64(timeoutS) * 1000
	if remaining < requestedMS {
		plan.timeout = time.Duration(remaining) * time.Millisecond
		plan.tightened = true
	} else {
		plan.timeout = requested
	}
	return plan
}

// execBudgetExhaustedResult 排队/重放等待耗尽 deadline 预算的回执：明确
// TIMEOUT、不启动子进程，并带 queue_wait_ms 便于服务端定位排队耗时。
func execBudgetExhaustedResult(cmd *Command, remainingMS, queueWaitMS int64) *Result {
	return &Result{
		OK: false,
		Error: fmt.Sprintf("排队/重放等待耗尽执行预算，命令未执行（queue_wait_ms=%d，deadline_ms=%d）",
			queueWaitMS, cmd.DeadlineMS),
		ErrorCode: ERROR_TIMEOUT,
		Result: map[string]any{
			"exit_code":        nil,
			"stdout":           "",
			"stderr":           "",
			"stdout_truncated": false,
			"stderr_truncated": false,
			"duration_ms":      int64(0),
			"timed_out":        true,
			"queue_wait_ms":    queueWaitMS,
			"remaining_ms":     remainingMS,
		},
	}
}

// execExpiredOnArrivalResult 命令在执行前已过 deadline（worker A6 预算检查）
// 的 exec 专用回执：复用耗尽文案与 queue_wait_ms。
func execExpiredOnArrivalResult(cmd *Command, nowMS int64) *Result {
	remaining := cmd.RemainingMS(nowMS)
	var queueWait int64
	if cmd.ReceivedAt > 0 {
		queueWait = nowMS - cmd.ReceivedAt
		if queueWait < 0 {
			queueWait = 0
		}
	}
	return execBudgetExhaustedResult(cmd, remaining, queueWait)
}

// formatTimeoutSeconds 把实际预算渲染进 timeout_s 文案：整秒/两位小数内为整
// 数时输出整数（如 2），否则输出小数（如 2.5）。
func formatTimeoutSeconds(d time.Duration) string {
	rounded := math.Round(d.Seconds()*100) / 100
	if rounded == math.Trunc(rounded) {
		return strconv.FormatInt(int64(rounded), 10)
	}
	return strconv.FormatFloat(rounded, 'f', -1, 64)
}

// parseTimeoutS 对齐 Python clamp_timeout_s：缺失/非法类型回落默认 60，
// 数值 0 与负数是合法整数，钳到 MinTimeoutS。
func parseTimeoutS(raw any) int {
	switch v := raw.(type) {
	case string:
		parsed, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			return DefaultTimeout
		}
		return clampTimeout(parsed)
	case float64:
		return clampTimeout(int(v))
	case int64:
		return clampTimeout(int(v))
	case int:
		return clampTimeout(v)
	}
	return DefaultTimeout
}

// clampTimeout 纯钳制到 5..600（exec.py:62）。
func clampTimeout(v int) int {
	if v < MinTimeoutS {
		return MinTimeoutS
	}
	if v > MaxTimeoutS {
		return MaxTimeoutS
	}
	return v
}

func stringField(m map[string]any, key string) string {
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

// intField 容错取整数字段（json 数字统一是 float64，兼容数值字符串）。
func intField(m map[string]any, key string) int {
	switch v := m[key].(type) {
	case float64:
		return int(v)
	case int64:
		return int(v)
	case int:
		return v
	case string:
		if parsed, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			return parsed
		}
	}
	return 0
}
