// 服务侧实时控制会话管理：把服务端 control 信封（start/input/stop）翻译成
// 用户会话 helper 进程的启停与 stdin 输入，把 helper 的 JPEG 帧经 WS 二进制
// 控制帧发给服务端。严格 session 匹配 + 本地租约兜底（A3）。
package control

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/H2O-ME/observatory/agent-go/internal/capture"
)

// Sender 控制面上行能力（由 App 注入，底层是 Link）。
type Sender interface {
	SendControlFrame(session string, payload []byte, tsMS int64) bool
	DropControlFrames(session string)
	SendEvent(event string, data map[string]any)
}

// Launch 启动用户会话 helper（默认 capture.StartUserProcess；单测可替换）。
type Launch func(exePath string, args []string, local bool) (*capture.UserProcess, error)

// Options 构建管理器的依赖。
type Options struct {
	ExePath string
	Local   bool
	Sender  Sender
	// MaxWidth 控制帧最长边（服务端 control_max_width，每次启动时读取）。
	MaxWidth func() int
	// Enabled 实时控制总开关（服务端 control_enabled）；nil 视为开启。
	Enabled func() bool
	// Carrier 当前链路载体（"ws" 才能承载控制信封/二进制帧）；nil 不检查。
	Carrier func() string
	// OnSessionChange 会话建立/结束时回调（事件循环 goroutine 上调用，不得
	// 阻塞）：App 据此在视频控制流期间暂停周期采集。
	OnSessionChange func(active, video bool)
	// Scope 返回 capture_scope（"session"/"console"）；nil 或空串默认 session。
	Scope func() string
	// Backend 返回 capture_backend（auto/dxgi/gdi）；nil 默认 auto。
	Backend func() string
	// LockscreenEnabled 返回 lockscreen_capture_enabled；nil 默认开启。
	LockscreenEnabled func() bool
	// OnCaptureMeta 控制 helper 上报真实采集元数据（桌面切换/锁屏状态/后端）时回调。
	// 在 drainStderr goroutine 调用，必须非阻塞。
	OnCaptureMeta func(meta capture.CaptureMeta)
	// Launch 旧版启动器（单测注入兼容）。LaunchScope 非空时优先调用 LaunchScope。
	Launch Launch
	// LaunchScope 带 capture_scope 的启动器；未显式设置时默认走
	// capture.StartUserProcessScope（若调用方注入了 Launch 则尊重 Launch）。
	LaunchScope func(exePath string, args []string, local bool, scope string) (*capture.UserProcess, error)
}

const (
	// maxInputBacklog 输入事件积压上限。输入是易失信号（下一条鼠标移动即覆盖
	// 前一条），积压到这个量说明 helper 已经跟不上，丢新事件比无限堆积安全。
	maxInputBacklog = 4096
	// 停止 helper 的等待预算：先等 stdin 关闭，再等它自己退出，最后才强杀。
	// 强杀放在最后是因为被杀的 helper 来不及抬起按住的键/鼠标。
	stdinCloseWait = 2 * time.Second
	helperExitWait = 2 * time.Second
	killExitWait   = time.Second
	// maxFrameBytes 单帧上限（helper 输出损坏时防止按伪造长度巨量分配）。
	maxFrameBytes = 8 * 1024 * 1024
)

// 0.3.44 ABR（自适应画质）：Link 上报控制帧实际发送耗时/丢帧，管理器据此
// 升降 helper 的 JPEG 质量——快降慢升、只动质量不动分辨率。上限是 start
// 下发的 quality（控制台 per-device 设置）；链路吃紧时画面从"卡"退成"糊"。
const (
	// 0.3.48：下限 30、2.2× 帧间隔才降档（画质优先，只在真拥塞时退档）。
	controlABRFloorQ     = 30
	controlABRDown       = 6
	controlABRUp         = 6
	controlABRDownFactor = 2.2
	// 升档：发送均值低于帧间隔 0.6 倍且连续 controlABRUpStreak 帧健康。
	controlABRUpFactor = 0.6
	controlABRUpStreak = 4
	controlABRMinEvery = time.Second
)

// abrState 一个会话的 ABR 调档状态；只被 readFrames goroutine 读写。
type abrState struct {
	ceiling int
	quality int
	streak  int
	lastAdj time.Time
}

// controlHealthSource Sender 可选实现的 ABR 信号（Link 已实现）。
type controlHealthSource interface {
	ControlHealth() (avgSendMS float64, newDrops int, ok bool)
}

