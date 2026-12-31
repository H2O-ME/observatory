// Link：唯一链路的编排核心——载具循环、心跳、下行分发。
// 铁律（COMPATIBILITY.md §7）：命令"接收+游标推进"同一提交；结果入 outbox +
// 移除 pending 同一提交；下行游标只在成功消化后推进（F32）。
package link

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"github.com/H2O-ME/observatory/agent-go/internal/controlframe"
	"github.com/H2O-ME/observatory/agent-go/internal/envelope"
	"github.com/H2O-ME/observatory/agent-go/internal/state"
)

// Options 构建链路的依赖注入面。
type Options struct {
	Client          *Client
	Store           *state.Store
	Clock           *Clock
	Auth            *AuthCoordinator
	DeviceUID       string
	HostUID         string // 同机主机身份（服务端把 Go 伴生挂到主机卡片）
	AgentImpl       string // "go"（服务端据此标记设备实现类型）
	AgentVersion    string
	BootID          string
	HeartbeatS      int64 // 心跳间隔（config 钳制后的值）
	PollIntervalS   int64 // HTTP 轮询最小间隔
	ProbeBaseS      time.Duration
	ProbeMaxS       time.Duration
	OnCarrierChange func(previous, current, reason string)
	// OnServerConfig 服务端 welcome/config 推送的生效设置（agent_view 白名单）。
	// App 据此刷新 exec_enabled 等门控并落盘。
	OnServerConfig func(config map[string]any)
	// HeartbeatPayload 心跳/hello 的附加载荷（sysinfo、state.capture 等）。
	// 与 Python _heartbeat_payload 对齐；App 注入。
	HeartbeatPayload func() map[string]any
	// OnControl 服务端下行 control 信封（start/input/stop）。
	// 回调只负责投递到控制事件队列，不得阻塞链路读循环。
	OnControl func(body map[string]any)
	// OnUpdateOffer 服务端下行 update_offer（含 welcome.update_offer）：
	// 交给 App 的 update 处理器（无回执内部派发，与 Python 语义一致）。
	OnUpdateOffer func(body map[string]any)
	// OnRelayOffer 服务端下行 relay_offer（推流 sidecar 托管配置）：
	// 无回执内部信封，回调必须非阻塞（仅投递到 sidecar 队列）。
	OnRelayOffer func(body map[string]any)
	// OnUninstall 服务端裸 uninstall 下行信封（无 command_id）：
	// 交给 App 的 uninstall 处理器内部派发，与 Python runtime 对齐。
	OnUninstall func()
}

// Link 唯一链路。Send/Recv 语义与 Python 版逐字段一致。
type Link struct {
	client *Client
	store  *state.Store
	clock  *Clock
	auth   *AuthCoordinator
	opts   Options
	policy *CarrierPolicy

	mu                sync.Mutex
	heartbeatS        int64
	serverVersion     string
	carrier           string
	closing           bool
	terminated        bool
	lastError         string
	downCursor        string // 内存态游标；持久化在 state.DownCursor
	lastCursorPersist time.Time
	// recentCmdIDs 0.3.50：近 15 分钟已接收的命令信封 id（防服务端 outbox 重传双执行；
	// 重启后由持久化 pending + Store.ReceiveCommand 去重兜底）。由 mu 保护。
	recentCmdIDs map[string]time.Time
	wake         wakeChan
	hbWake       wakeChan

	// 实时控制帧单槽：本机同一时刻只有一个控制会话，新帧覆盖尚未写出的旧帧
	// （拥塞丢旧帧保新帧，队列永远不会无界堆积），由 WS 主循环写出。
	ctrlMu   sync.Mutex
	ctrlSlot *controlFrame
	ctrlWake wakeChan
	// ctrlSendMS/ctrlDrops 0.3.44：ABR 信号——最近 8 次控制帧实际发送毫秒与
	// 累计丢帧数（ctrlDropsSeen 是 ControlHealth 上次已报告的游标）。全部由
	// ctrlMu 保护；载体断开时随 dropAllControlFrames 一起清零。
	ctrlSendMS    []float64
	ctrlDrops     int
	ctrlDropsSeen int

	// 假死自检专用原子指标：读它们绝不取 l.mu（防止锁死时自检器一并卡死）。
	carrierActive   atomic.Bool
	lastInboundNano atomic.Int64
}

