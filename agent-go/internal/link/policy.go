package link

import "time"

// 载体策略常量（link.py:104-114）。
const (
	// ProbeBaseS HTTP 载体稳定后向上探测 WS 的起始间隔。
	ProbeBaseS = 120 * time.Second
	// ProbeMaxS 探测间隔封顶。
	ProbeMaxS = 1800 * time.Second
	// MinHTTPRoundS 一轮"秒回"后的最小间隔，避免空批把服务端打成短轮询。
	MinHTTPRoundS = 1 * time.Second
)

// ReconnectDelays WS 失败后的重连退避序列，最后一项封顶重复。
var ReconnectDelays = []time.Duration{
	2 * time.Second, 5 * time.Second, 10 * time.Second,
	20 * time.Second, 30 * time.Second, 60 * time.Second, 120 * time.Second,
}

// WSFastRetryDelays：WS 瞬时断链（非鉴权/终态）先原地短退避重连，
// 连续失败或连接稳定 >=WSStableS 才重新计数（对齐 Python 0.3.27）。
var WSFastRetryDelays = []time.Duration{1 * time.Second, 3 * time.Second, 5 * time.Second}

// WSStableS 一次 WS 连接持续这么久视为稳定（重置快速重试计数）。
const WSStableS = 15 * time.Second

// CarrierPolicy 载体升/降级的纯状态机：只存计数，不读时钟、不做 IO
// （link.py:180-220 的逐行移植，时间由调用方传入）。
type CarrierPolicy struct {
	reconnectDelays []time.Duration
	probeBaseS      time.Duration
	probeMaxS       time.Duration
	failureIndex    int
	probeAttempt    int
}

// NewCarrierPolicy 构建策略；参数为零值时用协议默认。
func NewCarrierPolicy(reconnectDelays []time.Duration, probeBaseS, probeMaxS time.Duration) *CarrierPolicy {
	p := &CarrierPolicy{probeBaseS: ProbeBaseS, probeMaxS: ProbeMaxS}
	if len(reconnectDelays) > 0 {
		p.reconnectDelays = reconnectDelays
	} else {
		p.reconnectDelays = ReconnectDelays[:]
	}
	if probeBaseS > 0 {
		p.probeBaseS = probeBaseS
	}
	if probeMaxS > 0 {
		p.probeMaxS = probeMaxS
	}
	return p
}

// NextReconnectDelay 网络失败后的等待秒数：2,5,10,20,30,60,120,120,…
func (p *CarrierPolicy) NextReconnectDelay() time.Duration {
	if len(p.reconnectDelays) == 0 {
		return 0
	}
	idx := p.failureIndex
	if idx >= len(p.reconnectDelays) {
		idx = len(p.reconnectDelays) - 1
	}
	p.failureIndex++
	return p.reconnectDelays[idx]
}

// ResetAfterConnect 通道成功工作一次后回到最短退避。
func (p *CarrierPolicy) ResetAfterConnect() { p.failureIndex = 0 }

// NextProbeDelay 下一次探测 WS 的间隔：base ×2 递增，封顶 probe_max_s。
func (p *CarrierPolicy) NextProbeDelay() time.Duration {
	delay := p.probeBaseS << p.probeAttempt
	if delay > p.probeMaxS || delay <= 0 { // <=0 防溢出回绕
		delay = p.probeMaxS
	}
	p.probeAttempt++
	return delay
}

// ResetProbe 进入 HTTP 载体时重置探测计数。
func (p *CarrierPolicy) ResetProbe() { p.probeAttempt = 0 }

// ProbeAttempts 已发生的探测计数（诊断用）。
func (p *CarrierPolicy) ProbeAttempts() int { return p.probeAttempt }
