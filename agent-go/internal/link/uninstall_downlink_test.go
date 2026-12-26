package link

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/H2O-ME/observatory/agent-go/internal/envelope"
)

func TestBareUninstallEnvelopeInvokesCallbackWithoutPendingCommand(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	link, store := newTestLink(t, &fakeServer{srv: srv})
	var called int32
	link.opts.OnUninstall = func() { atomic.AddInt32(&called, 1) }

	raw, err := json.Marshal(downEnv("srv-uninstall-1", "uninstall", map[string]any{}))
	if err != nil {
		t.Fatal(err)
	}
	env, err := envelope.Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := link.onDownlink(env); err != nil {
		t.Fatalf("裸 uninstall 信封处理失败: %v", err)
	}
	if atomic.LoadInt32(&called) != 1 {
		t.Fatalf("OnUninstall 回调必须调用 1 次，实际 %d", called)
	}
	snap := store.Snapshot()
	if len(snap.PendingCommands) != 0 {
		t.Fatalf("裸 uninstall 不能进入 pending 命令队列（无 command_id）: %+v", snap.PendingCommands)
	}
	if snap.DownCursor != "srv-uninstall-1" {
		t.Fatalf("游标未推进: %s", snap.DownCursor)
	}
}