// noteInbound 记录收到任何服务端 WS/HTTP 有效字节（读泵/轮询循环存活证据）。
func (l *Link) noteInbound() {
	l.lastInboundNano.Store(time.Now().UnixNano())
}

// LastInboundAge 距上次收到服务端下行/应答的时长；从未收到返回 -1。
func (l *Link) LastInboundAge() time.Duration {
	v := l.lastInboundNano.Load()
	if v == 0 {
		return -1
	}
	return time.Since(time.Unix(0, v))
}

// CarrierActive 载体当前是否在线（原子读取，不加锁）。
func (l *Link) CarrierActive() bool {
	return l.carrierActive.Load()
}

// controlFrame 待写出的最新一帧控制画面（0.3.43：存载荷以便按 seq/base 合并增量）。
type controlFrame struct {
	session string
	tsMS    int64
	payload []byte
}

// wake 非阻塞唤醒通道；inflight 在途长轮询放弃后立刻带上新上行重发。
type wakeChan chan struct{}

func newWake() wakeChan { return make(chan struct{}, 1) }
func (w wakeChan) signal() {
	select {
	case w <- struct{}{}:
	default:
	}
}
func (w wakeChan) drain() {
	select {
	case <-w:
	default:
	}
}
func (w wakeChan) wait(d time.Duration) bool {
	select {
	case <-w:
		return true
	case <-time.After(d):
		return false
	}
}

// New 构建链路。
func New(opts Options) *Link {
	if opts.Clock == nil {
		opts.Clock = &Clock{}
	}
	return &Link{
		client:     opts.Client,
		store:      opts.Store,
		clock:      opts.Clock,
		auth:       opts.Auth,
		opts:       opts,
		policy:     NewCarrierPolicy(nil, opts.ProbeBaseS, opts.ProbeMaxS),
		heartbeatS: opts.HeartbeatS,
		wake:       newWake(),
		hbWake:     newWake(),
		ctrlWake:   newWake(),
	}
}

// RequestHeartbeat 非阻塞请求立即发送一次心跳（会话锁屏/解锁/登录/注销事件
// 触发，避免等满整个心跳周期才在控制台看到桌面状态变化）。
func (l *Link) RequestHeartbeat() {
	if l == nil || l.isClosing() {
		return
	}
	l.hbWake.signal()
}

// —— 状态面 ————————————————————————————————————————————————

// Carrier 当前载体（"ws"|"http"|""）。
func (l *Link) Carrier() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.carrier
}

// Terminated 是否已进入终态（410/4410：设备被卸载）。
func (l *Link) Terminated() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.terminated
}

// LastError 最近一次错误（诊断用）。
func (l *Link) LastError() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.lastError
}

// HeartbeatIntervalS 当前心跳间隔。
func (l *Link) HeartbeatIntervalS() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.heartbeatS
}

func (l *Link) setLastError(err error) {
	l.mu.Lock()
	l.lastError = err.Error()
	l.mu.Unlock()
}

// setCarrier 载体切换（link.py:1589-1610）。
func (l *Link) setCarrier(carrier, reason string) {
	l.carrierActive.Store(carrier != "")
	l.mu.Lock()
	previous := l.carrier
	if previous == carrier {
		l.mu.Unlock()
		return
	}
	l.carrier = carrier
	l.mu.Unlock()
	if carrier != "" {
		// 载体刚上线（可能尚未收到任何字节）给一个全新观察窗口，避免启动即误杀。
		l.lastInboundNano.Store(time.Now().UnixNano())
	}
	if carrier == "" {
		log.Printf("链路载体下线（%s）", reason)
	} else {
		log.Printf("链路载体切换：%s -> %s（%s）", orEmpty(previous), carrier, reason)
	}
	if l.opts.OnCarrierChange != nil {
		l.opts.OnCarrierChange(previous, carrier, reason)
	}
}

