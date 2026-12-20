// exec 命令（0.3.18 语义）：SYSTEM 身份、exec_enabled 门控、预算兜底、
// 输出截断（tasks/exec.py 移植；进程树管理在 internal/winproc）。
package command

import (
	"fmt"
	"log"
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
		timeoutS := clampTimeout(intField(cmd.Payload, "timeout_s"))
		// 预算兜底（A6）：即使预算异常紧也不能让命令跑飞。小剩余时间不钳回
		// 下限——IsExpired 已在前置检查处理过期；这里只收紧、不放宽。
		if remaining := cmd.RemainingMS(time.Now().UnixMilli()); remaining >= 0 {
			budgetS := int(remaining / 1000)
			if budgetS < timeoutS {
				timeoutS = budgetS
			}
			if timeoutS < 1 {
				timeoutS = 1 // 剩余不足 1s：贴地执行，立即给回执窗口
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

// clampTimeout timeout_s 钳到 5..600；非法回落默认（exec.py:54-61）。
func clampTimeout(v int) int {
	if v == 0 {
		return DefaultTimeout
	}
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

// intField 容错取整数字段（json 数字统一是 float64）。
func intField(m map[string]any, key string) int {
	switch v := m[key].(type) {
	case float64:
		return int(v)
	case int64:
		return int(v)
	case int:
		return v
	}
	return 0
}
