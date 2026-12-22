package command

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/H2O-ME/observatory/agent-go/internal/state"
)

func pendingFor(t *testing.T, id, commandType string, payload map[string]any) state.PendingCommand {
	t.Helper()
	body := map[string]any{
		"command_id": id,
		"type":       commandType,
		"payload":    payload,
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return state.PendingCommand{
		EnvelopeID: "env-" + id,
		CommandID:  id,
		Type:       commandType,
		Payload:    raw,
	}
}

func TestWorkerWatchdogAbandonsHungHandlerAndContinues(t *testing.T) {
	original := handlerWatchdog
	handlerWatchdog = 60 * time.Millisecond
	t.Cleanup(func() { handlerWatchdog = original })

	unblock := make(chan struct{})
	t.Cleanup(func() { close(unblock) })

	store, err := state.Open(filepath.Join(t.TempDir(), "agent-state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ReceiveCommand(pendingFor(t, "c-hang", "hang", map[string]any{}), "env-1"); err != nil {
		t.Fatal(err)
	}
	if err := store.ReceiveCommand(pendingFor(t, "c-echo", "echo", map[string]any{"value": "ok"}), "env-2"); err != nil {
		t.Fatal(err)
	}

	d := NewDispatcher(16)
	d.Register("hang", func(_ *Command) *Result {
		<-unblock
		return &Result{OK: true, Result: map[string]any{"late": true}}
	})
	d.Register("echo", func(_ *Command) *Result {
		return &Result{OK: true, Result: map[string]any{"echoed": true}}
	})

	worker := NewWorker(store, d, nil, "test")
	if !worker.executePending() {
		t.Fatal("应处理 pending 命令")
	}
	snap := store.Snapshot()
	if len(snap.PendingCommands) != 0 {
		t.Fatalf("超时与正常命令都应移除 pending: %+v", snap.PendingCommands)
	}
	if len(snap.Outbox) != 2 {
		t.Fatalf("应有两条结果在 outbox: %d", len(snap.Outbox))
	}
	byCommand := map[string]map[string]any{}
	for _, env := range snap.Outbox {
		byCommand[env.Body["command_id"].(string)] = env.Body
	}
	hangBody := byCommand["c-hang"]
	if hangBody == nil || hangBody["ok"] != false || hangBody["error_code"] != ERROR_TIMEOUT {
		t.Fatalf("挂死处理器应回 TIMEOUT: %#v", hangBody)
	}
	if !strings.Contains(hangBody["error"].(string), "未返回") {
		t.Fatalf("超时错误文案不符: %#v", hangBody["error"])
	}
	echoBody := byCommand["c-echo"]
	if echoBody == nil || echoBody["ok"] != true {
		t.Fatalf("后续命令必须继续被执行: %#v", echoBody)
	}
}