func orEmpty(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

// terminate 终态：设备已被服务端标记卸载，不再重连（link.py:1612-1618）。
func (l *Link) terminate(reason string) {
	l.mu.Lock()
	l.terminated = true
	l.closing = true
	l.lastError = reason
	l.mu.Unlock()
	log.Printf("链路进入终态：%s（设备已被服务端标记卸载，不再重连）", reason)
	l.setCarrier("", reason)
}

func (l *Link) isClosing() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.closing
}

// Close 停止链路（幂等）。
func (l *Link) Close() {
	l.mu.Lock()
	l.closing = true
	l.mu.Unlock()
}

// Wake 唤醒载具立即 flush outbox（命令 worker 结果落盘后调用）。
func (l *Link) Wake() { l.signalWake() }

// —— 上行 ————————————————————————————————————————————————

// Send 把一条上行信封入 outbox 并唤醒载具（结果先落盘再发送）。
func (l *Link) Send(kind string, body map[string]any) error {
	nowMS := time.Now().UnixMilli()
	if l.clock != nil {
		nowMS = l.clock.DeviceNowMS()
	}
	if body == nil {
		body = map[string]any{}
	}
	if _, ok := body["device_time_ms"]; !ok {
		body["device_time_ms"] = nowMS
	}
	env := envelope.NewEnvelope(kind, body, nowMS, "")
	if err := l.store.EnqueueOutbox(env); err != nil {
		return fmt.Errorf("上行入队失败: %w", err)
	}
	l.signalWake()
	return nil
}

