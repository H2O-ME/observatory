package link

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/H2O-ME/observatory/agent-go/internal/controlframe"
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

	// WS 握手失败先按 1s/3s/5s 快速重试（约 9s）才降级 HTTP。
	waitFor(t, time.Second*20, func() bool {
		snap := store.Snapshot()
		if snap.DownCursor != "d-cmd" || len(snap.PendingCommands) != 1 {
			return false
		}
		// 内存游标必须随命令信封同步推进：否则心跳/pong/hello 回带的
		// last_ack_id 会落后，服务端无法确认该命令下行并反复重投。
		link.mu.Lock()
		memCursor := link.downCursor
		link.mu.Unlock()
		return memCursor == "d-cmd"
	}, "命令 pending+游标（磁盘与内存）未同提交")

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

// WS 握手非 410（如 500）、随后 HTTP 长轮询收到 410：也必须进入终态停止，
// 不能卡在 WS 失败 ↔ HTTP 410 的循环里。
func TestLinkHTTPGoneTerminatesWhenWSHandshakeFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(410)
	}))
	defer srv.Close()
	dir := t.TempDir()
	store, _ := state.Open(filepath.Join(dir, "agent-state.json"))
	client := NewClient([]string{srv.URL}, "tok-0", "test")
	link := New(Options{
		Client: client, Store: store, AgentVersion: "test",
		HeartbeatS: 300, PollIntervalS: 1, ProbeBaseS: time.Hour, ProbeMaxS: time.Hour,
	})
	done := make(chan struct{})
	go func() { link.Run(context.Background()); close(done) }()
	select {
	case <-done:
		if !link.Terminated() {
			t.Fatalf("HTTP 410 应进入终态")
		}
	// WS 握手 500 先按 1s/3s/5s 快速重试（约 9s）才进入 HTTP 并收到 410。
	case <-time.After(15 * time.Second):
		t.Fatalf("HTTP 410 后 Run 未停止")
	}
}

// flushWS 与 HTTP 载体同规则：单轮最多 BatchMaxItems 条、超 1MiB 信封丢弃，
// 余量由下一轮发送。
func TestFlushWSCapsBatchAndDropsOversize(t *testing.T) {
	upgrader := websocket.Upgrader{}
	msgs := make(chan string, BatchMaxItems*2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		for {
			_, raw, err := ws.ReadMessage()
			if err != nil {
				return
			}
			msgs <- string(raw)
		}
	}))
	defer srv.Close()
	dir := t.TempDir()
	store, _ := state.Open(filepath.Join(dir, "agent-state.json"))
	client := NewClient([]string{srv.URL}, "tok-0", "test")
	link := New(Options{
		Client: client, Store: store, AgentVersion: "test",
		HeartbeatS: 300, PollIntervalS: 1, ProbeBaseS: time.Hour, ProbeMaxS: time.Hour,
	})
	big := envelope.NewEnvelope("event", map[string]any{
		"event": "big", "pad": strings.Repeat("x", envelope.MaxEnvelopeBytes+100),
	}, 1, "u-big")
	if err := store.EnqueueOutbox(big); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < BatchMaxItems+1; i++ {
		if err := link.Send("event", map[string]any{"event": "e", "i": i}); err != nil {
			t.Fatal(err)
		}
	}
	ws, _, err := websocket.DefaultDialer.Dial(wsURL(srv.URL), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	sent := map[string]bool{}
	if err := link.flushWS(ws, sent); err != nil {
		t.Fatalf("首轮 flush 失败: %v", err)
	}
	if len(sent) != BatchMaxItems {
		t.Fatalf("首轮应最多写 %d 条，实际 %d", BatchMaxItems, len(sent))
	}
	snap := store.Snapshot()
	// outbox 条目只有服务端 ack 才删除；首轮后应仍有 65 条小信封，其中 64 条
	// 已标记 sent、恰好 1 条留给下一轮；超限条目已被丢弃。
	if len(snap.Outbox) != BatchMaxItems+1 {
		t.Fatalf("首轮后 outbox 应为 %d 条小信封，实际 %d", BatchMaxItems+1, len(snap.Outbox))
	}
	unsent := 0
	for _, env := range snap.Outbox {
		if env.ID == "u-big" {
			t.Fatalf("超限信封应被丢弃")
		}
		if !sent[env.ID] {
			unsent++
		}
	}
	if unsent != 1 {
		t.Fatalf("首轮后未发送条目应为 1，实际 %d", unsent)
	}
	for i := 0; i < BatchMaxItems; i++ {
		select {
		case <-msgs:
		case <-time.After(3 * time.Second):
			t.Fatalf("服务端只收到 %d 条", i)
		}
	}
	if err := link.flushWS(ws, sent); err != nil {
		t.Fatalf("次轮 flush 失败: %v", err)
	}
	select {
	case <-msgs:
	case <-time.After(3 * time.Second):
		t.Fatal("次轮剩余 1 条未发送")
	}
}

