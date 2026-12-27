package link

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// 退避期间绝不释放锁：失败一次后并发 20 个 401 同时进来，只能触发一次新的 ReEnroll，
// 其余调用方复用该次成功结果（okUntil）。
func TestAuthReauthBackoffHoldsLockSingleFlight(t *testing.T) {
	var enrollCalls atomic.Int32
	var sleepCalls atomic.Int32
	a := NewAuthCoordinator(func(ctx context.Context) error {
		n := enrollCalls.Add(1)
		if n == 1 {
			return errors.New("first enroll fails")
		}
		return nil
	})
	a.sleepFn = func(d time.Duration) {
		if d != ReauthRetryS {
			t.Errorf("首次退避应为 %s，实际 %s", ReauthRetryS, d)
		}
		sleepCalls.Add(1)
		runtime.Gosched() // 不真睡，只让出调度放大并发交错窗口
	}

	if err := a.Reauth(context.Background()); err == nil {
		t.Fatal("首次 ReEnroll 失败应返回错误")
	}
	if a.failures != 1 {
		t.Fatalf("失败计数应为 1，实际 %d", a.failures)
	}

	const n = 20
	var wg sync.WaitGroup
	errs := make(chan error, n)
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func() {
			defer wg.Done()
			errs <- a.Reauth(context.Background())
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("并发 Reauth 应成功: %v", err)
		}
	}
	if got := enrollCalls.Load(); got != 2 {
		t.Fatalf("并发退避后只应额外 ReEnroll 一次（总 2 次），实际 %d", got)
	}
	if got := sleepCalls.Load(); got != 1 {
		t.Fatalf("退避只应发生一次，实际 %d", got)
	}
}

// 真实 timer 退避时 ctx 取消：立即返回且释放互斥锁，不死锁。
func TestAuthReauthBackoffContextCancelReleasesLock(t *testing.T) {
	a := NewAuthCoordinator(func(ctx context.Context) error { return nil })
	a.failures = 1
	a.retryS = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	if err := a.Reauth(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("退避被取消应返回 context.Canceled，实际 %v", err)
	}
	done := make(chan struct{})
	go func() {
		a.mu.Lock()
		a.mu.Unlock()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("退避取消后互斥锁未释放")
	}
}
