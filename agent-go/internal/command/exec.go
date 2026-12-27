// exec 命令（0.3.18 语义）：SYSTEM 身份、exec_enabled 门控、预算兜底、
// 输出截断（tasks/exec.py 移植；进程树管理在 internal/winproc）。
package command

import (
	"fmt"
	"log"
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
		// 预算兜底对齐 Python exec.py:262-265：budget_s 至少为 MIN_TIMEOUT_S。
		if remaining := cmd.RemainingMS(time.Now().UnixMilli()); remaining >= 0 {
			budgetS := int(remaining / 1000)
			if budgetS < MinTimeoutS {
				budgetS = MinTimeoutS
			}
			if budgetS < timeoutS {
				timeoutS = budgetS
			}
		}
		outcome := winproc.Run(text, time.Duration(timeoutS)*time.Second)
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
			log.Printf("exec 命令 %s 超时被终止（timeout_s=%d）", cmd.ID, timeoutS)
			return &Result{
				OK:        false,
				Error:     fmt.Sprintf("命令超时被终止（timeout_s=%d）", timeoutS),
				ErrorCode: ERROR_TIMEOUT,
				Result:    body,
			}
		}
		return &Result{OK: true, Result: body}
	})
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
