package app

import (
	"context"
	"log"
	"time"
)

// 主循环假死自检参数：
//   - 在线载体上服务端按心跳周期持续下发 ping/pong/welcome/配置，若载体显示在线却连续
//     超过 livenessSilentFloor（10 分钟）且远超 15 倍心跳周期收不到任何下行字节，
//     说明读泵/事件循环已假死，主动退出交给 SCM 失败恢复拉起。
//   - 采屏主循环 captureLoop 正常最坏 60s 唤醒一次 + 20s helper 超时，若超过
//     captureStallLimit（5 分钟）未推进也判定循环卡死。
const (
	livenessCheckInterval = 30 * time.Second
	livenessSilentFloor   = 10 * time.Minute
	captureStallLimit     = 5 * time.Minute
)

type livenessVerdict struct {
	stall  bool
	reason string
}

// evaluateLiveness 纯判定函数（便于单测覆盖各阈值与维护期豁免分支）。
func evaluateLiveness(
	carrierActive bool,
	inboundAge time.Duration,
	heartbeatS int64,
	captureEnabled bool,
	captureAge time.Duration,
	inMaintenance bool,
) livenessVerdict {
	if inMaintenance {
		// 更新/卸载维护期进程即将主动换包退出，交由原有生命周期管理，绝不误杀。
		return livenessVerdict{}
	}
	if carrierActive {
		hb := time.Duration(heartbeatS) * time.Second
		if hb <= 0 {
			hb = 20 * time.Second
		}
		limit := 15 * hb
		if limit < livenessSilentFloor {
			limit = livenessSilentFloor
		}
		if inboundAge >= 0 && inboundAge > limit {
			return livenessVerdict{true, "链路在线但长时间无任何下行收发（读泵/载体循环疑似假死）"}
		}
	}
	if captureEnabled && captureAge > captureStallLimit {
		return livenessVerdict{true, "采屏循环超过阈值未推进（疑似永久阻塞）"}
	}
	return livenessVerdict{}
}

// livenessLoop 主循环假死监督器：发现永久卡死且不在维护期时回调 onStall（通常退出进程）。
func (a *App) livenessLoop(ctx context.Context, onStall func()) {
	ticker := time.NewTicker(livenessCheckInterval)
	defer ticker.Stop()
	started := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if time.Since(started) < 3*time.Minute {
				// 启动宽限期：等 WS 鉴权/HTTP 降级稳定。
				continue
			}
			captureEnabled := a.captureEngine != nil
			captureAge := time.Duration(0)
			if captureEnabled {
				v := a.captureHeartbeat.Load()
				if v != 0 {
					captureAge = time.Since(time.Unix(0, v))
				}
			}
			verdict := evaluateLiveness(
				a.Link.CarrierActive(),
				a.Link.LastInboundAge(),
				a.Link.HeartbeatIntervalS(),
				captureEnabled,
				captureAge,
				a.maintenanceBusy() != "",
			)
			if verdict.stall {
				log.Printf("主循环假死自检触发退出（交由 SCM 恢复拉起）：%s", verdict.reason)
				onStall()
				return
			}
		}
	}
}
