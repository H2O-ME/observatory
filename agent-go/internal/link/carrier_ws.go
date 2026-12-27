// WebSocket 载体（link.py:990-1151 的移植）：连接 → hello → 收发。
// 信封走文本帧（JSON）；二进制帧只用于实时控制画面，下行的未知二进制记日志忽略。
package link

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/gorilla/websocket"

	"github.com/H2O-ME/observatory/agent-go/internal/envelope"
)

// WS 关闭码（W1 服务端语义，link.py:97-102）。
const (
	WSCloseUnauthorized = 4401
	WSCloseGone         = 4410
	WSCloseGoneLegacy   = 4002
	WSCloseRateLimited  = 4429

	// WSWriteTimeoutS 单条文本/控制帧写截止：半开连接（NAT 失效/对端不读）
	// 不能把 WS 主循环无限阻塞在 WriteMessage 上。
	WSWriteTimeoutS = 10 * time.Second
	// wsReadTimeoutMin 读截止下限：服务端每个心跳回 pong/定期 ping，超过
	// max(90s, 3×心跳) 没有任何下行即可判定连接已死并重连（走 HTTP 兜底）。
	wsReadTimeoutMin = 90 * time.Second
)

// wsReadTimeout 根据当前心跳间隔计算 WS 读截止（对齐服务端 idle 窗口口径）。
func wsReadTimeout(heartbeat time.Duration) time.Duration {
	if heartbeat < 10*time.Second {
		heartbeat = 10 * time.Second
	}
	timeout := heartbeat * 3
	if timeout < wsReadTimeoutMin {
		timeout = wsReadTimeoutMin
	}
	return timeout
}

// mapWSHandshake 握手失败映射：401/403/410 是鉴权/终态，不做域名轮换。
func mapWSHandshake(status int, err error) *Error {
	switch status {
	case 401, 403:
		return AuthError("WS 握手鉴权失败 HTTP %d", status)
	case 410:
		return GoneError("WS 握手被拒：设备已卸载（410）")
	case 0:
		return Unavailable("WS 连接失败: %v", err)
	default:
		return Unavailable("WS 握手失败 HTTP %d", status)
	}
}

// mapWSClose 收到/发送失败时的关闭码映射（link.py:255-288）。
func mapWSClose(err error) *Error {
	var ce *websocket.CloseError
	if errors.As(err, &ce) {
		switch ce.Code {
		case WSCloseUnauthorized:
			return AuthError("WS 被服务端以 4401 关闭：令牌失效")
		case WSCloseGone, WSCloseGoneLegacy:
			return GoneError("WS 被服务端以 %d 关闭：设备已卸载", ce.Code)
		case WSCloseRateLimited:
			return RateLimited(5, "WS 被服务端以 4429 关闭：触发限流")
		}
		return Unavailable("WS 断开 code=%d", ce.Code)
	}
	if websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
		return Unavailable("WS 对端正常关闭")
	}
	return Unavailable("WS 错误: %v", err)
}

// wsURL base url → ws(s):// + WSPath（link.py:1133-1138）。
func wsURL(base string) string {
	switch {
	case strings.HasPrefix(base, "https://"):
		return "wss://" + strings.TrimPrefix(base, "https://") + WSPath
	case strings.HasPrefix(base, "http://"):
		return "ws://" + strings.TrimPrefix(base, "http://") + WSPath
	default:
		return base + WSPath
	}
}

