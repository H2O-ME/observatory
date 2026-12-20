package link

import (
	"sync"
	"time"
)

// Clock 服务端时钟偏置（config.py:361-394 的最小移植）。
// observe 只做单调收敛：每次收到带 server_time_ms 的响应/信封都采用新偏置，
// 单次采样无法判断谁错，服务端时间是唯一权威。偏置只做诊断/估算服务端时间，
// 所有调度用本机单调钟——0.3.20 类时钟事故在 Go 结构上不可能复现。
type Clock struct {
	mu                 sync.Mutex
	deviceTimeOffsetMS int64
	updatedAtMS        int64
}

// DeviceNowMS 本机（设备）当前毫秒时间戳。
func (c *Clock) DeviceNowMS() int64 { return time.Now().UnixMilli() }

// ServerNowMS 由设备当前时间估算服务端当前时间（device_now - offset）。
func (c *Clock) ServerNowMS() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.Now().UnixMilli() - c.deviceTimeOffsetMS
}

// OffsetMS 当前偏置（诊断用）。
func (c *Clock) OffsetMS() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.deviceTimeOffsetMS
}

// Observe 采样一次服务端时间。offset = device - (server + rtt/2)（config.py:342
// 定义）；设备快于服务端为正，减半个 RTT 把"服务端生成响应"与"设备收到"对齐。
func (c *Clock) Observe(deviceTimeMS, serverTimeMS, rttMS int64) {
	if deviceTimeMS <= 0 || serverTimeMS <= 0 || rttMS < 0 {
		return
	}
	offset := deviceTimeMS - serverTimeMS - rttMS/2
	c.mu.Lock()
	c.deviceTimeOffsetMS = offset
	c.updatedAtMS = deviceTimeMS
	c.mu.Unlock()
}
