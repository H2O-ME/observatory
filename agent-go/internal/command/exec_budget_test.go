package command

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/H2O-ME/observatory/agent-go/internal/state"
	"github.com/H2O-ME/observatory/agent-go/internal/winproc"
)

// 剩余 2s 预算必须按 2s 执行，绝不能被抬回 MinTimeoutS(5s)。
func TestPlanExecBudgetRemaining2sNotInflatedTo5s(t *testing.T) {
	const now = int64(100_000)
	cmd := &Command{ID: "p1", Type: "exec", DeadlineMS: 2500, ReceivedAt: now - 500}
	plan := planExecBudget(cmd, 600, now)
	if plan.exhausted {
		t.Fatal("剩余 2s 不应判为耗尽")
	}
	if plan.timeout != 2*time.Second {
		t.Fatalf("剩余 2s 应按 2s 执行而非放大到 5s: %v", plan.timeout)
	}
	if !plan.tightened || plan.queueWaitMS != 500 || plan.remainingMS != 2000 {
		t.Fatalf("预算计划异常: %+v", plan)
	}

	// 无 deadline：普通命令沿用 timeout_s（默认 60s），绝不能被压成 0.5s。
	for _, tc := range []struct {
		timeoutS int
		want     time.Duration
	}{
		{DefaultTimeout, 60 * time.Second},
		{MinTimeoutS, 5 * time.Second},
		{30, 30 * time.Second},
	} {
		free := &Command{ID: "free", Type: "exec"}
		p := planExecBudget(free, tc.timeoutS, now)
		if p.exhausted || p.timeout != tc.want {
			t.Fatalf("无 deadline 超时异常: %+v want=%v", p, tc.want)
		}
	}

	// 剩余 4.5s（< MinTimeoutS）按真实剩余 4.5s 执行，不放大。
	cmd45 := &Command{ID: "p2", Type: "exec", DeadlineMS: 5000, ReceivedAt: now - 500}
	if p := planExecBudget(cmd45, 600, now); p.exhausted || p.timeout != 4500*time.Millisecond {
		t.Fatalf("剩余 4.5s 计划异常: %+v", p)
	}

	// 剩余 <=0 或低于 500ms 硬下限：判定耗尽，不启动进程。
	for _, remainingMS := range []int64{0, 1, 499} {
		low := &Command{ID: "low", Type: "exec", DeadlineMS: 1000, ReceivedAt: now - (1000 - remainingMS)}
		if p := planExecBudget(low, 60, now); !p.exhausted {
			t.Fatalf("剩余 %dms 应判耗尽: %+v", remainingMS, p)
		}
	}

	// 恰好 500ms 仍按真实剩余预算执行。
	cmd500 := &Command{ID: "p500", Type: "exec", DeadlineMS: 1000, ReceivedAt: now - 500}
	if p := planExecBudget(cmd500, 60, now); p.exhausted || p.timeout != 500*time.Millisecond {
		t.Fatalf("剩余 500ms 计划异常: %+v", p)
	}

	// deadline 剩余大于 timeout_s 时仍按请求 timeout_s 收紧。
	cmdLong := &Command{ID: "long", Type: "exec", DeadlineMS: 30000, ReceivedAt: now}
	if p := planExecBudget(cmdLong, 10, now); p.exhausted || p.timeout != 10*time.Second {
		t.Fatalf("timeout_s 收紧异常: %+v", p)
	}
}

// 端到端（替换执行器记录参数）：剩余约 2s 时传给 winproc.Run 的 timeout < 5s。
func TestExecRemaining2sPassedToRunner(t *testing.T) {
	original := execRunner
	t.Cleanup(func() { execRunner = original })
	var gotTimeout time.Duration
	called := false
	execRunner = func(_ string, timeout time.Duration) winproc.Outcome {
		called = true
		gotTimeout = timeout
		code := int64(0)
		return winproc.Outcome{ExitCode: &code}
	}
	d := NewDispatcher(4)
	RegisterExec(d, func() bool { return true })
	now := time.Now().UnixMilli()
	r := d.Dispatch(&Command{
		ID: "budget-2s", Type: "exec",
		DeadlineMS: 2500, ReceivedAt: now - 500,
		Payload: map[string]any{"command": "echo budget", "timeout_s": 600},
	})
	if !r.OK || !called {
		t.Fatalf("应在剩余预算内执行成功: result=%+v called=%v", r, called)
	}
	if gotTimeout < 1500*time.Millisecond || gotTimeout >= 5*time.Second {
		t.Fatalf("剩余约 2s 预算被放大或异常: %v", gotTimeout)
	}
}

