package command

import (
	"context"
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
	// 看门狗放弃后同一 command_id 重投：应拿到缓存的 TIMEOUT，而不是 IN_FLIGHT，
	// 也不能再启动第二个处理器并发执行同一命令。
	redelivered := d.Dispatch(&Command{ID: "c-hang", Type: "hang", Payload: map[string]any{}})
	if redelivered.ErrorCode != ERROR_TIMEOUT {
		t.Fatalf("重投应命中超时回执而非 IN_FLIGHT: %+v", redelivered)
	}
}

func TestWorkerStopsOnContextCancelKeepingPending(t *testing.T) {
	unblock := make(chan struct{})
	t.Cleanup(func() { close(unblock) })

	store, err := state.Open(filepath.Join(t.TempDir(), "agent-state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ReceiveCommand(pendingFor(t, "c-long-1", "long", map[string]any{}), "env-1"); err != nil {
		t.Fatal(err)
	}
	if err := store.ReceiveCommand(pendingFor(t, "c-long-2", "long", map[string]any{}), "env-2"); err != nil {
		t.Fatal(err)
	}
	d := NewDispatcher(16)
	started := make(chan struct{}, 2)
	d.Register("long", func(_ *Command) *Result {
		started <- struct{}{}
		<-unblock
		return &Result{OK: true}
	})

	worker := NewWorker(store, d, nil, "test")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan bool, 1)
	go func() { done <- worker.executePendingCtx(ctx) }()
	<-started
	<-started
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("ctx 取消后 worker 未及时停止")
	}
	snap := store.Snapshot()
	if len(snap.PendingCommands) != 2 || len(snap.Outbox) != 0 {
		t.Fatalf("停服取消不应提交回执，pending 应保留待下次启动重放: pending=%d outbox=%d",
			len(snap.PendingCommands), len(snap.Outbox))
	}
}

func TestWorkerExecutesPendingConcurrentlyUpToLimit(t *testing.T) {
	store, err := state.Open(filepath.Join(t.TempDir(), "agent-state.json"))
	if err != nil {
		t.Fatal(err)
	}
	const total = 4 // workerConcurrency=3，第 4 条应等前面让出槽位
	for i := 0; i < total; i++ {
		id := "c-concurrent-" + string(rune('a'+i))
		if err := store.ReceiveCommand(pendingFor(t, id, "wait", map[string]any{}), id); err != nil {
			t.Fatal(err)
		}
	}
	entered := make(chan struct{}, total)
	release := make(chan struct{})
	d := NewDispatcher(16)
	d.Register("wait", func(_ *Command) *Result {
		entered <- struct{}{}
		<-release
		return &Result{OK: true}
	})

	worker := NewWorker(store, d, nil, "test")
	done := make(chan bool, 1)
	go func() { done <- worker.executePending() }()

	for i := 0; i < workerConcurrency; i++ {
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatalf("并发池应同时启动 %d 条命令，实际只启动 %d 条", workerConcurrency, i)
		}
	}
	select {
	case <-entered:
		t.Fatalf("并发数不应超过 %d", workerConcurrency)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	select {
	case handled := <-done:
		if !handled {
			t.Fatal("应报告处理了 pending 命令")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("释放后 worker 未完成")
	}
	snap := store.Snapshot()
	if len(snap.PendingCommands) != 0 || len(snap.Outbox) != total {
		t.Fatalf("并发执行结果不完整: pending=%d outbox=%d", len(snap.PendingCommands), len(snap.Outbox))
	}
}