// ctx 取消（停机）时载体循环必须退出：否则 HTTP 阶段会把 "context canceled"
// 当普通错误立即重试，变成无退出条件的忙循环。
func TestLinkRunStopsOnContextCancel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"v":3,"items":[]}`))
	}))
	defer srv.Close()
	dir := t.TempDir()
	store, _ := state.Open(filepath.Join(dir, "agent-state.json"))
	client := NewClient([]string{srv.URL}, "tok-0", "test")
	link := New(Options{
		Client: client, Store: store, AgentVersion: "test",
		HeartbeatS: 300, PollIntervalS: 1, ProbeBaseS: time.Hour, ProbeMaxS: time.Hour,
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { link.Run(ctx); close(done) }()
	// WS 握手失败先按 1s/3s/5s 快速重试（约 9s）才降级 HTTP。
	waitFor(t, 15*time.Second, func() bool { return link.Carrier() == "http" }, "未进入 HTTP 载体")
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("ctx 取消后 Link.Run 未退出")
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

func TestLinkControlSlotMergesDeltaFrames(t *testing.T) {
	l := &Link{carrier: "ws", ctrlWake: newWake()}
	full, err := controlframe.Encode(1, 0, 128, 64, 1, []byte("FULL"), nil)
	if err != nil {
		t.Fatalf("整帧编码失败: %v", err)
	}
	d2, err := controlframe.Encode(2, 1, 128, 64, 2, nil, []controlframe.Tile{{X: 0, Y: 0, W: 64, H: 64, Data: []byte("T2")}})
	if err != nil {
		t.Fatalf("补丁2编码失败: %v", err)
	}
	d3, err := controlframe.Encode(3, 2, 128, 64, 3, nil, []controlframe.Tile{
		{X: 0, Y: 0, W: 64, H: 64, Data: []byte("T3")},
		{X: 64, Y: 0, W: 64, H: 64, Data: []byte("X3")},
	})
	if err != nil {
		t.Fatalf("补丁3编码失败: %v", err)
	}
	if !l.SendControlFrame("s1", full, 1) || !l.SendControlFrame("s1", d2, 2) || !l.SendControlFrame("s1", d3, 3) {
		t.Fatal("SendControlFrame 应被接受")
	}
	l.ctrlMu.Lock()
	frame := l.ctrlSlot
	l.ctrlMu.Unlock()
	if frame == nil {
		t.Fatal("单槽为空")
	}
	merged, err := controlframe.Decode(frame.payload)
	if err != nil {
		t.Fatalf("合并后容器解析失败: %v", err)
	}
	if !merged.IsFull() || merged.Seq != 3 || merged.Base != 0 || len(merged.Tiles) != 2 {
		t.Fatalf("合并结果不符: %+v", merged)
	}
	got := map[[2]int]string{}
	for _, tile := range merged.Tiles {
		got[[2]int{tile.X, tile.Y}] = string(tile.Data)
	}
	if got[[2]int{0, 0}] != "T3" || got[[2]int{64, 0}] != "X3" {
		t.Fatalf("格子合并不符: %v", got)
	}
}

func TestControlFrameMergeOrdersNewStripsAfterOldAndPrunesCovered(t *testing.T) {
	// 0.3.44 条带语义：新补丁必须后画；被新条带完整覆盖的旧格剪掉。
	old, err := controlframe.Encode(2, 1, 192, 64, 2, nil, []controlframe.Tile{
		{X: 64, Y: 0, W: 64, H: 64, Data: []byte("OLD-B")},
		{X: 128, Y: 0, W: 64, H: 64, Data: []byte("OLD-C")},
	})
	if err != nil {
		t.Fatal(err)
	}
	next, err := controlframe.Encode(3, 2, 192, 64, 3, nil, []controlframe.Tile{
		{X: 64, Y: 0, W: 128, H: 64, Data: []byte("NEW-STRIP")},
	})
	if err != nil {
		t.Fatal(err)
	}
	mergedRaw, ok := controlframe.Merge(old, next)
	if !ok {
		t.Fatal("应能合并")
	}
	merged, err := controlframe.Decode(mergedRaw)
	if err != nil {
		t.Fatal(err)
	}
	if merged.Base != 1 || len(merged.Tiles) != 1 || string(merged.Tiles[0].Data) != "NEW-STRIP" {
		t.Fatalf("被覆盖旧格应剪掉: %+v", merged)
	}

	old2, _ := controlframe.Encode(2, 1, 192, 64, 2, nil, []controlframe.Tile{
		{X: 0, Y: 0, W: 128, H: 64, Data: []byte("OLD-STRIP")},
	})
	next2, _ := controlframe.Encode(3, 2, 192, 64, 3, nil, []controlframe.Tile{
		{X: 64, Y: 0, W: 64, H: 64, Data: []byte("NEW-CELL")},
	})
	mergedRaw2, _ := controlframe.Merge(old2, next2)
	merged2, _ := controlframe.Decode(mergedRaw2)
	if len(merged2.Tiles) != 2 ||
		string(merged2.Tiles[0].Data) != "OLD-STRIP" || string(merged2.Tiles[1].Data) != "NEW-CELL" {
		t.Fatalf("时间序不符: %+v", merged2)
	}
}

func TestLinkControlHealthTracksSendMSAndDrops(t *testing.T) {
	l := &Link{carrier: "ws", ctrlWake: newWake()}
	if _, _, ok := l.ControlHealth(); ok {
		t.Fatal("无样本时 ok 应为 false")
	}
	l.ctrlMu.Lock()
	l.recordCtrlSendLocked(100)
	l.recordCtrlSendLocked(300)
	l.ctrlDrops = 1
	l.ctrlMu.Unlock()

	payload, _ := controlframe.Encode(1, 0, 128, 64, 1, []byte("F1"), nil)
	l.SendControlFrame("s1", payload, 1)

	avgMS, drops, ok := l.ControlHealth()
	if !ok || avgMS != 200 || drops != 1 {
		t.Fatalf("首次健康查询不符: avg=%.0f drops=%d ok=%v", avgMS, drops, ok)
	}
	_, dropsAgain, _ := l.ControlHealth()
	if dropsAgain != 0 {
		t.Fatalf("丢帧游标应已消费: %d", dropsAgain)
	}

	l.dropAllControlFrames()
	if _, _, ok := l.ControlHealth(); ok {
		t.Fatal("断链清样本后 ok 应为 false")
	}
}

func TestLinkOnDownlinkDedupsRetransmittedCommandEnvelope(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	link, store := newTestLink(t, &fakeServer{srv: srv})
	raw, err := json.Marshal(downEnv("srv-exec-1", "command", map[string]any{"command_id": "cmd-1", "type": "exec", "command": "whoami"}))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		env, err := envelope.Decode(raw)
		if err != nil {
			t.Fatal(err)
		}
		if err := link.onDownlink(env); err != nil {
			t.Fatal(err)
		}
	}
	snap := store.Snapshot()
	if len(snap.PendingCommands) != 1 || snap.DownCursor != "srv-exec-1" {
		t.Fatalf("重传命令必须去重且游标推进: pending=%d cursor=%s", len(snap.PendingCommands), snap.DownCursor)
	}
}

func TestLinkSendAddsDeviceTimeMS(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	link, store := newTestLink(t, &fakeServer{srv: srv})
	body := map[string]any{"k": "v"}
	if err := link.Send("event", body); err != nil {
		t.Fatal(err)
	}
	if err := link.Send("event", map[string]any{"device_time_ms": int64(12345)}); err != nil {
		t.Fatal(err)
	}
	outbox := store.Snapshot().Outbox
	if len(outbox) != 2 {
		t.Fatalf("outbox 应为 2 条，实际 %d", len(outbox))
	}
	gotMS, ok := outbox[0].Body["device_time_ms"].(int64)
	if !ok || gotMS <= 0 {
		t.Fatalf("Send 应自动附 device_time_ms，实际 %+v", outbox[0].Body)
	}
	if got := outbox[1].Body["device_time_ms"]; got != int64(12345) {
		t.Fatalf("已有 device_time_ms 不应被覆盖，实际 %v", got)
	}
	// clock 为 nil 的裸构造兼容。
	rawLink := &Link{store: store, wake: newWake()}
	if err := rawLink.Send("event", nil); err != nil {
		t.Fatalf("nil clock/nil body 不应失败: %v", err)
	}
}

func TestLinkWSBusinessDownlinkRepliesPongWithoutSelfLoop(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	link, store := newTestLink(t, &fakeServer{srv: srv})

	sendWS := func(id, typ string, body map[string]any) {
		raw, err := json.Marshal(downEnv(id, typ, body))
		if err != nil {
			t.Fatal(err)
		}
		link.handleWSMessage(raw)
	}
	countPongs := func() []map[string]any {
		var pongs []map[string]any
		for _, env := range store.Snapshot().Outbox {
			if env.Type == "pong" {
				pongs = append(pongs, env.Body)
			}
		}
		return pongs
	}

	// ping 由 onDownlink 回一条 pong，handleWSMessage 不重复回。
	sendWS("d-ping-2", "ping", nil)
	if pongs := countPongs(); len(pongs) != 1 {
		t.Fatalf("ping 应恰好回 1 条 pong，实际 %d", len(pongs))
	}
	// 服务端 pong 绝不回复，防自激。
	sendWS("d-pong-1", "pong", nil)
	if pongs := countPongs(); len(pongs) != 1 {
		t.Fatalf("服务端 pong 不应触发新 pong，实际 %d", len(pongs))
	}
	// update_offer 推进游标后立即回一条带新 last_ack_id 与 device_time_ms 的 pong。
	sendWS("d-offer-1", "update_offer", map[string]any{"version": "9.9.9"})
	pongs := countPongs()
	if len(pongs) != 2 {
		t.Fatalf("update_offer 后应累计 2 条 pong，实际 %d", len(pongs))
	}
	last := pongs[len(pongs)-1]
	if last["last_ack_id"] != "d-offer-1" {
		t.Fatalf("pong.last_ack_id 应为 d-offer-1，实际 %v", last["last_ack_id"])
	}
	if ms, ok := last["device_time_ms"].(int64); !ok || ms <= 0 {
		t.Fatalf("pong 应带有效 device_time_ms: %+v", last)
	}
	// 命令类业务下行同样回 pong。
	sendWS("d-cmd-2", "command", map[string]any{"command_id": "c-2", "type": "exec"})
	pongs = countPongs()
	if len(pongs) != 3 || pongs[2]["last_ack_id"] != "d-cmd-2" {
		t.Fatalf("命令下行后 pong 不符: %+v", pongs)
	}
}

func TestSendControlFrameOverwriteIncrementsDrops(t *testing.T) {
	l := &Link{carrier: "ws", ctrlWake: newWake()}
	l.ctrlMu.Lock()
	l.recordCtrlSendLocked(50)
	l.ctrlMu.Unlock()

	if !l.SendControlFrame("s1", []byte("frame-1"), 1) {
		t.Fatal("首帧应接受")
	}
	if _, drops, _ := l.ControlHealth(); drops != 0 {
		t.Fatalf("首帧不应丢帧，实际 drops=%d", drops)
	}
	// 同会话合并/覆盖、跨会话覆盖都算槽位丢帧。
	l.SendControlFrame("s1", []byte("frame-2"), 2)
	l.SendControlFrame("s2", []byte("frame-3"), 3)
	_, drops, ok := l.ControlHealth()
	if !ok || drops != 2 {
		t.Fatalf("两次覆盖应新增 2 次丢帧，实际 drops=%d ok=%v", drops, ok)
	}
	if _, dropsAgain, _ := l.ControlHealth(); dropsAgain != 0 {
		t.Fatalf("丢帧游标消费后不应重复报告: %d", dropsAgain)
	}
}

func TestProbeWSOnceAuthTriggersReauth(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	dir := t.TempDir()
	store, err := state.Open(filepath.Join(dir, "st.json"))
	if err != nil {
		t.Fatal(err)
	}
	reauthCalls := 0
	auth := NewAuthCoordinator(func(ctx context.Context) error {
		reauthCalls++
		return nil
	})
	link := New(Options{
		Client: NewClient([]string{srv.URL}, "bad-tok", "test"),
		Store:  store, Auth: auth, HeartbeatS: 20,
	})
	if link.probeWSOnce(context.Background()) {
		t.Fatal("401 探测应返回 false")
	}
	if reauthCalls != 1 {
		t.Fatalf("probeWSOnce 遇 401 应触发一次 Reauth，实际 %d", reauthCalls)
	}
}

func TestOpenWSClosesLateLoserConnections(t *testing.T) {
	upgrader := websocket.Upgrader{}
	newWSServer := func(handshakeDelay time.Duration) (*httptest.Server, chan string) {
		closedCh := make(chan string, 4)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if handshakeDelay > 0 {
				time.Sleep(handshakeDelay)
			}
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
				_, _, err := conn.ReadMessage()
				if err != nil {
					closedCh <- "closed"
				}
			}()
		}))
		return srv, closedCh
	}
	fastSrv, _ := newWSServer(0)
	defer fastSrv.Close()
	slowSrv, slowClosed := newWSServer(120 * time.Millisecond)
	defer slowSrv.Close()

	store, err := state.Open(filepath.Join(t.TempDir(), "st.json"))
	if err != nil {
		t.Fatal(err)
	}
	client := NewClient([]string{fastSrv.URL, slowSrv.URL}, "tok-0", "test")
	link := New(Options{
		Client: client, Store: store, DeviceUID: "OBS-AAAAAAAAAAAA",
		AgentVersion: "test", BootID: "b1", HeartbeatS: 20, PollIntervalS: 1,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ws, err := link.openWS(ctx)
	if err != nil {
		t.Fatalf("openWS: %v", err)
	}
	defer ws.Close()

	// 慢线路即便 120ms 后才完成握手，也必须被 drainLosers 主动关闭，
	// 不能在服务端挂成孤儿把胜者顶成 replaced。
	select {
	case <-slowClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("慢线路落选 WS 未被关闭（会在服务端残留并互踢正主）")
	}
}