// intent 控制意图。单槽信箱而非 FIFO 队列：同一时刻本机只有一个控制会话，
// 中间态没有意义——循环忙时连续到达的 start(A)/stop(A)/start(B) 只需收敛到
// 最后一个意图。start/stop 因此永远不会像输入事件那样被"队列满"挤掉
// （丢一条 stop 的后果是会话一直跑到租约到期）。
type intent struct {
	start  bool
	token  string
	reason string
	body   map[string]any
}

// internalEvent 外围 goroutine 报给事件循环的会话事实（helper 退出/租约到期）。
type internalEvent struct {
	kind  string // stop reason：helper_exited | lease_expired
	token string
	proc  *capture.UserProcess
}

// activeSession 一个运行中的控制会话。ctx 是会话级的：结束会话 = cancel，
// 该会话的全部外围 goroutine 同时退出。
type activeSession struct {
	ctx    context.Context
	cancel context.CancelFunc
	token  string
	proc   *capture.UserProcess
	// inputs 待写入 helper stdin 的输入事件（每条一行 JSON）。
	inputs chan []byte
	// keyframeCh 高优先级整帧通知（容量 1 合并请求，不进 inputs FIFO）。
	keyframeCh chan struct{}
	// leaseCh 本地租约续期控制行（容量小，由 inputWriter 优先于 inputs 写出）。
	leaseCh chan []byte
	// stdinClosed inputWriter 关闭 stdin 后关闭（stdin 的唯一关闭者）。
	stdinClosed chan struct{}
	deadlineMu  sync.RWMutex
	deadline    time.Time
	video       bool
	// fps/abr 0.3.44：ABR 用的帧率与调档状态；abr 为 nil 表示不启用
	// （start 缺 quality/fps 时）。只被 readFrames goroutine 读写。
	fps int
	abr *abrState

	errMu       sync.Mutex
	lastErrLine string
}

func (s *activeSession) setLastErr(line string) {
	s.errMu.Lock()
	s.lastErrLine = line
	s.errMu.Unlock()
}

func (s *activeSession) getLastErr() string {
	s.errMu.Lock()
	defer s.errMu.Unlock()
	return s.lastErrLine
}

// Manager 单设备控制会话管理器；一台设备任一时刻最多一个 helper/一个会话令牌。
type Manager struct {
	opts Options

	// slot + wake 意图信箱。Submit 在链路读循环 goroutine 上调用，只做非阻塞
	// 投递；只有事件循环 goroutine 取走意图。
	mu   sync.Mutex
	slot *intent
	wake chan struct{}

	inputs    chan map[string]any
	internals chan internalEvent

	// 以下字段只属于事件循环 goroutine。
	current  *activeSession
	loopDrop dropMeter
	// submitDrop 属于 Submit 的调用方 goroutine（链路读循环）。
	submitDrop dropMeter
}

// NewManager 构建管理器（需由 App.Run 调用 Run 启动事件循环）。
func NewManager(opts Options) *Manager {
	if opts.Launch == nil && opts.LaunchScope == nil {
		opts.LaunchScope = capture.StartUserProcessScope
	}
	return &Manager{
		opts:      opts,
		wake:      make(chan struct{}, 1),
		inputs:    make(chan map[string]any, maxInputBacklog),
		internals: make(chan internalEvent, 8),
	}
}

// Submit 投递一条下行 control body。永不阻塞，供链路读循环直接调用。
func (m *Manager) Submit(body map[string]any) {
	if m == nil || body == nil {
		return
	}
	action := toString(body["action"])
	if action == "" {
		if _, hasEv := body["ev"]; hasEv {
			action = "input"
		} else if toInt(body["fps"]) > 0 {
			action = "start"
		} else {
			action = "stop"
		}
	}
	token := toString(body["session"])
	switch action {
	case "start":
		m.setIntent(&intent{start: true, token: token, body: body})
	case "input", "keyframe":
		select {
		case m.inputs <- body:
		default:
			m.submitDrop.drop(time.Now(), "控制输入积压已满，丢弃输入事件（近 1 秒累计 %d 条）")
		}
	default:
		m.SubmitStop(token, "stop:"+action)
	}
}

