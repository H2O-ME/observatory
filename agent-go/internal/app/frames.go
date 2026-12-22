// 采集循环、帧上传循环与心跳载荷（Go 受控端 screenshot/timeline 运行时）。
package app

import (
	"context"
	"log"
	"time"

	"github.com/H2O-ME/observatory/agent-go/internal/command"
	"github.com/H2O-ME/observatory/agent-go/internal/link"
)

// heartbeatPayload 心跳/hello 附加载荷：sysinfo 快照 + state.capture 健康。
// 采集健康是服务端推导 Go screenshot 能力位与界面展示的唯一来源。
func (a *App) heartbeatPayload() map[string]any {
	payload := map[string]any{
		"sysinfo": command.QuickPayload(a.Version),
	}
	statePayload := map[string]any{
		"updating": a.updating.Load(),
	}
	if a.captureEngine != nil {
		statePayload["capture"] = a.captureEngine.Health().ToMap()
	}
	payload["state"] = statePayload
	return payload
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
		err := a.client.UploadFrame(ctx, entry.Data, entry.DeviceTSMS, entry.Kind, entry.ID)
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
			sleepCtx(ctx, delays[min(failure, len(delays)-1)])
			failure++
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
