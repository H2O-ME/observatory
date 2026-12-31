// HTTP 长轮询载体（link.py:1154-1305 的移植）。
// 两条时间线并存：上行唤醒放弃在途请求立刻重发（幂等）；transport_reprobe_s
// 到点放弃在途长轮询去探测 WS——服务端 hold 最长 20s，不能让它把"切回 WS"
// 拖到几十秒之后。
package link

import (
	"context"
	"log"
	"net/http"
	"time"

	"github.com/H2O-ME/observatory/agent-go/internal/envelope"
)

// BatchMaxItems 单批上行条目上限（协议 §5.4）。
const BatchMaxItems = 64

// runHTTPPhase 跑 HTTP 长轮询阶段；返回 true 表示探测到 WS 可用、应切回。
func (l *Link) runHTTPPhase(ctx context.Context) bool {
	l.setCarrier("http", "http 长轮询")
	l.mu.Lock()
	l.policy.ResetProbe()
	probeBase := l.opts.ProbeBaseS
	probeMax := l.opts.ProbeMaxS
	pollInterval := time.Duration(l.opts.PollIntervalS) * time.Second
	if pollInterval <= 0 {
		pollInterval = 5 * time.Second
	}
	l.mu.Unlock()
	if probeBase <= 0 {
		probeBase = ProbeBaseS
	}
	if probeMax <= 0 {
		probeMax = ProbeMaxS
	}
	interval := pollInterval
	if interval < MinHTTPRoundS {
		interval = MinHTTPRoundS
	}
	nextProbeAt := time.Time{}
	for !l.isClosing() && ctx.Err() == nil {
		started := time.Now()
		l.wake.drain()
		if nextProbeAt.IsZero() {
			l.mu.Lock()
			probeWait := l.policy.NextProbeDelay()
			l.mu.Unlock()
			if probeWait > probeMax {
				probeWait = probeMax
			}
			nextProbeAt = started.Add(probeWait)
			log.Printf("HTTP 载体稳定，%.0fs 后探测 WS", probeWait.Seconds())
		}
		probeDue := time.Until(nextProbeAt)
		if probeDue < 0 {
			probeDue = 0
		}
		// 一轮往返；唤醒或探测到点都放弃在途请求（幂等，下一轮重投）。
		roundErr := l.httpRoundBlocking(ctx, probeDue)
		switch KindOf(roundErr) {
		case KindRateLimited:
			l.setLastError(roundErr)
			delay := roundErr.(*Error).RetryAfterS
			log.Printf("HTTP 载体被限流，%.0fs 后重试", delay)
			sleepCtx(ctx, time.Duration(delay*float64(time.Second)))
			continue
		case KindBadRequest:
			l.setLastError(roundErr)
			be := roundErr.(*Error)
			// 批次被服务端判为非法：丢弃该批上行，否则无限重试同一批毒消息。
			if err := l.store.Discard(be.MsgIDs...); err != nil {
				log.Printf("丢弃毒批失败: %v", err)
			}
			log.Printf("HTTP 批次被拒绝（已丢弃该批上行）: %v", be)
			sleepCtx(ctx, time.Second)
			continue
		case KindAuth, KindGone:
			l.setLastError(roundErr)
			if KindOf(roundErr) == KindAuth {
				log.Printf("HTTP 鉴权失败：%v", roundErr)
				if !l.reauthOrWait(ctx) {
					return false
				}
				return false // 回到载体循环顶部重新走 WS
			}
			// HTTP 410：终态。必须在这里终止，否则会回到载体循环反复重试 WS/HTTP。
			l.terminate(goneReason(roundErr))
			return false
		case KindClosed:
			return false
		}
		if roundErr != nil {
			l.setLastError(roundErr)
			l.mu.Lock()
			delay := l.policy.NextReconnectDelay()
			l.mu.Unlock()
			log.Printf("HTTP 载体失败（%v），%.0fs 后重试", roundErr, delay.Seconds())
			sleepCtx(ctx, delay)
			continue
		}
		// 一轮成功：退避归零，检查是否到探测点。
		l.mu.Lock()
		l.policy.ResetAfterConnect()
		l.mu.Unlock()
		if !time.Now().Before(nextProbeAt) {
			if l.probeWSOnce(ctx) {
				return true // 载体循环顶部重新走 runWS，由它 set carrier
			}
			l.mu.Lock()
			probeWait := l.policy.NextProbeDelay()
			l.mu.Unlock()
			if probeWait > probeMax {
				probeWait = probeMax
			}
			nextProbeAt = time.Now().Add(probeWait)
			log.Printf("WS 仍不可用，%.0fs 后再探测", probeWait.Seconds())
		}
		elapsed := time.Since(started)
		if elapsed < interval {
			sleepCtx(ctx, min(interval-elapsed, max(50*time.Millisecond, time.Until(nextProbeAt))))
		}
	}
	return false
}