// SendWait 入队一条上行并等待服务端 ack 从 outbox 中移除它（或超时）。
// 用于 update_ready 这类进程即将停服前的关键事件：尽量确保事件已送达。
func (l *Link) SendWait(ctx context.Context, kind string, body map[string]any, timeout time.Duration) error {
	env := envelope.NewEnvelope(kind, body, l.clock.DeviceNowMS(), "")
	if err := l.store.EnqueueOutbox(env); err != nil {
		return fmt.Errorf("上行入队失败: %w", err)
	}
	l.signalWake()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		snap := l.store.Snapshot()
		found := false
		for _, item := range snap.Outbox {
			if item.ID == env.ID {
				found = true
				break
			}
		}
		if !found {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return fmt.Errorf("等待服务端确认超时（%s）", kind)
}

// SendControlFrame 入队一帧实时控制画面（仅 WS 载体）；返回是否接受。
// 单槽合并：新帧覆盖尚未写出的旧帧，避免慢上行下帧队列无界堆积。
func (l *Link) SendControlFrame(session string, payload []byte, tsMS int64) bool {
	if session == "" || len(payload) == 0 {
		return false
	}
	l.mu.Lock()
	carrier := l.carrier
	l.mu.Unlock()
	if carrier != "ws" {
		return false
	}
	payloadCopy := append([]byte(nil), payload...)
	l.ctrlMu.Lock()
	if l.ctrlSlot != nil {
		if l.ctrlSlot.session == session {
			if merged, ok := controlframe.Merge(l.ctrlSlot.payload, payloadCopy); ok {
				payloadCopy = merged
			}
		}
		// 尚未写出的旧帧被覆盖/合并：计一次拥塞丢帧供 ABR 降画质。
		l.ctrlDrops++
	}
	l.ctrlSlot = &controlFrame{session: session, tsMS: tsMS, payload: payloadCopy}
	l.ctrlMu.Unlock()
	l.ctrlWake.signal()
	return true
}

// DropControlFrames 丢弃某个控制会话尚未发出的控制帧（session 为空清空全部）。
func (l *Link) DropControlFrames(session string) {
	l.ctrlMu.Lock()
	if session == "" || (l.ctrlSlot != nil && l.ctrlSlot.session == session) {
		l.ctrlSlot = nil
	}
	l.ctrlMu.Unlock()
}

func (l *Link) dropAllControlFrames() {
	l.DropControlFrames("")
	// 载体断开：ABR 样本全部作废，重连后从新样本重新评估，不把旧连接的
	// 拥塞背到新连接上。
	l.ctrlMu.Lock()
	l.ctrlSendMS = l.ctrlSendMS[:0]
	l.ctrlDrops = 0
	l.ctrlDropsSeen = 0
	l.ctrlMu.Unlock()
}

// ControlHealth 0.3.44 ABR 信号：最近 8 次控制帧发送的均值毫秒与自上次
// 调用以来的新增丢帧数。没有任何已完成发送时 ok=false。
func (l *Link) ControlHealth() (avgSendMS float64, newDrops int, ok bool) {
	l.ctrlMu.Lock()
	defer l.ctrlMu.Unlock()
	if len(l.ctrlSendMS) == 0 {
		// 尚未完成任何发送：无均值可判（消费游标不推进，避免漏掉首帧前的超时）。
		return 0, 0, false
	}
	sum := 0.0
	for _, v := range l.ctrlSendMS {
		sum += v
	}
	newDrops = l.ctrlDrops - l.ctrlDropsSeen
	l.ctrlDropsSeen = l.ctrlDrops
	return sum / float64(len(l.ctrlSendMS)), newDrops, true
}

// recordCtrlSendLocked 记录一次完成的控制帧发送耗时（调用方持有 ctrlMu）。
// 窗口 8：约 2 秒的 4fps 历史足够平滑瞬时抖动，又能跟上带宽变化。
func (l *Link) recordCtrlSendLocked(elapsedMS float64) {
	if elapsedMS < 0 {
		elapsedMS = 0
	}
	l.ctrlSendMS = append(l.ctrlSendMS, elapsedMS)
	if len(l.ctrlSendMS) > 8 {
		l.ctrlSendMS = l.ctrlSendMS[1:]
	}
}

// flushControlWS 写出最新的待发控制帧（调用方为 WS 主循环，天然单写者）。
func (l *Link) flushControlWS(ws *websocket.Conn) error {
	l.ctrlMu.Lock()
	frame := l.ctrlSlot
	l.ctrlSlot = nil
	l.ctrlMu.Unlock()
	if frame == nil {
		return nil
	}
	blob, err := envelope.EncodeControlFrame(frame.session, frame.tsMS, frame.payload)
	if err != nil {
		log.Printf("控制帧编码失败: %v", err)
		return nil
	}
	// 慢上行/死连接不能无限阻塞心跳与上行文本信封（0.3.28 同语义）；
	// 写超时与文本帧一致（WSWriteTimeoutS），避免比文本帧更短先误杀。
	_ = ws.SetWriteDeadline(time.Now().Add(WSWriteTimeoutS))
	sendStarted := time.Now()
	err = ws.WriteMessage(websocket.BinaryMessage, blob)
	_ = ws.SetWriteDeadline(time.Time{})
	if err != nil {
		// 发送超时/失败计入丢帧。gorilla/websocket 写超时后连接写状态不可安全复用
		// （帧可能只写了一半），因此保留返回错误、由上层关连接重连的安全行为，
		// 不能在坏连接上强行继续写。
		l.ctrlMu.Lock()
		l.ctrlDrops++
		l.ctrlMu.Unlock()
		return mapWSClose(err)
	}
	// 0.3.44：发送成功才计入 ABR 样本（失败意味着连接要重建，样本会随
	// dropAllControlFrames 清零）。
	l.ctrlMu.Lock()
	l.recordCtrlSendLocked(float64(time.Since(sendStarted).Microseconds()) / 1000.0)
	l.ctrlMu.Unlock()
	return nil
}

// sendSafe Send 的容错包装：outbox 满等错误只记日志不向上传（对齐 Python 心跳路径）。
func (l *Link) sendSafe(kind string, body map[string]any) {
	if err := l.Send(kind, body); err != nil {
		log.Printf("%s 入队失败: %v", kind, err)
	}
}

func (l *Link) signalWake() { l.wake.signal() }

// —— 载具循环 ——————————————————————————————————————————————

// Run 载具循环：WS 优先 → 失败降级 HTTP → 稳定后探测 WS 切回（link.py:921-989）。
// 终态（Gone）后返回。
func (l *Link) Run(ctx context.Context) {
	if cur := l.store.Snapshot().DownCursor; cur != "" {
		l.mu.Lock()
		l.downCursor = cur
		l.mu.Unlock()
	}
	l.mu.Lock()
	l.policy = NewCarrierPolicy(nil, l.opts.ProbeBaseS, l.opts.ProbeMaxS)
	l.mu.Unlock()
	for !l.isClosing() && ctx.Err() == nil {
		// 1) 首选 WS。瞬时断链先短退避原地重连，仍失败才落到 HTTP。
		wsErr := l.runWSWithFastRetry(ctx)
		switch KindOf(wsErr) {
		case KindAuth:
			log.Printf("WS 鉴权失败：%v", wsErr)
			l.setLastError(wsErr)
			if reauth := l.reauthOrWait(ctx); reauth {
				continue
			}
			return
		case KindGone:
			l.terminate(goneReason(wsErr))
			return
		case KindRateLimited:
			l.setLastError(wsErr)
			l.mu.Lock()
			delay := min(time.Duration(wsErr.(*Error).RetryAfterS*float64(time.Second)), 120*time.Second)
			if d2 := l.policy.NextReconnectDelay(); d2 > delay {
				delay = d2
			}
			l.mu.Unlock()
			log.Printf("WS 被限流，%.0fs 后再试", delay.Seconds())
			sleepCtx(ctx, delay)
			continue
		case KindClosed:
			return
		}
		if wsErr != nil {
			l.setLastError(wsErr)
			log.Printf("WS 载体不可用（%v），降级到 HTTP 长轮询", wsErr)
		}
		if l.isClosing() {
			return
		}
		// 2) HTTP 长轮询；返回 true 表示探测成功、可以切回 WS。
		upgraded := l.runHTTPPhase(ctx)
		if l.isClosing() || KindOf(l.pullLastError()) == KindGone {
			return
		}
		if upgraded {
			log.Printf("WS 探测成功，切回 WebSocket 载体")
		}
	}
	l.setCarrier("", "载体循环退出")
}

// runWSWithFastRetry 跑 WS 载体；瞬时断链（网络闪断/服务端重启）先按
// 1s/3s/5s 原地重连，避免直接降级 HTTP 等 transport_reprobe_s（默认 120s）
// 期间控制不可用。鉴权/终态/限流/关闭不重试，交给 Run 的 switch 处理。
func (l *Link) runWSWithFastRetry(ctx context.Context) error {
	for attempt := 0; ; attempt++ {
		started := time.Now()
		err := l.runWS(ctx)
		if err == nil || l.isClosing() || ctx.Err() != nil {
			return err
		}
		if time.Since(started) >= WSStableS {
			attempt = -1 // 连接稳定期后断开：重新从最短快速重试开始
		}
		switch KindOf(err) {
		case KindAuth, KindGone, KindRateLimited, KindClosed, KindBadRequest:
			return err
		}
		if attempt >= len(WSFastRetryDelays) {
			return err
		}
		delay := WSFastRetryDelays[attempt]
		log.Printf("WS 瞬时断链（%v），%.0fs 后原地重连（%d/%d）", err, delay.Seconds(), attempt+1, len(WSFastRetryDelays))
		sleepCtx(ctx, delay)
		if l.isClosing() || ctx.Err() != nil {
			return err
		}
	}
}

func (l *Link) pullLastError() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.lastError == "" {
		return nil
	}
	return &Error{Kind: KindUnavailable, Msg: l.lastError}
}

