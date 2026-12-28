package control

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/H2O-ME/observatory/agent-go/internal/capture"
)

// 假 helper：由 launchFixture 以当前测试二进制启动（命令行末尾带标记），
// 逐行读 stdin，每读到一行就写出一帧 "[长度][该行内容]"，stdin EOF 即退出。
func TestManagerHelperProcess(t *testing.T) {
	if !hasArg(helperMarker) {
		return
	}
	reader := bufio.NewReader(os.Stdin)
	var lenBuf [4]byte
	for {
		line, err := reader.ReadString('\n')
		if payload := []byte(strings.TrimSpace(line)); len(payload) > 0 {
			binary.BigEndian.PutUint32(lenBuf[:], uint32(len(payload)))
			_, _ = os.Stdout.Write(lenBuf[:])
			_, _ = os.Stdout.Write(payload)
		}
		if err != nil {
			os.Exit(0)
		}
	}
}

const helperMarker = "control-manager-helper-fixture"

func hasArg(want string) bool {
	for _, arg := range os.Args {
		if arg == want {
			return true
		}
	}
	return false
}

// launchFixture 把管理器的 helper 启动重定向到 TestManagerHelperProcess。
func launchFixture(started chan<- *capture.UserProcess) Launch {
	return func(_ string, _ []string, _ bool) (*capture.UserProcess, error) {
		proc, err := capture.StartUserProcess(
			os.Args[0], []string{"-test.run=^TestManagerHelperProcess$", "--", helperMarker}, true,
		)
		if err == nil && started != nil {
			started <- proc
		}
		return proc, err
	}
}

type fakeSender struct {
	mu     sync.Mutex
	frames []string
	events []sentEvent
}

type sentEvent struct {
	name string
	data map[string]any
}

func (s *fakeSender) SendControlFrame(session string, payload []byte, _ int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.frames = append(s.frames, session+"|"+string(payload))
	return true
}

func (s *fakeSender) DropControlFrames(string) {}

func (s *fakeSender) SendEvent(name string, data map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, sentEvent{name: name, data: data})
}

func (s *fakeSender) frameCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.frames)
}

// waitEvent 等到第一条 name 事件（5 秒内），返回它的 data。
func (s *fakeSender) waitEvent(t *testing.T, name string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		for _, ev := range s.events {
			if ev.name == name {
				s.mu.Unlock()
				return ev.data
			}
		}
		s.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("没有等到 %s 事件", name)
	return nil
}

func waitFrames(t *testing.T, s *fakeSender, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if s.frameCount() >= want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("控制帧不足：期望 %d，实际 %d", want, s.frameCount())
}

func waitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s 超时", what)
	}
}

func startBody(token string, video bool) map[string]any {
	return map[string]any{
		"action": "start", "session": token, "fps": 8, "quality": 40, "video": video, "ttl_s": 60,
	}
}

func inputBody(token string, n int) map[string]any {
	return map[string]any{
		"action": "input", "session": token,
		"ev": map[string]any{"kind": "mouse", "n": float64(n)},
	}
}

func stopBody(token string) map[string]any {
	return map[string]any{"action": "stop", "session": token}
}

func TestParseStartClamps(t *testing.T) {
	opts := parseStart(map[string]any{"fps": float64(99), "quality": float64(1), "ttl_s": float64(5)}, nil)
	if opts.FPS != 15 || opts.Quality != 20 {
		t.Fatalf("fps/quality 未钳制: %+v", opts)
	}
	if opts.LeaseMS != 30_000 {
		t.Fatalf("租约下限应为 30s: %d", opts.LeaseMS)
	}
	if opts.Video != true {
		t.Fatal("缺省应为视频模式")
	}
	long := parseStart(map[string]any{"lease_ms": float64(99_000_000), "video": false}, func() int { return 0 })
	if long.LeaseMS != 3_600_000 || long.Video {
		t.Fatalf("租约上限/video 解析错误: %+v", long)
	}
	if long.MaxWidth != 1024 {
		t.Fatalf("control_max_width 未下发时应取默认 1024: %d", long.MaxWidth)
	}
	args := long.args()
	if args[0] != "--control-helper" || args[len(args)-1] != "3600000" {
		t.Fatalf("helper 参数不对: %v", args)
	}
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "--capture-backend auto") || !strings.Contains(joined, "--capture-lockscreen=true") {
		t.Fatalf("helper 缺省采集后端/锁屏参数不对: %s", joined)
	}
}