// SubmitStop 请求结束 *token* 的会话（token 为空 = 当前会话，不论令牌）。
// 载体断开、应用关闭、管理员关闭实时控制等场景用空令牌。
func (m *Manager) SubmitStop(token, reason string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	// 槽里已经是**另一个**令牌的 start 时，这条 stop 属于过期会话（旧观看端
	// 的收尾），不能把新会话的启动冲掉。
	if cur := m.slot; token != "" && cur != nil && cur.start && cur.token != token {
		m.mu.Unlock()
		return
	}
	m.slot = &intent{token: token, reason: reason}
	m.mu.Unlock()
	m.signalWake()
}

func (m *Manager) setIntent(in *intent) {
	m.mu.Lock()
	m.slot = in
	m.mu.Unlock()
	m.signalWake()
}

func (m *Manager) takeIntent() *intent {
	m.mu.Lock()
	in := m.slot
	m.slot = nil
	m.mu.Unlock()
	return in
}

func (m *Manager) signalWake() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// Run 串行处理控制意图/输入/会话事实，直到 ctx 取消。
func (m *Manager) Run(ctx context.Context) {
	for {
		if ctx.Err() != nil {
			m.stopCurrent("shutdown", false)
			return
		}
		// 意图优先：start(B) 一定先于"start(B) 之后到达的 input(B)"被处理，
		// 所以 B 的首批输入不会因为会话还没起来而被当成过期输入丢掉。
		if in := m.takeIntent(); in != nil {
			if in.start {
				m.start(ctx, in.token, in.body)
			} else {
				m.stop(in.token, in.reason)
			}
			continue
		}
		select {
		case <-m.wake:
		case ev := <-m.internals:
			m.handleInternal(ev)
		case body := <-m.inputs:
			m.handleInput(body)
		case <-ctx.Done():
			m.stopCurrent("shutdown", false)
			return
		}
	}
}

// helperOptions start 信封 → helper 启动参数（全部带上下限钳制）。
type helperOptions struct {
	FPS        int
	Quality    int
	MaxWidth   int
	Video      bool
	LeaseMS    int64
	Delta      bool
	Backend    string
	Lockscreen bool
}

func parseStart(body map[string]any, maxWidth func() int) helperOptions {
	opts := helperOptions{
		FPS:        clampInt(toInt(body["fps"]), 8, 1, 15),
		Quality:    clampInt(toInt(body["quality"]), 40, 20, 95),
		Video:      true,
		LeaseMS:    int64(toFloat(body["lease_ms"])),
		Delta:      toBool(body["delta"]),
		Lockscreen: true,
	}
	if raw, ok := body["video"]; ok {
		opts.Video = toBool(raw)
	}
	if opts.LeaseMS <= 0 {
		ttl := toFloat(body["ttl_s"])
		if ttl <= 0 {
			ttl = 600
		}
		opts.LeaseMS = int64(ttl * 1000)
	}
	if opts.LeaseMS < 30_000 {
		opts.LeaseMS = 30_000
	} else if opts.LeaseMS > 3_600_000 {
		opts.LeaseMS = 3_600_000
	}
	opts.MaxWidth = 1024
	if maxWidth != nil {
		opts.MaxWidth = maxWidth()
	}
	opts.MaxWidth = clampInt(opts.MaxWidth, 1024, 320, 3840)
	return opts
}

func (o helperOptions) args() []string {
	backend := o.Backend
	if backend == "" {
		backend = "auto"
	}
	return []string{
		"--control-helper",
		"--capture-backend", backend,
		"--capture-lockscreen=" + strconv.FormatBool(o.Lockscreen),
		"--control-fps", strconv.Itoa(o.FPS),
		"--control-quality", strconv.Itoa(o.Quality),
		"--control-max-width", strconv.Itoa(o.MaxWidth),
		"--control-video=" + strconv.FormatBool(o.Video),
		"--control-delta=" + strconv.FormatBool(o.Delta),
		"--control-lease-ms", strconv.FormatInt(o.LeaseMS, 10),
	}
}