func goneReason(err error) string {
	if le, ok := err.(*Error); ok {
		return le.Msg
	}
	return err.Error()
}

// reauthOrWait 单飞重注册；返回 false 表示要停止（终态/关闭）。
func (l *Link) reauthOrWait(ctx context.Context) bool {
	if l.auth == nil {
		sleepCtx(ctx, ReauthRetryS)
		return !l.isClosing()
	}
	if err := l.auth.Reauth(ctx); err != nil {
		if ctx.Err() != nil {
			return false
		}
		return !l.isClosing()
	}
	return !l.isClosing()
}

func sleepCtx(ctx context.Context, d time.Duration) {
	select {
	case <-time.After(d):
	case <-ctx.Done():
	}
}

// —— 下行分发 ——————————————————————————————————————————————

// onDownlink 处理一条下行信封（link.py:1449-1511 的移植，F32 语义）。
// 返回 error 表示游标未推进、等服务端重投。
func (l *Link) onDownlink(env *envelope.Envelope) error {
	l.mu.Lock()
	previous := l.downCursor
	l.mu.Unlock()

	// body 里的时钟采样与上行确认游标（与下行游标互不混用，规格 §5.6）。
	body := env.Body
	if stm := intFromAny(body["server_time_ms"]); stm > 0 {
		l.clock.Observe(l.clock.DeviceNowMS(), stm, 0)
	}
	if ackID, ok := body["ack_id"].(string); ok && ackID != "" {
		if _, err := l.store.AckThrough(ackID); err != nil {
			log.Printf("ack_id=%s 推进 outbox 失败: %v", ackID, err)
		}
	}

	switch env.Type {
	case "ping":
		l.replyPong()
		return l.advance(env.ID)
	case "pong":
		// 心跳回执：只用于 ack_id/时钟校准，不进业务队列。
		return l.advance(env.ID)
	case "welcome":
		l.applyWelcome(body)
		return l.advance(env.ID)
	case "config":
		l.applyConfig(body)
		return l.advance(env.ID)
	case "control":
		// 实时控制（start/input/stop）：处理完推进游标；回调只投递事件不阻塞。
		if l.opts.OnControl != nil {
			l.opts.OnControl(env.Body)
		}
		if action, _ := env.Body["action"].(string); action == "input" {
			// 输入事件是瞬态高频（可达 30Hz）：只更新内存游标，落盘做节流，
			// 否则每个鼠标移动都 fsync 一次状态文件（Python 0.3.1 F33 同因）。
			return l.advanceTransient(env.ID)
		}
		return l.advance(env.ID)
	case "update_offer":
		// 无回执内部信封（runtime.py:1054）：交给 update 处理器，不阻塞重投。
		if l.opts.OnUpdateOffer != nil {
			l.opts.OnUpdateOffer(env.Body)
		} else {
			log.Printf("收到 update_offer（未注册处理器），已消化 id=%s", env.ID)
		}
		return l.advance(env.ID)
	case "relay_offer":
		// 推流器 sidecar 配置下发：不进 pending 命令队列，立即推进游标。
		if l.opts.OnRelayOffer != nil {
			l.opts.OnRelayOffer(env.Body)
		} else {
			log.Printf("收到 relay_offer（未注册处理器），已消化 id=%s", env.ID)
		}
		return l.advance(env.ID)
	case "uninstall":
		// 裸 uninstall 信封（runtime.py:1205）：无 command_id，不能进命令队列
		// （否则 ParseCommand 报 BAD_REQUEST 而永远执行不到卸载处理器）。
		if l.opts.OnUninstall != nil {
			l.opts.OnUninstall()
		} else {
			log.Printf("收到 uninstall（未注册处理器），已消化 id=%s", env.ID)
		}
		return l.advance(env.ID)
	}
	if !envelope.IsKnownType(env.Type) {
		log.Printf("收到未知下行信封类型 %q（id=%s），已忽略", env.Type, env.ID)
		return l.advance(env.ID)
	}
	// 命令类下行：pending 入列 + 游标推进 = 同一次提交（COMPATIBILITY §7）。
	// 提交失败即未接收：游标保持旧值，服务端会按 id 幂等重投。
	// 0.3.50：已接收过的命令信封重传（同 id）只推进游标，绝不重复入 pending——
	// 否则 60s 的 exec 执行期间第 20s 的重传会让命令被执行第二次。
	l.mu.Lock()
	if l.recentCmdIDs == nil {
		l.recentCmdIDs = make(map[string]time.Time)
	}
	now := time.Now()
	for id, seenAt := range l.recentCmdIDs {
		if now.Sub(seenAt) > 15*time.Minute || len(l.recentCmdIDs) > 512 {
			delete(l.recentCmdIDs, id)
		}
	}
	if _, seen := l.recentCmdIDs[env.ID]; seen {
		l.mu.Unlock()
		log.Printf("忽略重复下行命令信封 id=%s（游标推进防重传）", env.ID)
		return l.advance(env.ID)
	}
	l.recentCmdIDs[env.ID] = now
	l.mu.Unlock()
	payload, _ := json.Marshal(env.Body)
	pc := state.PendingCommand{
		EnvelopeID:  env.ID,
		CommandID:   commandID(env),
		Type:        env.Type,
		Payload:     payload,
		DeadlineMS:  parseEnvDeadlineMS(env.Body),
		CreatedAtMS: time.Now().UnixMilli(),
	}
	if err := l.store.ReceiveCommand(pc, env.ID); err != nil {
		l.mu.Lock()
		delete(l.recentCmdIDs, env.ID)
		l.mu.Unlock()
		log.Printf("下行 %s 持久化失败，游标停在 %s（等待重投）: %v", env.ID, previous, err)
		return err
	}
	// 命令与非命令一样落盘后同步内存游标：心跳/pong/hello 回带的
	// last_ack_id 读的是内存游标，落后会让服务端无法确认该命令下行。
	l.mu.Lock()
	l.downCursor = env.ID
	l.lastCursorPersist = time.Now()
	l.mu.Unlock()
	return nil
}