// 过期会话的 stop 不能冲掉槽里另一个令牌的 start；同令牌的 stop 则作废它。
func TestIntentSlotSemantics(t *testing.T) {
	m := NewManager(Options{})
	m.setIntent(&intent{start: true, token: "B"})
	m.SubmitStop("A", "stop:stop")
	got := m.takeIntent()
	if got == nil || !got.start || got.token != "B" {
		t.Fatalf("过期 stop 冲掉了 B 的 start: %+v", got)
	}
	m.setIntent(&intent{start: true, token: "B"})
	m.SubmitStop("B", "stop:stop")
	got = m.takeIntent()
	if got == nil || got.start || got.token != "B" {
		t.Fatalf("同令牌 stop 应作废 B 的 start: %+v", got)
	}
	m.setIntent(&intent{start: true, token: "B"})
	m.SubmitStop("", "carrier_lost")
	if got = m.takeIntent(); got == nil || got.start {
		t.Fatalf("空令牌 stop 应停止任意会话: %+v", got)
	}
}

// 输入洪峰之后紧跟的 stop 必须生效（旧实现 start/stop 与输入共用一个有界
// 队列，洪峰时 stop 入队失败被丢，会话只能等租约到期）。
func TestStopSurvivesInputFlood(t *testing.T) {
	started := make(chan *capture.UserProcess, 4)
	m := NewManager(Options{ExePath: "x", Local: true, Sender: &fakeSender{}, Launch: launchFixture(started)})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go m.Run(ctx)

	m.Submit(startBody("T1", false))
	proc := <-started
	for i := 0; i < maxInputBacklog*3; i++ {
		m.Submit(inputBody("T1", i))
	}
	m.Submit(stopBody("T1"))
	waitClosed(t, proc.Done(), "洪峰后的 stop 没有结束 helper")

	// 载体丢失（空令牌 stop）与应用关闭（ctx 取消）同样必须结束 helper。
	m.Submit(startBody("T2", false))
	proc2 := <-started
	m.SubmitStop("", "carrier_lost")
	waitClosed(t, proc2.Done(), "空令牌 stop 没有结束 helper")

	m.Submit(startBody("T3", false))
	proc3 := <-started
	cancel()
	waitClosed(t, proc3.Done(), "ctx 取消没有结束 helper")
}

func TestFramesForwardedAndHelperExitNotifies(t *testing.T) {
	started := make(chan *capture.UserProcess, 4)
	sender := &fakeSender{}
	m := NewManager(Options{ExePath: "x", Local: true, Sender: sender, Launch: launchFixture(started)})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go m.Run(ctx)

	m.Submit(startBody("T1", true))
	proc := <-started
	// 非当前会话的输入绝不转给 helper。
	m.Submit(inputBody("OTHER", 1))
	m.Submit(inputBody("T1", 7))
	waitFrames(t, sender, 1)

	// helper 自己退出（用户注销/崩溃/被杀）→ 上报 control_ended(helper_exited)。
	proc.Kill()
	data := sender.waitEvent(t, "control_ended")
	if data["reason"] != "helper_exited" || data["session"] != "T1" {
		t.Fatalf("control_ended 内容不对: %v", data)
	}
	time.Sleep(100 * time.Millisecond)
	sender.mu.Lock()
	defer sender.mu.Unlock()
	if len(sender.frames) != 1 {
		t.Fatalf("过期会话的输入被转给了 helper: %d 帧", len(sender.frames))
	}
	if !bytes.Contains([]byte(sender.frames[0]), []byte(`"n":7`)) {
		t.Fatalf("转发帧内容不对: %s", sender.frames[0])
	}
}

