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
	_ = store.ReceiveCommand(state.PendingCommand{
		EnvelopeID: "e-exp", CommandID: "c-expired-exec", Type: "command",
		Payload: oldBody, DeadlineMS: 45000, CreatedAtMS: time.Now().Add(-10 * time.Minute).UnixMilli(),
	}, "e-exp")
	// 2) A restart_agent left in pending when the previous process exited must NOT run again on boot.
	_ = store.ReceiveCommand(pendingFor(t, "c-restart", "restart_agent", map[string]any{}), "e-restart")

	w := NewWorker(store, d, nil, "test")
	if !w.executePendingWithFlags(context.Background(), true) {
		t.Fatal("启动清理应结算残留 pending 并返回 true")
	}
	if execCalls.Load() != 0 {
		t.Fatalf("过期 pending exec 绝不能在重启后执行，实际执行 %d 次", execCalls.Load())
	}
	if len(store.Snapshot().PendingCommands) != 0 {
		t.Fatalf("清理后 pending_commands 必须为空: %+v", store.Snapshot().PendingCommands)
	}
}