// advance 成功消化一条下行后推进游标（先落盘成功、再更新内存，避免
// 落盘失败时心跳仍把未持久化的游标报给服务端导致下行被误确认）。
func (l *Link) advance(msgID string) error {
	if err := l.store.ConsumeDownlink(msgID); err != nil {
		return err
	}
	l.mu.Lock()
	l.downCursor = msgID
	l.lastCursorPersist = time.Now()
	l.mu.Unlock()
	return nil
}

// advanceTransient 瞬态输入类下行：内存游标立即前移，落盘每 2 秒最多一次。
func (l *Link) advanceTransient(msgID string) error {
	l.mu.Lock()
	now := time.Now()
	shouldPersist := now.Sub(l.lastCursorPersist) >= 2*time.Second
	l.mu.Unlock()
	if shouldPersist {
		if err := l.store.ConsumeDownlink(msgID); err != nil {
			return err
		}
	}
	l.mu.Lock()
	l.downCursor = msgID
	if shouldPersist {
		l.lastCursorPersist = now
	}
	l.mu.Unlock()
	return nil
}

func parseEnvDeadlineMS(body map[string]any) int64 {
	return intFromAny(body["deadline_ms"])
}

// commandID 提取命令 id；缺 id 时用信封 id 兜底（幂等锚点不能为空）。
func commandID(env *envelope.Envelope) string {
	if id, ok := env.Body["command_id"].(string); ok && id != "" {
		return id
	}
	if id, ok := env.Body["id"].(string); ok && id != "" {
		return id
	}
	return env.ID
}