// httpRoundBlocking 跑一轮往返，最多等 maxWait；唤醒/到点时取消在途请求立即返回。
// 对齐 Python 的"放弃在途"（round_task.cancel）：请求按 id 幂等，下一轮重投。
func (l *Link) httpRoundBlocking(ctx context.Context, maxWait time.Duration) error {
	roundCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- l.httpRound(roundCtx) }()
	var timer <-chan time.Time
	if maxWait > 0 {
		timer = time.After(maxWait)
	}
	select {
	case err := <-done:
		return err
	case <-l.wake:
		cancel() // 有新上行要立刻发：放弃在途（幂等），下一轮带上新消息重投
		<-done   // 等请求 goroutine 退出，防泄漏
		return nil
	case <-timer:
		cancel()
		<-done
		return nil
	case <-ctx.Done():
		cancel()
		<-done
		return Unavailable("请求被取消: %v", ctx.Err())
	}
}

// httpRound 一次上行批次 → 下行批次的往返；成功时推进 outbox 与时钟
// （link.py:1241-1305）。
func (l *Link) httpRound(ctx context.Context) error {
	snap := l.store.Snapshot()
	// 装批前执行协议尺寸上限：超限条目就地丢弃，不让一条肥 result 连坐整批。
	var items []*envelope.Envelope
	var oversize []string
	for _, env := range snap.Outbox {
		if len(items) >= BatchMaxItems {
			break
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
		items = append(items, env)
	}
	if len(oversize) > 0 {
		if err := l.store.Discard(oversize...); err != nil {
			log.Printf("丢弃超限条目失败: %v", err)
		}
	}
	var sentIDs []string
	for _, env := range items {
		sentIDs = append(sentIDs, env.ID)
	}
	blob, err := envelope.BuildUplinkBatch(items, snap.DownCursor)
	if err != nil {
		return Unavailable("上行批次构建失败: %v", err)
	}
	l.mu.Lock()
	poll := l.opts.PollIntervalS
	l.mu.Unlock()
	timeout := HTTPTimeoutS
	if t := time.Duration(poll)*time.Second + 10*time.Second; t > timeout {
		timeout = t
	}
	resp, err := l.client.Request(ctx, http.MethodPost, LinkPath, blob, timeout, nil)
	if err != nil {
		return err
	}
	if err := RaiseForStatus(resp, sentIDs, "link"); err != nil {
		return err
	}
	l.noteInbound()
	downlink, err := envelope.ParseDownlinkBatch(resp.Body)
	if err != nil {
		return Unavailable("下行批次解析失败: %v", err)
	}
	// 200 表示这一批已被服务端接收。优先按服务端返回的 ack_id 前移；
	// 若没给 ack_id，则以"本批已接收"为确认依据。
	if downlink.AckID != "" {
		if _, err := l.store.AckThrough(downlink.AckID); err != nil {
			log.Printf("ack_id=%s 删除 outbox 失败: %v", downlink.AckID, err)
		}
	} else {
		for _, id := range sentIDs {
			_, _ = l.store.AckThrough(id)
		}
	}
	if downlink.ServerTimeMS > 0 {
		l.clock.Observe(time.Now().UnixMilli(), downlink.ServerTimeMS, resp.RTT.Milliseconds())
	}
	for _, env := range downlink.Items {
		if err := l.onDownlink(env); err != nil {
			return Unavailable("下行 %s 处理失败: %v", env.ID, err)
		}
	}
	l.wake.drain()
	return nil
}

// probeWSOnce 探测 WS 是否恢复；连上即关（真正的会话交给载体循环重建）。
func (l *Link) probeWSOnce(ctx context.Context) bool {
	ws, err := l.openWS(ctx)
	if err != nil {
		switch KindOf(err) {
		case KindAuth:
			log.Printf("WS 探测鉴权失败：%v", err)
			l.reauthOrWait(ctx)
		case KindGone:
			log.Printf("探测发现终态：%v", err)
			l.terminate(goneReason(err))
		}
		return false
	}
	_ = ws.Close()
	return true
}