func (m *Manager) start(ctx context.Context, token string, body map[string]any) {
	if token == "" {
		log.Printf("控制启动缺少 session 令牌，忽略")
		return
	}
	// 0.3.47：同 token 重复 start 幂等（可靠 outbox 重传时只续租约，绝不杀掉
	// helper 重启差分链——否则每次重传都会让画面卡顿并重发整帧）。
	if cur := m.current; cur != nil && cur.token == token {
		// 与首次 start 同一套 lease_ms/ttl_s 解析及 30s~1h 钳制。
		opts := parseStart(body, m.opts.MaxWidth)
		newDeadline := cur.extendDeadline(time.Now().Add(time.Duration(opts.LeaseMS) * time.Millisecond))
		remMS := time.Until(newDeadline).Milliseconds()
		if remMS < 1 {
			remMS = opts.LeaseMS
		}
		if line, err := json.Marshal(map[string]any{"control": "lease", "lease_ms": remMS}); err == nil {
			// 通知 helper 重置它自己的租约计时器；只续租，不动差分序列。
			select {
			case cur.leaseCh <- line:
			default:
			}
		}
		log.Printf("收到当前会话重复 start，仅续租约不重启 session=%s", shortToken(token))
		return
	}
	// 同机单会话：先彻底结束旧会话（等它释放按键退出）。放在校验之前——被拒
	// 的 start 同样意味着"不再有合法观看端"，旧会话不该留下来。
	m.stopCurrent("restart", false)
	if m.opts.Enabled != nil && !m.opts.Enabled() {
		log.Printf("实时控制已被禁用，拒绝启动控制会话")
		m.fail(token, "实时控制已被禁用")
		return
	}
	if m.opts.Carrier != nil && m.opts.Carrier() != "ws" {
		// start 经可靠 outbox 下发，可能在 WS 断开后才由轮询载具送到；没有 WS
		// 就传不回画面，起了 helper 也只是白抓屏。
		log.Printf("当前链路不是 WebSocket，拒绝启动控制会话")
		m.fail(token, "实时链路不是 WebSocket，无法传输控制画面")
		return
	}

	opts := parseStart(body, m.opts.MaxWidth)
	opts.Lockscreen = true
	if m.opts.LockscreenEnabled != nil {
		opts.Lockscreen = m.opts.LockscreenEnabled()
	}
	if m.opts.Backend != nil {
		opts.Backend = m.opts.Backend()
	}
	proc, err := m.launchHelper(opts.args())
	if err != nil {
		log.Printf("启动控制 helper 失败: %v", err)
		m.fail(token, err.Error())
		return
	}
	sessCtx, cancel := context.WithCancel(ctx)
	sess := &activeSession{
		ctx:         sessCtx,
		cancel:      cancel,
		token:       token,
		proc:        proc,
		inputs:      make(chan []byte, maxInputBacklog),
		keyframeCh:  make(chan struct{}, 1),
		leaseCh:     make(chan []byte, 4),
		stdinClosed: make(chan struct{}),
		deadline:    time.Now().Add(time.Duration(opts.LeaseMS) * time.Millisecond),
		video:       opts.Video,
		fps:         opts.FPS,
	}
	if opts.Quality >= 20 && opts.Quality <= 95 && opts.FPS >= 1 {
		sess.abr = &abrState{ceiling: opts.Quality, quality: opts.Quality}
	}
	m.current = sess
	log.Printf("实时控制流开始 fps=%d quality=%d video=%v delta=%v session=%s 租约=%ds",
		opts.FPS, opts.Quality, opts.Video, opts.Delta, shortToken(token), opts.LeaseMS/1000)

	go m.watchProcess(sess)
	go m.drainStderr(sess)
	go m.inputWriter(sess)
	if opts.Video {
		go m.readFrames(sess)
	} else {
		go m.drainStdout(sess)
	}
	go m.leaseTimer(sess)
	m.notifySession(true, opts.Video)
}

func (m *Manager) captureScope() string {
	if m.opts.Scope != nil {
		if s := strings.TrimSpace(strings.ToLower(m.opts.Scope())); s != "" {
			return s
		}
	}
	return "session"
}

func (m *Manager) launchHelper(args []string) (*capture.UserProcess, error) {
	if m.opts.LaunchScope != nil {
		return m.opts.LaunchScope(m.opts.ExePath, args, m.opts.Local, m.captureScope())
	}
	if m.opts.Launch != nil {
		return m.opts.Launch(m.opts.ExePath, args, m.opts.Local)
	}
	return capture.StartUserProcessScope(m.opts.ExePath, args, m.opts.Local, m.captureScope())
}

func (s *activeSession) deadlineTime() time.Time {
	s.deadlineMu.RLock()
	defer s.deadlineMu.RUnlock()
	return s.deadline
}

func (s *activeSession) extendDeadline(t time.Time) time.Time {
	s.deadlineMu.Lock()
	defer s.deadlineMu.Unlock()
	if t.After(s.deadline) {
		s.deadline = t
	}
	return s.deadline
}

