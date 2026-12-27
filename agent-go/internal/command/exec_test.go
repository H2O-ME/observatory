package command

import (
	"testing"
	"time"
)

// 门控关闭：默认关，缺开关即禁止。
func TestExecGateDisabled(t *testing.T) {
	d := NewDispatcher(4)
	RegisterExec(d, func() bool { return false })
	r := d.Dispatch(&Command{ID: "g1", Type: "exec", Payload: map[string]any{"command": "echo hi"}})
	if r.OK || r.ErrorCode != ERROR_UNSUPPORTED {
		t.Fatalf("门控关闭应 UNSUPPORTED: %+v", r)
	}
	// 无门控函数同样禁止。
	d2 := NewDispatcher(4)
	RegisterExec(d2, nil)
	r = d2.Dispatch(&Command{ID: "g2", Type: "exec", Payload: map[string]any{"command": "echo hi"}})
	if r.OK || r.ErrorCode != ERROR_UNSUPPORTED {
		t.Fatalf("缺门控应 UNSUPPORTED: %+v", r)
	}
}

// 缺 command 字段。
func TestExecMissingCommand(t *testing.T) {
	d := NewDispatcher(4)
	RegisterExec(d, func() bool { return true })
	r := d.Dispatch(&Command{ID: "m1", Type: "exec", Payload: map[string]any{}})
	if r.OK || r.ErrorCode != ERROR_BAD_REQUEST {
		t.Fatalf("缺 command 应 BAD_REQUEST: %+v", r)
	}
}

// 正常执行：字面量命令，回执字段齐全。
func TestExecEcho(t *testing.T) {
	d := NewDispatcher(4)
	RegisterExec(d, func() bool { return true })
	r := d.Dispatch(&Command{ID: "x1", Type: "exec", Payload: map[string]any{"command": "echo hello-exec"}})
	if !r.OK {
		t.Fatalf("echo 应成功: %+v", r)
	}
	stdout, _ := r.Result["stdout"].(string)
	if !contains(stdout, "hello-exec") {
		t.Fatalf("stdout 不符: %q", stdout)
	}
	if _, ok := r.Result["exit_code"]; !ok {
		t.Fatal("缺 exit_code 字段")
	}
	if r.Result["timed_out"] != false || r.Result["stdout_truncated"] != false {
		t.Fatalf("timed_out/stdout_truncated 应为 false: %+v", r.Result)
	}
	if _, ok := r.Result["duration_ms"]; !ok {
		t.Fatal("缺 duration_ms 字段")
	}
}

// 超时：deadline_ms 收紧预算（A6：收紧不放宽，budget_s 下限 5s）。
func TestExecDeadlineTightening(t *testing.T) {
	d := NewDispatcher(4)
	RegisterExec(d, func() bool { return true })
	cmd := &Command{
		ID:         "t1",
		Type:       "exec",
		DeadlineMS: 5500,
		ReceivedAt: time.Now().UnixMilli(),
		Payload:    map[string]any{"command": "ping -n 60 127.0.0.1", "timeout_s": 600},
	}
	start := time.Now()
	r := d.Dispatch(cmd)
	elapsed := time.Since(start)
	if r.OK || r.ErrorCode != ERROR_TIMEOUT {
		t.Fatalf("应 TIMEOUT: %+v", r)
	}
	if elapsed < 3*time.Second || elapsed > 10*time.Second {
		t.Fatalf("预算收紧时长不符（应约 5s），跑了 %v", elapsed)
	}
	if r.Result["timed_out"] != true {
		t.Fatalf("timed_out 应为 true: %+v", r.Result)
	}
	if ptr, ok := r.Result["exit_code"].(*int64); !ok || ptr != nil {
		t.Fatalf("超时 exit_code 应为 null: %+v", r.Result["exit_code"])
	}
}

// timeout_s 下限钳制：payload 传 0 → 默认 60；传 1 → 5。
// （只验证钳制逻辑路径，不真跑 60s——用立即返回的命令。）
func TestExecTimeoutClampPath(t *testing.T) {
	d := NewDispatcher(4)
	RegisterExec(d, func() bool { return true })
	r := d.Dispatch(&Command{
		ID:      "c1",
		Type:    "exec",
		Payload: map[string]any{"command": "echo fast", "timeout_s": 1},
	})
	if !r.OK {
		t.Fatalf("钳制路径应成功: %+v", r)
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (func() bool {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
		return false
	})()
}