func TestStartRejectedWhenDisabled(t *testing.T) {
	sender := &fakeSender{}
	calls := 0
	m := NewManager(Options{
		Enabled: func() bool { return false },
		Sender:  sender,
		Launch: func(string, []string, bool) (*capture.UserProcess, error) {
			calls++
			return nil, errFixture
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go m.Run(ctx)
	m.Submit(startBody("T1", true))
	data := sender.waitEvent(t, "control_failed")
	if calls != 0 || data["session"] != "T1" {
		t.Fatalf("禁用时不该启动 helper: calls=%d data=%v", calls, data)
	}
}

// 轮询载具上迟到的 start（经可靠 outbox 在 WS 断开后才送到）不能白起 helper。
func TestStartRejectedOffWebSocket(t *testing.T) {
	sender := &fakeSender{}
	m := NewManager(Options{
		Carrier: func() string { return "http" },
		Sender:  sender,
		Launch: func(string, []string, bool) (*capture.UserProcess, error) {
			return nil, errFixture
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go m.Run(ctx)
	m.Submit(startBody("T1", true))
	data := sender.waitEvent(t, "control_failed")
	if data["session"] != "T1" {
		t.Fatalf("非 WS 载体应上报 control_failed: %v", data)
	}
}

// 会话建立/结束都要通知 OnSessionChange（App 据此在视频控制流期间暂停周期
// 采集）；新会话抢占旧会话时先报旧会话结束。
func TestSessionChangeHook(t *testing.T) {
	started := make(chan *capture.UserProcess, 4)
	hooks := make(chan string, 16)
	m := NewManager(Options{
		ExePath: "x",
		Local:   true,
		Sender:  &fakeSender{},
		Launch:  launchFixture(started),
		OnSessionChange: func(active, video bool) {
			hooks <- fmt.Sprintf("%v/%v", active, video)
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go m.Run(ctx)

	m.Submit(startBody("T1", true))
	<-started
	expectHook(t, hooks, "true/true")
	m.Submit(startBody("T2", false))
	<-started
	expectHook(t, hooks, "false/false")
	expectHook(t, hooks, "true/false")
	m.Submit(stopBody("T2"))
	expectHook(t, hooks, "false/false")
}

func expectHook(t *testing.T, hooks <-chan string, want string) {
	t.Helper()
	select {
	case got := <-hooks:
		if got != want {
			t.Fatalf("会话通知不符：期望 %s，实际 %s", want, got)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("没有等到会话通知 %s", want)
	}
}

var errFixture = &fixtureError{}

type fixtureError struct{}

func (*fixtureError) Error() string { return "fixture: must not launch" }

type fakeABRSender struct {
	fakeSender
	avgMS float64
	drops int
	has   bool
	calls int
}

func (s *fakeABRSender) ControlHealth() (float64, int, bool) {
	s.calls++
	return s.avgMS, s.drops, s.has
}

func TestManagerAdaptQualityDownAndUp(t *testing.T) {
	sender := &fakeABRSender{avgMS: 700, has: true}
	m := NewManager(Options{Sender: sender})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sess := &activeSession{
		ctx:    ctx,
		token:  "tok-abr",
		inputs: make(chan []byte, 16),
		video:  true,
		fps:    4,
		abr:    &abrState{ceiling: 60, quality: 60},
	}

	// 1) 0.3.48 规则：发送均值 700ms > 250*2.2=550 → 降 6（60→54）。
	m.adaptQuality(sess)
	if sess.abr.quality != 54 || len(sess.inputs) != 1 {
		t.Fatalf("应降到 54 并投递 quality 行: q=%d len=%d", sess.abr.quality, len(sess.inputs))
	}
	line := <-sess.inputs
	if !strings.Contains(string(line), `"q":54`) {
		t.Fatalf("quality 行内容不符: %s", line)
	}

	// 2) 健康但连胜不足 4 次不升。
	sender.avgMS = 30
	for i := 0; i < 3; i++ {
		m.adaptQuality(sess)
	}
	if sess.abr.quality != 54 {
		t.Fatalf("健康连胜不足不应升档: %d", sess.abr.quality)
	}
	// 3) 第 4 次健康但受 1s 最小间隔限制（不推墙钟）→ 仍不升。
	m.adaptQuality(sess)
	if sess.abr.quality != 54 {
		t.Fatalf("最小间隔未到不应升档: %d", sess.abr.quality)
	}
	// 4) 手动把 lastAdj 拨回 2s 前，升档 54→60。
	sess.abr.lastAdj = time.Now().Add(-2 * time.Second)
	m.adaptQuality(sess)
	if sess.abr.quality != 60 {
		t.Fatalf("应升到 60: %d", sess.abr.quality)
	}
	// 5) 丢帧立即触发降档（60→54）。
	sender.drops = 2
	sess.abr.lastAdj = time.Now().Add(-2 * time.Second)
	m.adaptQuality(sess)
	if sess.abr.quality != 54 {
		t.Fatalf("丢帧应立即降到 54: %d", sess.abr.quality)
	}
}

// 重复 start 只续租约（支持 ttl_s 与 lease_ms）并向 helper stdin 发租约消息。
func TestDuplicateStartRenewsLeaseAndNotifiesHelper(t *testing.T) {
	started := make(chan *capture.UserProcess, 4)
	sender := &fakeSender{}
	m := NewManager(Options{ExePath: "x", Local: true, Sender: sender, Launch: launchFixture(started)})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go m.Run(ctx)

	m.Submit(startBody("T1", true))
	proc := <-started

	// 等会话注册完成：用 ttl_s=120 重复 start，租约应推到约 120s。
	body := startBody("T1", true)
	body["ttl_s"] = float64(120)
	m.Submit(body)
	// helper fixture 会把收到的 lease 控制行回显成帧。
	waitFrames(t, sender, 1)
	deadline := time.Now().Add(2 * time.Second)
	for {
		sender.mu.Lock()
		found := false
		for _, f := range sender.frames {
			if strings.Contains(f, `"control":"lease"`) {
				found = true
			}
		}
		sender.mu.Unlock()
		if found {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("helper stdin 未收到租约续期消息")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// 再验 lease_ms 优先于 ttl_s，且不重启 helper。
	body2 := startBody("T1", true)
	body2["ttl_s"] = float64(600)
	body2["lease_ms"] = float64(90_000)
	m.Submit(body2)
	m.Submit(stopBody("T1"))
	waitClosed(t, proc.Done(), "stop 未结束原 helper")
	select {
	case <-started:
		t.Fatal("重复 start 不应重启 helper")
	default:
	}
}

// inputs FIFO 塞满时，keyframe 走高优先级通道立即送达且不占用 inputs。
func TestKeyframeSurvivesFullInputQueue(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	ctx, cancel := context.WithCancel(context.Background())
	sess := &activeSession{
		ctx:         ctx,
		cancel:      cancel,
		token:       "T1",
		proc:        &capture.UserProcess{Stdin: w},
		inputs:      make(chan []byte, 16),
		keyframeCh:  make(chan struct{}, 1),
		leaseCh:     make(chan []byte, 4),
		stdinClosed: make(chan struct{}),
		deadline:    time.Now().Add(time.Minute),
	}
	for i := 0; i < cap(sess.inputs); i++ {
		sess.inputs <- []byte(`{"kind":"mouse"}`)
	}

	m := NewManager(Options{})
	m.current = sess
	// 先投递 keyframe 再启动 inputWriter，验证它优先于塞满的 FIFO 写出。
	m.handleInput(map[string]any{"action": "keyframe", "session": "T1"})
	if len(sess.inputs) != 16 {
		t.Fatalf("keyframe 不应进入 inputs 队列: len=%d", len(sess.inputs))
	}
	go m.inputWriter(sess)

	lineCh := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(r).ReadString('\n')
		lineCh <- line
	}()
	select {
	case line := <-lineCh:
		if strings.TrimSpace(line) != `{"control":"keyframe"}` {
			t.Fatalf("第一条写出的应为 keyframe，实际 %q", line)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("inputs 满时 keyframe 未写出")
	}
	cancel()
	w.Close()
}

func TestLaunchScopeOptions(t *testing.T) {
	for _, tc := range []struct {
		name  string
		scope func() string
		want  string
	}{
		{"nil 默认 session", nil, "session"},
		{"空串回落 session", func() string { return "  " }, "session"},
		{"console", func() string { return "console" }, "console"},
	} {
		gotScope := ""
		m := NewManager(Options{
			Scope: tc.scope,
			LaunchScope: func(_ string, _ []string, _ bool, scope string) (*capture.UserProcess, error) {
				gotScope = scope
				return nil, errFixture
			},
		})
		if _, err := m.launchHelper(nil); err != errFixture || gotScope != tc.want {
			t.Fatalf("%s: scope=%q err=%v，期望 %q", tc.name, gotScope, err, tc.want)
		}
	}

	// 旧测试只注入 Launch 时仍调用 Launch。
	calledLegacy := false
	m := NewManager(Options{
		Scope: func() string { return "console" },
		Launch: func(string, []string, bool) (*capture.UserProcess, error) {
			calledLegacy = true
			return nil, errFixture
		},
	})
	_, _ = m.launchHelper(nil)
	if !calledLegacy {
		t.Fatal("仅注入 Launch 时应兼容调用旧签名")
	}
}