// openWS 并发连接所有候选线路，首个成功者胜出（0.3.43）。
// 旧实现串行等每条线路 12s：一条 DNS 立即失败后，另一条校网不可达还要再等
// 12s，加上快速重试/降级 HTTP 恢复可拖到 47s。并发后总耗时降到最快成功/最慢
// 单线路超时；鉴权/终态错误不轮换。
func (l *Link) openWS(ctx context.Context) (*websocket.Conn, error) {
	bases := l.client.BaseURLs()
	if len(bases) == 0 {
		return nil, Unavailable("没有配置服务器线路，无法连接 WS")
	}
	l.mu.Lock()
	hb := l.heartbeatS
	token := l.client.Token()
	l.mu.Unlock()
	if hb < 10 {
		hb = 10
	}
	dialCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	type dialResult struct {
		ws   *websocket.Conn
		err  error
		base string
	}
	results := make(chan dialResult, len(bases))
	for _, base := range bases {
		base := base
		url := wsURL(base)
		go func() {
			dialer := websocket.Dialer{
				HandshakeTimeout:  WSOpenTimeS,
				ReadBufferSize:    4096,
				EnableCompression: false,
				TLSClientConfig:   tlsConfigFromEnv(),
			}
			log.Printf("连接 WebSocket 载体（并发）: %s", url)
			hdr := http.Header{DeviceTokenHeader: []string{token}}
			ws, resp, err := dialer.DialContext(dialCtx, url, hdr)
			if err != nil {
				if resp != nil {
					mapped := mapWSHandshake(resp.StatusCode, err)
					if mapped.Kind != KindUnavailable {
						results <- dialResult{err: mapped, base: base}
						return
					}
				}
				results <- dialResult{err: err, base: base}
				return
			}
			results <- dialResult{ws: ws, base: base}
		}()
	}
	// drainLosers 取消剩余拨号并后台排空尚未消费的结果：
	// 对任何已完成/迟到的落选 ws 立即 Close——否则第二条连接若在胜者之后
	// 才在服务端完成握手，会把正主顶成 "replaced by newer connection"（code=4000），
	// 造成自踢/重连环（真机 0.3.52 mr 实测 6 秒内 6 次 registry.replaced）。
	drainLosers := func(consumed int) {
		remaining := len(bases) - consumed
		if remaining <= 0 {
			return
		}
		go func() {
			for range remaining {
				r := <-results
				if r.ws != nil {
					_ = r.ws.Close()
				}
			}
		}()
	}
	var lastErr error
	var fatal error
	consumed := 0
	for range bases {
		result := <-results
		consumed++
		if result.ws != nil {
			cancel()
			drainLosers(consumed)
			l.client.preferBase(result.base)
			return result.ws, nil
		}
		if mapped, ok := result.err.(*Error); ok && mapped.Kind != KindUnavailable {
			fatal = mapped
			cancel()
			drainLosers(consumed)
			break
		}
		lastErr = result.err
	}
	cancel()
	if fatal != nil {
		return nil, fatal
	}
	return nil, Unavailable("WS 全部线路不可达: %v", lastErr)
}

// runWS 跑一轮 WS 会话：连接 → hello → 收发，直到断开或出错（link.py:990-1016）。
// 正常返回表示"连上过但被对端关闭"；错误表示连不上/鉴权失败/被卸载。
func (l *Link) runWS(ctx context.Context) error {
	ws, err := l.openWS(ctx)
	if err != nil {
		return err
	}
	// 与 HTTP 载体同一个上限，防止异常服务端/中间人发超大帧打爆内存。
	ws.SetReadLimit(WSMaxMessageB)
	l.mu.Lock()
	l.policy.ResetAfterConnect()
	l.mu.Unlock()
	l.setCarrier("ws", "websocket 已连接")
	// 首条上行 hello（经 outbox，与回执/事件走完全相同的路径）。
	if err := l.sendHello(); err != nil {
		_ = ws.Close()
		l.setCarrier("", "hello 入队失败")
		return Unavailable("hello 入队失败: %v", err)
	}
	// 每连接的"已发送"集合：mark_sent 只避免同一连接内重复写；断线重连后
	// 全部回到未发送（服务端按信封 id 去重 = 至少一次）。
	// gorilla/websocket 只允许单写者：初始 flush（含 hello）与写泵里的 flush
	// 必须串行——历史上 hello 放 goroutine 里并发 flush，直接触发
	// "concurrent write to websocket connection" panic。
	sent := make(map[string]bool)
	if err := l.flushWS(ws, sent); err != nil {
		_ = ws.Close()
		l.setCarrier("", "websocket 断开")
		return err
	}

	// 读泵：下行 → onDownlink；错误 → 通知主循环。
	readErrCh := make(chan error, 1)
	go func() {
		for {
			// 每次读前重设读截止：服务端心跳回 pong/定期 ping 会持续续期；
			// 半开连接（无任何下行）到点超时，交给主循环降级 HTTP/重连。
			_ = ws.SetReadDeadline(time.Now().Add(wsReadTimeout(time.Duration(l.HeartbeatIntervalS()) * time.Second)))
			_, raw, err := ws.ReadMessage()
			if err != nil {
				readErrCh <- mapWSClose(err)
				return
			}
			if l.isClosing() {
				readErrCh <- Closed()
				return
			}
			l.handleWSMessage(raw)
		}
	}()

	// 写泵：唤醒或定期 flush outbox 未发送条目（心跳/回执经 Send 入 outbox）。
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var firstErr error
wsLoop:
	for !l.isClosing() && ctx.Err() == nil {
		select {
		case <-ctx.Done():
			firstErr = Unavailable("请求被取消: %v", ctx.Err())
			break wsLoop
		case err := <-readErrCh:
			if firstErr == nil {
				firstErr = err
			}
			break wsLoop
		case <-l.wake:
			if err := l.flushWS(ws, sent); err != nil && firstErr == nil {
				firstErr = err
				break wsLoop
			}
		case <-l.ctrlWake:
			if err := l.flushControlWS(ws); err != nil && firstErr == nil {
				firstErr = err
				break wsLoop
			}
		case <-ticker.C:
			if err := l.flushWS(ws, sent); err != nil && firstErr == nil {
				firstErr = err
				break wsLoop
			}
		}
	}
	_ = ws.Close()
	l.dropAllControlFrames()
	l.setCarrier("", "websocket 断开")
	return firstErr
}