func intFromAny(v any) int64 {
	switch n := v.(type) {
	case float64:
		return int64(n)
	case int64:
		return n
	case int:
		return int64(n)
	}
	return 0
}

// replyPong 最快下行确认机会（link.py:1518-1531）。
func (l *Link) replyPong() {
	l.mu.Lock()
	lastAck := l.downCursor
	l.mu.Unlock()
	l.sendSafe("pong", map[string]any{
		"device_time_ms": l.clock.DeviceNowMS(),
		"last_ack_id":    lastAck,
	})
}

// applyWelcome 链路建立回执：心跳间隔 + 服务端版本 + 生效配置（link.py:1533-1545）。
func (l *Link) applyWelcome(body any) {
	m, ok := body.(map[string]any)
	if !ok {
		return
	}
	if interval := intFromAny(m["heartbeat_interval_s"]); interval > 0 {
		l.mu.Lock()
		l.heartbeatS = clampHeartbeat(interval)
		l.mu.Unlock()
	}
	if sv, ok := m["server_version"].(string); ok && sv != "" {
		l.mu.Lock()
		l.serverVersion = sv
		l.mu.Unlock()
	}
	if cfg, ok := m["config"].(map[string]any); ok {
		l.deliverConfig(cfg)
	}
	if offer, ok := m["update_offer"].(map[string]any); ok && l.opts.OnUpdateOffer != nil {
		l.opts.OnUpdateOffer(offer)
	}
	l.mu.Lock()
	hb := l.heartbeatS
	sv := l.serverVersion
	l.mu.Unlock()
	log.Printf("链路已建立 welcome: server=%s heartbeat=%ds carrier=%s", orZero(sv), hb, l.Carrier())
}

