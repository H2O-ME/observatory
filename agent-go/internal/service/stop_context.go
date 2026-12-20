// StopContext：SCM 停止请求 → 业务循环取消的桥。
package service

import (
	"context"
	"sync/atomic"
	"time"
)

// StopContext 供业务主循环感知停止请求。Expired 为真后允许提交
// STOP_PENDING 进度（Host 的 checkPoint 心跳据此递增）。
type StopContext struct {
	ctx      context.Context
	cancel   context.CancelFunc
	expired  atomic.Bool
	expireAt time.Time
}

// NewStopContext 构建未触发的停止上下文。
func NewStopContext() *StopContext {
	ctx, cancel := context.WithCancel(context.Background())
	return &StopContext{ctx: ctx, cancel: cancel, expireAt: time.Now().Add(30 * time.Second)}
}

// Cancel 触发停止：取消业务 ctx 并记录过期时间（供 checkPoint 心跳）。
func (sc *StopContext) Cancel() {
	sc.expired.Store(true)
	sc.cancel()
}

// Expired 是否已收到停止请求。
func (sc *StopContext) Expired() bool { return sc.expired.Load() }

// Context 业务循环应监听的取消信号。
func (sc *StopContext) Context() context.Context { return sc.ctx }

// Done 取消信号 channel。
func (sc *StopContext) Done() <-chan struct{} { return sc.ctx.Done() }
