package command

import (
	"context"
	"encoding/json"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/H2O-ME/observatory/agent-go/internal/state"
)

func TestBootReplayNeverRerunsExecKillOrRestartAndRespectsOriginalDeadline(t *testing.T) {
	d := NewDispatcher(16)
	var execCalls atomic.Int32
	d.Register("exec", func(cmd *Command) *Result {
		execCalls.Add(1)
		return &Result{OK: true}
	})
	store, err := state.Open(filepath.Join(t.TempDir(), "agent-state.json"))
	if err != nil {
		t.Fatal(err)
	}
	// 1) An old expired exec (persisted 10 minutes ago with deadline 45s) must NOT run.
	oldBody, _ := json.Marshal(map[string]any{
		"command_id": "c-expired-exec", "type": "exec", "deadline_ms": 45000,
		"payload": map[string]any{"command": "taskkill /F /IM observatory-agent.exe"},
	})
	// 注意：真实链路 link.go 落盘 PendingCommand.Type 是信封类型 "command"（回归 pc.Type 误用 bug）。
	_ = store.ReceiveCommand(state.PendingCommand{
		EnvelopeID: "e-exp", CommandID: "c-expired-exec", Type: "command",
		Payload: oldBody, DeadlineMS: 45000, CreatedAtMS: time.Now().Add(-10 * time.Minute).UnixMilli(),
	}, "e-exp")

	// 2) A fresh unexpired self-stop exec leftover from previous boot must NOT run either.
	freshBody, _ := json.Marshal(map[string]any{
		"command_id": "c-fresh-exec", "type": "exec", "deadline_ms": 60000,
		"payload": map[string]any{"command": "Stop-Service ObservatoryAgentGo"},
	})
	_ = store.ReceiveCommand(state.PendingCommand{
		EnvelopeID: "e-fresh-exec", CommandID: "c-fresh-exec", Type: "command",
		Payload: freshBody, DeadlineMS: 60000, CreatedAtMS: time.Now().Add(-time.Second).UnixMilli(),
	}, "e-fresh-exec")

	// 3) A restart_agent left in pending (Type="command" envelope) must NOT run again on boot.
	restartBody, _ := json.Marshal(map[string]any{
		"command_id": "c-restart", "type": "restart_agent", "payload": map[string]any{},
	})
	_ = store.ReceiveCommand(state.PendingCommand{
		EnvelopeID: "e-restart", CommandID: "c-restart", Type: "command",
		Payload: restartBody, CreatedAtMS: time.Now().Add(-time.Second).UnixMilli(),
	}, "e-restart")

	w := NewWorker(store, d, nil, "test")
	if !w.executePendingWithFlags(context.Background(), true) {
		t.Fatal("启动清理应结算残留 pending 并返回 true")
	}
	if execCalls.Load() != 0 {
		t.Fatalf("重启前残留的 pending exec（无论是否过期）绝不能在重启后执行，实际执行 %d 次", execCalls.Load())
	}
	if len(store.Snapshot().PendingCommands) != 0 {
		t.Fatalf("清理后 pending_commands 必须为空: %+v", store.Snapshot().PendingCommands)
	}

	// 4) 重启后新到的 exec（CreatedAtMS 晚于 Worker 启动时刻）必须正常执行。
	time.Sleep(5 * time.Millisecond)
	newPC := pendingFor(t, "c-new-exec", "exec", map[string]any{"command": "whoami"})
	newPC.CreatedAtMS = time.Now().UnixMilli()
	_ = store.ReceiveCommand(newPC, "e-new-exec")
	_ = w.executePendingWithFlags(context.Background(), true)
	if execCalls.Load() != 1 {
		t.Fatalf("启动后新接收的 exec 应正常执行 1 次，实际 %d 次", execCalls.Load())
	}
}

func TestExecDoesNotStarveManagementCommands(t *testing.T) {
	store, err := state.Open(filepath.Join(t.TempDir(), "agent-state.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"e1", "e2", "e3"} {
		_ = store.ReceiveCommand(pendingFor(t, id, "exec", map[string]any{"command": "ping -n 60 127.0.0.1"}), id)
	}
	release := make(chan struct{})
	enteredExec := make(chan struct{}, 4)
	enteredAdmin := make(chan struct{}, 1)
	d := NewDispatcher(16)
	d.Register("exec", func(_ *Command) *Result {
		enteredExec <- struct{}{}
		<-release
		return &Result{OK: true}
	})
	d.Register("log_tail", func(_ *Command) *Result {
		enteredAdmin <- struct{}{}
		return &Result{OK: true}
	})
	w := NewWorker(store, d, nil, "test")
	go w.executePending()
	for i := 0; i < execConcurrency; i++ {
		select {
		case <-enteredExec:
		case <-time.After(2 * time.Second):
			t.Fatal("exec 应按限额并发起跑")
		}
	}
	select {
	case <-enteredExec:
		t.Fatal("同时运行的 exec 不应超过 execConcurrency")
	case <-time.After(100 * time.Millisecond):
	}
	_ = store.ReceiveCommand(pendingFor(t, "admin-1", "log_tail", map[string]any{}), "admin-1")
	go w.executePending()
	select {
	case <-enteredAdmin:
	case <-time.After(1 * time.Second):
		t.Fatal("exec 占满时管理命令必须仍能立即执行，不被饿死")
	}
	close(release)
	// 等后台派发 goroutine 完成 CompleteCommand 原子落盘后再返回，避免 TempDir 清理撞文件写。
	deadline := time.Now().Add(3 * time.Second)
	for len(store.Snapshot().PendingCommands) > 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if len(store.Snapshot().PendingCommands) != 0 {
		t.Fatal("释放后 exec 应尽快结算清空 pending")
	}
	time.Sleep(50 * time.Millisecond)
}
