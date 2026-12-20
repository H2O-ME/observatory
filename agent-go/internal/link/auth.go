// 重认证协调（COMPATIBILITY.md §8；link.py:1620-1680 的移植）。
// HTTP 401 与 WS 4401 共享：同一时刻最多一个 re-enroll（全程持锁串行化），
// 成功结果 60s 内可复用；连续失败按 15s×2ⁿ 退避封顶 3600s，退避在锁内等待，
// 排队的调用方落到同一次退避之后，不会各自打注册端点。
package link

import (
	"context"
	"log"
	"sync"
	"time"
)

// 重认证常量（link.py:118-125）。
const (
	ReauthRetryS       = 15 * time.Second
	ReauthResultReuseS = 60 * time.Second
	ReauthBackoffMaxS  = 3600 * time.Second
)

// AuthCoordinator 单飞重注册协调器。
type AuthCoordinator struct {
	mu       sync.Mutex
	okUntil  time.Time
	failures int

	// ReEnroll 由服务层注入：执行 enroll + 新令牌原子写盘 + 广播载体重连；
	// 返回错误即本次失败（链路退避后重试）。
	ReEnroll func(ctx context.Context) error

	retryS  time.Duration
	reuseS  time.Duration
	maxS    time.Duration
	sleepFn func(d time.Duration) // 可注入的睡眠（测试用）
}

// NewAuthCoordinator 构建协调器。
func NewAuthCoordinator(reenroll func(ctx context.Context) error) *AuthCoordinator {
	return &AuthCoordinator{
		ReEnroll: reenroll,
		retryS:   ReauthRetryS,
		reuseS:   ReauthResultReuseS,
		maxS:     ReauthBackoffMaxS,
		sleepFn:  time.Sleep,
	}
}

// Reauth 401/4401 之后走一次重新注册；成功返回 nil。
func (a *AuthCoordinator) Reauth(ctx context.Context) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	if now.Before(a.okUntil) {
		return nil // 复用近期成功结果，不重复 enroll
	}
	if a.failures > 0 {
		delay := a.retryS << min(a.failures-1, 8)
		if delay > a.maxS || delay <= 0 {
			delay = a.maxS
		}
		// 锁内退避：排队的调用方落到同一次退避之后。
		a.mu.Unlock()
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			a.mu.Lock()
			return ctx.Err()
		}
		a.mu.Lock()
	}
	if err := a.ReEnroll(ctx); err != nil {
		a.failures++
		log.Printf("重新注册失败（第 %d 次）：%v", a.failures, err)
		return err
	}
	a.failures = 0
	a.okUntil = time.Now().Add(a.reuseS)
	return nil
}
