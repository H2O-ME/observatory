// 采集循环、帧上传循环与心跳载荷（Go 受控端 screenshot/timeline 运行时）。
package app

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/H2O-ME/observatory/agent-go/internal/command"
	"github.com/H2O-ME/observatory/agent-go/internal/link"
)

// fullSysCacheTTL 全量 sysinfo 静态字段缓存周期（对齐 Python 5 分钟刷新）。
const fullSysCacheTTL = 5 * time.Minute

// cachedFullSysinfo 返回缓存的全量 sysinfo（过期或首次时同步重算一次）。
func (a *App) cachedFullSysinfo() map[string]any {
	a.sysMu.Lock()
	defer a.sysMu.Unlock()
	if a.sysCache == nil || time.Since(a.sysCacheAt) >= fullSysCacheTTL {
		full := command.CollectSysinfo(a.Version).ToMap()
		if _, bad := full["error"]; !bad {
			a.sysCache = full
			a.sysCacheAt = time.Now()
		}
	}
	out := make(map[string]any, len(a.sysCache))
	for k, v := range a.sysCache {
		out[k] = v
	}
	return out
}

// heartbeatPayload 心跳/hello 附加载荷：sysinfo 快照 + state.capture 健康。
// 静态字段（磁盘/CPU 型号/网卡 IP 等）合并自 5 分钟缓存的全量快照，
// CPU/内存/uptime 取每次心跳的实时值（替代 Python _sysinfo_loop 的周期上报）。
func (a *App) heartbeatPayload() map[string]any {
	quick := command.QuickPayload(a.Version)
	sys := a.cachedFullSysinfo()
	for k, v := range quick {
		sys[k] = v
	}
	payload := map[string]any{
		"sysinfo": sys,
	}
	statePayload := map[string]any{
		"updating":       a.updating.Load(),
		"control_active": a.controlActive.Load(),
	}
	// 线路徽标只上报真实证据：
	//   - 主链路：当前活动连接握手/响应头真实识别出的服务商（ESA/Cloudflare），DoH 为对端 IP 命中本机 DoH 结果集；
	//   - 上传：最近一次真实成功（2xx）上传所用的连接证据（从未成功上传过则不上报上传徽标）。
	mf := a.client.MainRouteFactsOf(a.Link.Carrier())
	routePayload := map[string]any{
		"main_edge":      mf.Edge,
		"main_transport": a.Link.Carrier(),
		"main_doh":       mf.Doh,
		"main_ech":       mf.ECH,
	}
	if upEdge, upDoh, upECH, valid := a.client.LastUploadFacts(); valid {
		routePayload["upload_edge"] = upEdge
		routePayload["upload_doh"] = upDoh
		routePayload["upload_ech"] = upECH
	}
	statePayload["route"] = routePayload
	if a.captureEngine != nil {
		statePayload["capture"] = a.captureEngine.Health().ToMap()
	}
	payload["state"] = statePayload
	return payload
}

// routeWatchLoop 监测真实链路证据变化（主链路切换/ECH/DoH 变化、上传落点或加密证据变化），
// 一旦变化立即触发一次心跳上报，使控制台各功能页徽标秒级跟上真实链路。
func (a *App) routeWatchLoop(ctx context.Context) {
	var last string
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			mf := a.client.MainRouteFactsOf(a.Link.Carrier())
			cur := fmt.Sprintf("%s|%s|%t|%t", a.Link.Carrier(), mf.Edge, mf.Doh, mf.ECH)
			if upEdge, upDoh, upECH, ok := a.client.LastUploadFacts(); ok {
				cur += fmt.Sprintf("|%s|%t|%t", upEdge, upDoh, upECH)
			}
			if last != "" && cur != last {
				a.Link.RequestHeartbeat()
			}
			last = cur
		}
	}
}

// wakeCapture 唤醒周期采集循环：配置变更、控制会话结束后立即重新评估，
// 不必等上一个等待周期（暂停期间最长 60s）自然到期。
func (a *App) wakeCapture() {
	select {
	case a.captureWake <- struct{}{}:
	default:
	}
}

// captureLoop 周期采集：按服务端配置（capture_enabled 等）启动/暂停。
// capture_enabled 由服务端按 go_features 归属派生：Go 拥有 timeline 时才为 true。
func (a *App) captureLoop(ctx context.Context) {
	for {
		if ctx.Err() != nil {
			return
		}
		a.captureHeartbeat.Store(time.Now().UnixNano())
		now := time.Now().UnixMilli()
		a.captureEngine.Poll(now)
		due := a.captureEngine.NextDueInMS(now)
		wait := time.Duration(due) * time.Millisecond
		if wait < 500*time.Millisecond {
			wait = 500 * time.Millisecond
		}
		if wait > 60*time.Second {
			wait = 60 * time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-a.captureWake:
		case <-time.After(wait):
		}
	}
}

// frameUploadLoop 从磁盘队列取帧 → POST /api/v1/agent/frames → 成功删除。
// 失败按错误类型处理：401 单飞重注册后重试；410 终态停止；400/422 毒帧丢弃；
// 429 按 Retry-After；网络/5xx 指数退避（帧保留在队列里）。
func (a *App) frameUploadLoop(ctx context.Context) {
	delays := []time.Duration{
		time.Second,
		2 * time.Second,
		5 * time.Second,
		10 * time.Second,
		30 * time.Second,
		60 * time.Second,
	}
	failure := 0
	for {
		if ctx.Err() != nil {
			return
		}
		entry := a.frames.Next()
		if entry == nil {
			select {
			case <-ctx.Done():
				return
			case <-a.frames.WaitWake():
			case <-time.After(2 * time.Second):
			}
			continue
		}
		err := a.client.UploadFrame(ctx, entry.Data, entry.DeviceTSMS, entry.Kind, entry.ID, entry.SessionID)
		if err == nil {
			a.frames.Ack(entry)
			failure = 0
			continue
		}
		if ctx.Err() != nil {
			return
		}
		switch link.KindOf(err) {
		case link.KindGone:
			log.Printf("帧上传发现设备终态，停止上传: %v", err)
			return
		case link.KindAuth:
			log.Printf("帧上传鉴权失败：%v", err)
			if a.auth != nil {
				if rerr := a.auth.Reauth(ctx); rerr != nil {
					log.Printf("帧上传重认证失败: %v", rerr)
				}
			}
			// 对齐 Python：鉴权错误不推高退避计数，重认证后从最短延迟重试。
			sleepCtx(ctx, delays[0])
		case link.KindBadRequest:
			log.Printf("帧 %s 被服务端拒绝，已丢弃: %v", entry.ID, err)
			a.frames.Ack(entry)
			failure = 0
		case link.KindRateLimited:
			delay := 5 * time.Second
			if le, ok := err.(*link.Error); ok && le.RetryAfterS > 0 {
				delay = time.Duration(le.RetryAfterS * float64(time.Second))
			}
			log.Printf("帧上传被限流，%.0fs 后重试: %v", delay.Seconds(), err)
			sleepCtx(ctx, delay)
		default:
			d := delays[min(failure, len(delays)-1)]
			failure++
			log.Printf("帧上传失败（%v），%.0fs 后重试", err, d.Seconds())
			sleepCtx(ctx, d)
		}
	}
}

func sleepCtx(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}
