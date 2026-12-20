package link

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/H2O-ME/observatory/agent-go/internal/envelope"
	"github.com/H2O-ME/observatory/agent-go/internal/state"
)

// fakeServer 模拟服务端 /api/v1/agent/link：记录上行批次，按脚本回下行。
type fakeServer struct {
	srv *httptest.Server

	mu       sync.Mutex
	uplinks  []map[string]any
	scripts  [][]map[string]any // 每次请求按下标回一批下行（耗尽后回空批）
	ackIDs   []string           // 每次请求回的上行确认游标
	lastAuth string
}

func newFakeServer(t *testing.T) *fakeServer {
	t.Helper()
	f := &fakeServer{}
	mux := http.NewServeMux()
	mux.HandleFunc(EnrollPath, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"token":"tok-1","server_version":"0.3.26-test"}`))
	})
	mux.HandleFunc(LinkPath, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(405)
			return
		}
		f.lastAuth = r.Header.Get(DeviceTokenHeader)
		var batch map[string]any
		_ = json.NewDecoder(r.Body).Decode(&batch)
		f.mu.Lock()
		f.uplinks = append(f.uplinks, batch)
		idx := len(f.uplinks) - 1
		items := []map[string]any{}
		if idx < len(f.scripts) {
			items = f.scripts[idx]
		}
		ack := ""
		if idx < len(f.ackIDs) {
			ack = f.ackIDs[idx]
		}
		f.mu.Unlock()
		resp := map[string]any{"v": 3, "items": items, "server_time_ms": time.Now().UnixMilli()}
		if ack != "" {
			resp["ack_id"] = ack
		}
		blob, _ := json.Marshal(resp)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(blob)
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeServer) uplinkCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.uplinks)
}

func (f *fakeServer) uplinkItems(i int) []any {
	f.mu.Lock()
	defer f.mu.Unlock()
	if i >= len(f.uplinks) {
		return nil
	}
	items, _ := f.uplinks[i]["items"].([]any)
	return items
}

func downEnv(id, kind string, body map[string]any) map[string]any {
	if body == nil {
		body = map[string]any{}
	}
	return map[string]any{"v": 3, "id": id, "t": kind, "ts_ms": time.Now().UnixMilli(), "body": body}
}

func newTestLink(t *testing.T, srv *fakeServer) (*Link, *state.Store) {
	t.Helper()
	dir := t.TempDir()
	store, err := state.Open(filepath.Join(dir, "agent-state.json"))
	if err != nil {
		t.Fatal(err)
	}
	client := NewClient([]string{srv.srv.URL}, "tok-0", "test")
	link := New(Options{
		Client:        client,
		Store:         store,
		DeviceUID:     "OBS-AAAAAAAAAAAA",
		AgentVersion:  "test",
		BootID:        "boot-1",
		HeartbeatS:    300, // 测试窗口内不会触发
		PollIntervalS: 1,
		ProbeBaseS:    time.Hour, // 测试期间不探测 WS
		ProbeMaxS:     time.Hour,
	})
	return link, store
}

// 端到端（HTTP 载体）：ping → 回 pong 且游标推进；命令 → pending 落盘 +
// 游标同提交；ack → outbox FIFO 删除。
func TestLinkHTTPPhaseEndToEnd(t *testing.T) {
	f := newFakeServer(t)
	// 第 1 轮：回一条 ping；第 2 轮：回一条 command；第 3 轮起空批。
	f.scripts = [][]map[string]any{
		{downEnv("d-ping", "ping", nil)},
		{downEnv("d-cmd", "command", map[string]any{"command_id": "c-1", "action": "sysinfo"})},
	}
	f.ackIDs = []string{"", "u-hello"} // 第 2 轮确认 hello 已收到

	link, store := newTestLink(t, f)
	// 预置一条待发 hello（对齐 sendHello 行为）。
	if err := link.Send("hello", map[string]any{"agent_version": "test", "protocol": 3, "boot_id": "boot-1", "device_uid": "OBS-AAAAAAAAAAAA"}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go link.Run(ctx)

	waitFor(t, time.Second*10, func() bool {
		snap := store.Snapshot()
		return snap.DownCursor == "d-cmd" && len(snap.PendingCommands) == 1
	}, "命令 pending+游标未同提交")

	snap := store.Snapshot()
	if snap.PendingCommands[0].CommandID != "c-1" || snap.PendingCommands[0].Type != "command" {
		t.Fatalf("pending 内容不符: %+v", snap.PendingCommands[0])
	}
	// pong 应已发出（某轮 uplink items 里有 pong）。
	foundPong := false
	foundLastAck := false
	for i := range f.uplinkCount() {
		for _, it := range f.uplinkItems(i) {
			m := it.(map[string]any)
			if m["t"] == "pong" {
				foundPong = true
			}
		}
		if la, _ := f.uplinks[i]["last_ack_id"].(string); la == "d-ping" {
			foundLastAck = true
		}
	}
	if !foundPong {
		t.Fatalf("ping 未得到 pong 回执")
	}
	if !foundLastAck {
		t.Fatalf("上行批次未回带下行游标 d-ping")
	}

	// 第 4 轮脚本：空批 + ack_id=u-hello → outbox 的 hello 应被 FIFO 删除。
	f.mu.Lock()
	f.ackIDs = append(f.ackIDs, "u-hello")
	f.mu.Unlock()
	waitFor(t, time.Second*10, func() bool {
		return len(store.Snapshot().Outbox) == 0
	}, "ack_id 未删除 outbox 中的 hello")

	// 命令完成：结果入 outbox + pending 移除（同一提交，由命令层调用）。
	result := envelope.NewEnvelope("result", map[string]any{"command_id": "c-1", "ok": true}, 1000, "u-result")
	if err := store.CompleteCommand("d-cmd", result); err != nil {
		t.Fatal(err)
	}
	snap = store.Snapshot()
	if len(snap.PendingCommands) != 0 || len(snap.Outbox) != 1 {
		t.Fatalf("完成提交不符: pending=%d outbox=%d", len(snap.PendingCommands), len(snap.Outbox))
	}

	cancel()
	link.Close()
}

// 401 → 终态 410 的映射走同一入口（RaiseForStatus 已测，这里测终态停止）。
func TestLinkGoneStopsRun(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(410)
	}))
	defer srv.Close()
	dir := t.TempDir()
	store, _ := state.Open(filepath.Join(dir, "agent-state.json"))
	client := NewClient([]string{srv.URL}, "tok-0", "test")
	link := New(Options{Client: client, Store: store, AgentVersion: "test", HeartbeatS: 300, PollIntervalS: 1, ProbeBaseS: time.Hour, ProbeMaxS: time.Hour})
	done := make(chan struct{})
	go func() { link.Run(context.Background()); close(done) }()
	select {
	case <-done:
		if !link.Terminated() {
			t.Fatalf("410 应进入终态")
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("410 后 Run 未停止")
	}
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("超时：%s", msg)
}

func TestLinkControlCallbackHTTP(t *testing.T) {
	f := newFakeServer(t)
	f.scripts = [][]map[string]any{
		{downEnv("d-ctrl", "control", map[string]any{"action": "start", "session": "tok-ctl"})},
	}
	link, store := newTestLink(t, f)
	got := make(chan map[string]any, 1)
	link.opts.OnControl = func(body map[string]any) { got <- body }
	if err := link.Send("hello", map[string]any{"agent_version": "test", "protocol": 3, "boot_id": "boot-1", "device_uid": "OBS-AAAAAAAAAAAA"}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go link.Run(ctx)
	waitFor(t, 10*time.Second, func() bool { return store.Snapshot().DownCursor == "d-ctrl" }, "control 信封游标未推进")
	select {
	case body := <-got:
		if body["action"] != "start" || body["session"] != "tok-ctl" {
			t.Fatalf("control body 不符: %+v", body)
		}
	case <-time.After(time.Second):
		t.Fatal("OnControl 未收到回调")
	}
	cancel()
	link.Close()
}

func TestLinkSendControlFrameBinaryOverWS(t *testing.T) {
	upgrader := websocket.Upgrader{}
	received := make(chan []byte, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		for {
			mt, raw, err := ws.ReadMessage()
			if err != nil {
				return
			}
			if mt == websocket.BinaryMessage {
				received <- append([]byte(nil), raw...)
				return
			}
		}
	}))
	defer srv.Close()
	dir := t.TempDir()
	store, _ := state.Open(filepath.Join(dir, "agent-state.json"))
	client := NewClient([]string{srv.URL}, "tok-0", "test")
	link := New(Options{Client: client, Store: store, AgentVersion: "test", HeartbeatS: 300, PollIntervalS: 1, ProbeBaseS: time.Hour, ProbeMaxS: time.Hour})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go link.Run(ctx)
	waitFor(t, 5*time.Second, func() bool { return link.Carrier() == "ws" }, "WS 载具未连上")
	payload := []byte{0xFF, 0xD8, 0x01, 0x02, 0xFF, 0xD9}
	waitFor(t, 5*time.Second, func() bool { return link.SendControlFrame("tok-ws", payload, 1730000000999) }, "SendControlFrame 未被接受")
	select {
	case blob := <-received:
		header, body, err := envelope.DecodeBinary(blob)
		if err != nil {
			t.Fatalf("二进制帧解码失败: %v", err)
		}
		if header["t"] != "ctrl" || header["session"] != "tok-ws" {
			t.Fatalf("帧头不符: %+v", header)
		}
		if string(body) != string(payload) {
			t.Fatalf("载荷不符: %v", body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("WS 未收到二进制控制帧")
	}
	cancel()
	link.Close()
}