// 剩余预算耗尽/低于硬下限：立即 TIMEOUT，不启动子进程，并带 queue_wait_ms。
func TestExecExhaustedBudgetReturnsTimeoutWithoutRunning(t *testing.T) {
	original := execRunner
	t.Cleanup(func() { execRunner = original })
	calls := 0
	execRunner = func(string, time.Duration) winproc.Outcome {
		calls++
		return winproc.Outcome{}
	}
	d := NewDispatcher(8)
	RegisterExec(d, func() bool { return true })
	now := time.Now().UnixMilli()
	cases := []struct {
		name          string
		deadlineMS    int64
		receivedAgoMS int64
	}{
		{"remaining 200ms", 30000, 29800},
		{"remaining zero", 30000, 30000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls = 0
			start := time.Now()
			r := d.Dispatch(&Command{
				ID: "exhausted-" + tc.name, Type: "exec",
				DeadlineMS: tc.deadlineMS, ReceivedAt: now - tc.receivedAgoMS,
				Payload: map[string]any{"command": "echo should-not-run"},
			})
			if calls != 0 {
				t.Fatalf("预算耗尽不应启动子进程，实际调用执行器 %d 次", calls)
			}
			if time.Since(start) > 500*time.Millisecond {
				t.Fatalf("预算耗尽应立刻返回，不应等待: %v", time.Since(start))
			}
			if r.OK || r.ErrorCode != ERROR_TIMEOUT {
				t.Fatalf("预算耗尽应返回 TIMEOUT: %+v", r)
			}
			if !strings.Contains(r.Error, "排队/重放等待耗尽执行预算，命令未执行") ||
				!strings.Contains(r.Error, "queue_wait_ms") {
				t.Fatalf("超时错误文案不符: %q", r.Error)
			}
			qw, ok := r.Result["queue_wait_ms"].(int64)
			if !ok || qw <= 0 {
				t.Fatalf("回执应带正整数 queue_wait_ms: %#v", r.Result["queue_wait_ms"])
			}
			if r.Result["timed_out"] != true || r.Result["exit_code"] != nil {
				t.Fatalf("耗尽回执字段异常: %#v", r.Result)
			}
		})
	}
}

// 真实子进程路径：30s deadline 经排队后仅剩约 2s，按 2s 终止而非 5s，且不残留进程树。
func TestExecHonorsRemainingBudgetWithRealProcess(t *testing.T) {
	d := NewDispatcher(4)
	RegisterExec(d, func() bool { return true })
	now := time.Now().UnixMilli()
	start := time.Now()
	r := d.Dispatch(&Command{
		ID: "deadline-2s-real", Type: "exec",
		DeadlineMS: 2500, ReceivedAt: now - 500,
		Payload: map[string]any{"command": "ping -n 60 127.0.0.1", "timeout_s": 600},
	})
	elapsed := time.Since(start)
	if r.OK || r.ErrorCode != ERROR_TIMEOUT {
		t.Fatalf("应 TIMEOUT: %+v", r)
	}
	if elapsed < 1200*time.Millisecond || elapsed > 4500*time.Millisecond {
		t.Fatalf("应按剩余约 2s 终止而非 5s: 实际 %v", elapsed)
	}
	if strings.Contains(r.Error, "timeout_s=5") {
		t.Fatalf("不应把剩余预算放大为 5s: %q", r.Error)
	}
}

// worker A6 预算检查：重启重放的过期 exec 不执行，超时回执带 queue_wait_ms，
// 且不会创建任何子进程/残留进程。
func TestWorkerExpiredExecReturnsQueueWaitTimeout(t *testing.T) {
	original := execRunner
	t.Cleanup(func() { execRunner = original })
	calls := 0
	execRunner = func(string, time.Duration) winproc.Outcome {
		calls++
		return winproc.Outcome{}
	}
	d := NewDispatcher(8)
	RegisterExec(d, func() bool { return true })
	store, err := state.Open(filepath.Join(t.TempDir(), "agent-state.json"))
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "marker.txt")
	body, _ := json.Marshal(map[string]any{
		"command_id": "c-expired-exec", "type": "exec", "deadline_ms": 30000,
		"payload": map[string]any{"command": `echo ran> "` + marker + `"`},
	})
	_ = store.ReceiveCommand(state.PendingCommand{
		EnvelopeID: "e-exp", CommandID: "c-expired-exec", Type: "command",
		Payload: body, DeadlineMS: 30000,
		CreatedAtMS: time.Now().Add(-40 * time.Second).UnixMilli(),
	}, "e-exp")
	w := NewWorker(store, d, nil, "test")
	if !w.executePendingWithFlags(t.Context(), true) {
		t.Fatal("应结算过期 pending 命令")
	}
	if calls != 0 {
		t.Fatalf("过期 exec 不应执行，实际调用 %d 次", calls)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("过期 exec 不应创建文件/子进程: %v", err)
	}
	snap := store.Snapshot()
	if len(snap.PendingCommands) != 0 || len(snap.Outbox) != 1 {
		t.Fatalf("应提交 TIMEOUT 回执并移除 pending: pending=%d outbox=%d",
			len(snap.PendingCommands), len(snap.Outbox))
	}
	resultBody := snap.Outbox[0].Body
	if resultBody["ok"] != false || resultBody["error_code"] != ERROR_TIMEOUT {
		t.Fatalf("过期 exec 应回 TIMEOUT: %#v", resultBody)
	}
	if !strings.Contains(resultBody["error"].(string), "排队/重放等待耗尽执行预算，命令未执行") {
		t.Fatalf("错误文案不符: %#v", resultBody["error"])
	}
	resultMap, _ := resultBody["result"].(map[string]any)
	qw, ok := resultMap["queue_wait_ms"].(int64)
	if !ok || qw < 30000 {
		t.Fatalf("回执应带 queue_wait_ms>=30000: %#v", resultBody["result"])
	}
}