// applyConfig 服务端推送配置：心跳间隔 + 生效设置（exec_enabled 等门控实时刷新）。
func (l *Link) applyConfig(body any) {
	m, ok := body.(map[string]any)
	if !ok {
		return
	}
	cfg, _ := m["config"].(map[string]any)
	if cfg == nil {
		cfg = m
	}
	interval := intFromAny(m["heartbeat_interval_s"])
	if interval == 0 {
		interval = intFromAny(cfg["heartbeat_interval_s"])
	}
	if interval > 0 {
		clamped := clampHeartbeat(interval)
		l.mu.Lock()
		changed := clamped != l.heartbeatS
		l.heartbeatS = clamped
		l.mu.Unlock()
		if changed {
			log.Printf("心跳间隔更新为 %ds", clamped)
		}
	}
	l.deliverConfig(cfg)
}

// deliverConfig 把服务端推送的生效设置交给 App（过滤/落盘/原子开关由 App 负责）。
func (l *Link) deliverConfig(cfg map[string]any) {
	if len(cfg) == 0 || l.opts.OnServerConfig == nil {
		return
	}
	l.opts.OnServerConfig(cfg)
}

func clampHeartbeat(v int64) int64 {
	if v < 5 {
		return 5
	}
	if v > 300 {
		return 300
	}
	return v
}

// HeartbeatLoop 心跳就是一条普通上行信封，不是独立端点循环（link.py:1415-1447）。
// WS 载体没有 HTTP 响应可回带下行游标：每条上行都要报一次 last_ack_id，
// 否则服务端 outbox 里的非命令信封永远无人确认、越积越多。
func (l *Link) HeartbeatLoop(ctx context.Context) {
	for {
		hb := l.HeartbeatIntervalS()
		if hb <= 0 {
			hb = 20
		}
		timer := time.NewTimer(time.Duration(hb) * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-l.hbWake:
			timer.Stop()
		case <-timer.C:
		}
		if ctx.Err() != nil || l.isClosing() {
			return
		}
		l.sendHeartbeatNow()
	}
}

func (l *Link) sendHeartbeatNow() {
	l.mu.Lock()
	lastAck := l.downCursor
	l.mu.Unlock()
	body := map[string]any{
		"agent_version":  l.opts.AgentVersion,
		"boot_id":        l.opts.BootID,
		"last_ack_id":    lastAck,
		"device_time_ms": l.clock.DeviceNowMS(),
	}
	if l.opts.AgentImpl != "" {
		body["agent_impl"] = l.opts.AgentImpl
	}
	if l.opts.HostUID != "" {
		body["host_uid"] = l.opts.HostUID
	}
	if l.opts.HeartbeatPayload != nil {
		for key, value := range l.opts.HeartbeatPayload() {
			body[key] = value
		}
	}
	l.sendSafe("heartbeat", body)
}