func (m *Manager) notifySession(active, video bool) {
	if m.opts.OnSessionChange != nil {
		m.opts.OnSessionChange(active, video)
	}
}

func (m *Manager) fail(token, reason string) {
	if m.opts.Sender != nil {
		m.opts.Sender.SendEvent("control_failed", map[string]any{
			"reason":  reason,
			"session": token,
		})
	}
}

// watchProcess helper 退出 → 通知事件循环结束会话（异常退出对服务端可观测）。
func (m *Manager) watchProcess(sess *activeSession) {
	<-sess.proc.Done()
	m.postInternal(sess, internalEvent{kind: "helper_exited", token: sess.token, proc: sess.proc})
}

// leaseTimer 本地租约到期：即使服务端的 stop 丢了，会话也会按时结束。
func (m *Manager) leaseTimer(sess *activeSession) {
	for {
		remaining := time.Until(sess.deadlineTime())
		if remaining <= 0 {
			m.postInternal(sess, internalEvent{kind: "lease_expired", token: sess.token, proc: sess.proc})
			return
		}
		timer := time.NewTimer(remaining)
		select {
		case <-timer.C:
			// 0.3.47：deadline 可能已被幂等重复 start 续租推后，循环重算。
			continue
		case <-sess.ctx.Done():
			timer.Stop()
			return
		}
	}
}

// postInternal 把会话事实交给事件循环；会话已结束（ctx 取消）则不必再报。
func (m *Manager) postInternal(sess *activeSession, ev internalEvent) {
	select {
	case m.internals <- ev:
	case <-sess.ctx.Done():
	}
}

func (m *Manager) handleInternal(ev internalEvent) {
	sess := m.current
	if sess == nil || sess.proc != ev.proc {
		return // 旧会话的迟到通知
	}
	// helper 因采集错误退出（stderr 有 capture frame failed / capture fatal 记录）：
	// 把具体原因经 control_failed 报给控制台，不再只丢一个笼统的 helper_exited；
	// 其余退出（被 Kill、用户注销、正常 EOF、无采集错误记录）保持原有 control_ended(helper_exited)。
	if ev.kind == "helper_exited" && sess.getLastErr() != "" {
		reason := captureFailureSummary(sess.getLastErr(), sess.proc.Err())
		m.fail(sess.token, reason)
		m.stopCurrent(ev.kind, false)
		return
	}
	m.stopCurrent(ev.kind, true)
}

// captureFailureSummary 把 stderr 的原始错误行压成观看端可读的短原因（≤50 字符）。
func captureFailureSummary(errLine string, procErr error) string {
	msg := strings.TrimSpace(errLine)
	if msg == "" && procErr != nil {
		msg = procErr.Error()
	}
	msg = strings.TrimPrefix(msg, "capture frame failed: ")
	msg = strings.TrimPrefix(msg, "capture fatal: ")
	if msg == "" {
		return "实时控制采屏进程异常退出"
	}
	runes := []rune(msg)
	if len(runes) > 50 {
		runes = runes[:50]
	}
	return string(runes)
}

func (m *Manager) handleInput(body map[string]any) {
	sess := m.current
	token := toString(body["session"])
	if sess == nil || sess.token != token {
		m.loopDrop.drop(time.Now(), "丢弃非当前控制会话的输入（近 1 秒累计 %d 条）")
		return
	}
	if !time.Now().Before(sess.deadlineTime()) {
		m.stopCurrent("lease_expired", true)
		return
	}
	if toString(body["action"]) == "keyframe" {
		// 0.3.43：转发给 helper 的 stdin，下一帧强制输出整帧。
		// 走高优先级单槽通知，不占用 inputs FIFO，输入洪峰也不会挤掉它。
		select {
		case sess.keyframeCh <- struct{}{}:
		default:
		}
		return
	}
	ev, ok := body["ev"].(map[string]any)
	if !ok || ev == nil {
		return
	}
	line, err := json.Marshal(ev)
	if err != nil {
		return
	}
	select {
	case sess.inputs <- line:
	default:
		m.loopDrop.drop(time.Now(), "控制输入队列已满，丢弃输入事件（近 1 秒累计 %d 条）")
	}
}