// handleWSMessage 单条 WS 下行分发。
func (l *Link) handleWSMessage(raw []byte) {
	env, err := envelope.Decode(raw)
	if err != nil {
		log.Printf("收到无法解析的下行信封（忽略）: %v", err)
		return
	}
	l.mu.Lock()
	ackBefore := l.downCursor
	l.mu.Unlock()
	if err := l.onDownlink(env); err != nil {
		log.Printf("下行 %s 处理失败（游标未推进，服务端重投）: %v", env.ID, err)
		return
	}
	// 对齐 Python link.py:1286-1304：非 ping/pong 的业务下行推进游标后立即回 pong
	// 上报 last_ack_id，避免 update_offer 等在下一心跳前因重连重投重复执行；
	// 绝不回服务端的 ping/pong，防止自激循环。
	l.mu.Lock()
	advanced := l.downCursor != ackBefore
	l.mu.Unlock()
	if env.Type != "ping" && env.Type != "pong" && advanced {
		l.replyPong()
	}
}

// flushWS 把 outbox 里未发送的信封写进 WS（link.py:1061-1080）。
// 不在写成功后删除：只有服务端 ack_id 能推进 outbox（规格 §5.6 至少一次）。
// 单轮最多 BatchMaxItems 条（Python unsent_envelopes(limit=BATCH_MAX_ITEMS) 同额），
// 超限/无法序列化条目就地丢弃（与 HTTP 载体同规则），余量由 ticker 下轮继续。
func (l *Link) flushWS(ws *websocket.Conn, sent map[string]bool) error {
	snap := l.store.Snapshot()
	written := 0
	var oversize []string
	for _, env := range snap.Outbox {
		if written >= BatchMaxItems {
			break
		}
		if sent[env.ID] {
			continue
		}
		blob, err := env.MarshalJSON()
		if err != nil {
			oversize = append(oversize, env.ID)
			log.Printf("上行条目 %s 序列化失败已丢弃: %v", env.ID, err)
			continue
		}
		if len(blob) > envelope.MaxEnvelopeBytes {
			oversize = append(oversize, env.ID)
			log.Printf("上行条目 %s 超 %dB 上限（%dB），已丢弃（type=%s）",
				env.ID, envelope.MaxEnvelopeBytes, len(blob), env.Type)
			continue
		}
		// 半开连接/对端不读时 WriteMessage 可能无限阻塞：必须设写截止，
		// 超时后返回错误让载具循环关闭连接并降级 HTTP/重连。
		_ = ws.SetWriteDeadline(time.Now().Add(WSWriteTimeoutS))
		werr := ws.WriteMessage(websocket.TextMessage, blob)
		_ = ws.SetWriteDeadline(time.Time{})
		if werr != nil {
			if len(oversize) > 0 {
				_ = l.store.Discard(oversize...)
			}
			return mapWSClose(werr)
		}
		sent[env.ID] = true
		written++
	}
	if len(oversize) > 0 {
		if err := l.store.Discard(oversize...); err != nil {
			log.Printf("丢弃超限条目失败: %v", err)
		}
	}
	return nil
}

// sendHello 首条上行 hello（规格 §5.6 字段集合，link.py:1082-1096）。
func (l *Link) sendHello() error {
	l.mu.Lock()
	lastAck := l.downCursor
	l.mu.Unlock()
	now := l.clock.DeviceNowMS()
	body := map[string]any{
		"agent_version":  l.opts.AgentVersion,
		"protocol":       3,
		"boot_id":        l.opts.BootID,
		"device_uid":     l.opts.DeviceUID,
		"last_ack_id":    lastAck,
		"device_time_ms": now,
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
	return l.Send("hello", body)
}