// inputWriter 是 stdin 的唯一写者，也是唯一关闭者：结束会话时事件循环只发
// 信号（cancel），绝不在本协程可能正阻塞于 Write 时去 Close 同一个句柄
// （句柄被并发关闭后写入会落到被系统复用的其他句柄上）。
func (m *Manager) inputWriter(sess *activeSession) {
	defer close(sess.stdinClosed)
	defer sess.proc.CloseStdin()
	keyframeLine := []byte(`{"control":"keyframe"}`)
	writeLine := func(line []byte) bool {
		if sess.ctx.Err() != nil {
			return false
		}
		buf := make([]byte, len(line)+1)
		copy(buf, line)
		buf[len(line)] = '\n'
		if err := writeFull(sess.proc.Stdin, buf); err != nil {
			log.Printf("控制输入写入 helper 失败: %v", err)
			return false
		}
		return true
	}
	for {
		// 先把高优先级通道排空再消费 inputs FIFO，避免塞满时被普通输入挡住。
		for {
			select {
			case <-sess.keyframeCh:
				if !writeLine(keyframeLine) {
					return
				}
				continue
			case line := <-sess.leaseCh:
				if !writeLine(line) {
					return
				}
				continue
			default:
			}
			break
		}
		select {
		case <-sess.ctx.Done():
			return
		case <-sess.keyframeCh:
			if !writeLine(keyframeLine) {
				return
			}
		case line := <-sess.leaseCh:
			if !writeLine(line) {
				return
			}
		case line := <-sess.inputs:
			if !writeLine(line) {
				return
			}
		}
	}
}

func (m *Manager) readFrames(sess *activeSession) {
	defer sess.proc.Stdout.Close()
	reader := bufio.NewReaderSize(sess.proc.Stdout, 256*1024)
	var lenBuf [4]byte
	for sess.ctx.Err() == nil {
		if _, err := io.ReadFull(reader, lenBuf[:]); err != nil {
			return
		}
		n := binary.BigEndian.Uint32(lenBuf[:])
		if n == 0 || n > maxFrameBytes {
			log.Printf("控制帧长度非法: %d", n)
			return
		}
		payload := make([]byte, n)
		if _, err := io.ReadFull(reader, payload); err != nil {
			return
		}
		if m.opts.Sender != nil {
			m.opts.Sender.SendControlFrame(sess.token, payload, time.Now().UnixMilli())
		}
		// 0.3.44：每帧顺带做一次 ABR 评估（变更在方法内部限频）。
		m.adaptQuality(sess)
	}
}

// adaptQuality 按链路实测健康度调 helper 的 JPEG 质量（快降慢升）。
// 只在 readFrames goroutine 上跑（abr 状态无并发写者）。
func (m *Manager) adaptQuality(sess *activeSession) {
	if sess == nil || sess.abr == nil || !sess.video || sess.fps < 1 {
		return
	}
	src, ok := m.opts.Sender.(controlHealthSource)
	if !ok {
		return
	}
	avgMS, newDrops, has := src.ControlHealth()
	if !has {
		return
	}
	now := time.Now()
	intervalMS := 1000.0 / float64(sess.fps)
	abr := sess.abr
	target := abr.quality
	switch {
	case newDrops > 0 || avgMS > intervalMS*controlABRDownFactor:
		abr.streak = 0
		target = abr.quality - controlABRDown
		if target < controlABRFloorQ {
			target = controlABRFloorQ
		}
	case avgMS < intervalMS*controlABRUpFactor:
		// 已达连胜阈值就保持（不膨胀），被最小调档间隔拦下时下次窗口一过即可升档。
		if abr.streak < controlABRUpStreak {
			abr.streak++
		}
		if abr.streak >= controlABRUpStreak && abr.quality < abr.ceiling {
			target = abr.quality + controlABRUp
			if target > abr.ceiling {
				target = abr.ceiling
			}
		}
	default:
		abr.streak = 0
	}
	if target == abr.quality || now.Sub(abr.lastAdj) < controlABRMinEvery {
		return
	}
	old := abr.quality
	abr.quality = target
	abr.streak = 0
	abr.lastAdj = now
	log.Printf("控制画质自适应 %d→%d（发送均值 %.0fms，帧间隔 %.0fms）session=%s",
		old, target, avgMS, intervalMS, shortToken(sess.token))
	line, err := json.Marshal(map[string]any{"control": "quality", "q": target})
	if err != nil {
		return
	}
	select {
	case sess.inputs <- line:
	default: // 队列满就丢：下一帧评估会重发同值
	}
}

// drainStdout 触控板模式 helper 不产出画面，但仍要持续读空 stdout，
// 直到进程退出（管道 EOF）。
func (m *Manager) drainStdout(sess *activeSession) {
	_, _ = io.Copy(io.Discard, sess.proc.Stdout)
	_ = sess.proc.Stdout.Close()
}

func (m *Manager) drainStderr(sess *activeSession) {
	defer sess.proc.Stderr.Close()
	scanner := bufio.NewScanner(sess.proc.Stderr)
	scanner.Buffer(make([]byte, 16*1024), 256*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, capture.CtrlMetaPrefix) {
			var meta capture.CaptureMeta
			if capture.ParseMetaLine(line, capture.CtrlMetaPrefix, &meta) {
				if m.opts.OnCaptureMeta != nil {
					m.opts.OnCaptureMeta(meta)
				}
			}
			continue
		}
		if strings.HasPrefix(line, "capture frame failed:") || strings.HasPrefix(line, "capture fatal:") {
			sess.setLastErr(line)
		}
		log.Printf("control[%s] %s", shortToken(sess.token), line)
	}
}

// stop 结束与 token 匹配的当前会话；别人的 stop 不能停掉我们的流。
func (m *Manager) stop(token, reason string) {
	sess := m.current
	if sess == nil {
		return
	}
	if token != "" && sess.token != token {
		log.Printf("忽略非当前控制会话的停止（收到 %s，当前 %s）", shortToken(token), shortToken(sess.token))
		return
	}
	m.stopCurrent(reason, false)
}

// stopCurrent 结束当前会话：停收帧 → 等 inputWriter 关 stdin（helper 读到 EOF
// 即统一释放按键并退出）→ 等 helper 退出 → 超时才强杀。
func (m *Manager) stopCurrent(reason string, notify bool) {
	sess := m.current
	if sess == nil {
		return
	}
	m.current = nil
	sess.cancel()
	if m.opts.Sender != nil {
		m.opts.Sender.DropControlFrames(sess.token)
	}
	if !waitOrTimeout(sess.stdinClosed, 100*time.Millisecond) {
		// inputWriter 可能阻塞在写满的 stdin 管道上（helper 停止读 stdin）：
		// CancelIoEx 取消阻塞写，让它退出并由它关闭 stdin。
		sess.proc.AbortStdin()
		waitOrTimeout(sess.stdinClosed, stdinCloseWait)
	}
	if !waitOrTimeout(sess.proc.Done(), helperExitWait) {
		// 强杀只是最后兜底：正常路径 stdin 关闭/EOF 会让 helper 的 defer
		// releaseAllWithRetry 抬起全部按键后自行退出。管理器是 SYSTEM/Session 0，
		// 不能跨进程向用户桌面 SendInput，因此这里绝不在 Kill 前注入输入。
		sess.proc.Kill()
		waitOrTimeout(sess.proc.Done(), killExitWait)
	}
	if notify && m.opts.Sender != nil && sess.token != "" {
		m.opts.Sender.SendEvent("control_ended", map[string]any{
			"reason":  reason,
			"session": sess.token,
		})
	}
	m.notifySession(false, false)
	log.Printf("实时控制结束 reason=%s session=%s", reason, shortToken(sess.token))
}

// —— 小工具 ————————————————————————————————————————————————

// dropMeter 高频丢弃的限频日志：每个 1 秒窗口只落一条，内容是窗口内累计条数
// （鼠标移动可达 30Hz，逐条记日志会刷爆日志文件）。只属于单个 goroutine。
type dropMeter struct {
	count int
	next  time.Time
}

// drop 记一次丢弃；format 必须恰好带一个 %d 占位（窗口内累计条数）。
func (d *dropMeter) drop(now time.Time, format string) {
	d.count++
	if now.Before(d.next) {
		return
	}
	log.Printf(format, d.count)
	d.count = 0
	d.next = now.Add(time.Second)
}

func waitOrTimeout(ch <-chan struct{}, d time.Duration) bool {
	select {
	case <-ch:
		return true
	case <-time.After(d):
		return false
	}
}

// clampInt v 为 0（未下发）时取 def，否则钳到 [lo, hi]。
func clampInt(v, def, lo, hi int) int {
	if v == 0 {
		return def
	}
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func shortToken(token string) string {
	if len(token) > 8 {
		return token[:8] + "…"
	}
	return token
}
