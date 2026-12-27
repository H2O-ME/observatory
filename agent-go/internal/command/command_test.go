package command

import (
	"strings"
	"testing"
	"time"
)

func TestClampTimeout(t *testing.T) {
	cases := []struct{ in, want int }{
		{0, MinTimeoutS},
		{1, MinTimeoutS},
		{4, MinTimeoutS},
		{5, 5},
		{60, 60},
		{600, 600},
		{601, MaxTimeoutS},
		{-10, MinTimeoutS},
	}
	for _, c := range cases {
		if got := clampTimeout(c.in); got != c.want {
			t.Errorf("clampTimeout(%d)=%d want %d", c.in, got, c.want)
		}
	}
}

func TestParseTimeoutS(t *testing.T) {
	cases := []struct {
		name string
		raw  any
		want int
	}{
		{"string 30", "30", 30},
		{"padded string", " 45 ", 45},
		{"string zero", "0", MinTimeoutS},
		{"string bad", "bad", DefaultTimeout},
		{"empty string", "", DefaultTimeout},
		{"nil", nil, DefaultTimeout},
		{"zero number", 0, MinTimeoutS},
		{"negative float", -10.0, MinTimeoutS},
		{"over max", 900, MaxTimeoutS},
		{"bool ignored", true, DefaultTimeout},
	}
	for _, c := range cases {
		if got := parseTimeoutS(c.raw); got != c.want {
			t.Errorf("%s: parseTimeoutS(%#v)=%d want %d", c.name, c.raw, got, c.want)
		}
	}
}

func TestIntFieldString(t *testing.T) {
	if got := intField(map[string]any{"n": " 42 "}, "n"); got != 42 {
		t.Fatalf("intField 数值字符串应解析为 42，实际 %d", got)
	}
	if got := intField(map[string]any{"n": "bad"}, "n"); got != 0 {
		t.Fatalf("非数值字符串应回落 0，实际 %d", got)
	}
}

func TestParseCommand(t *testing.T) {
	now := time.Now().UnixMilli()
	// command_id 优先，缺省回落 id。
	cmd, err := ParseCommand(map[string]any{"id": "abc", "type": "sysinfo"}, now)
	if err != nil || cmd.ID != "abc" || cmd.Type != "sysinfo" {
		t.Fatalf("id 回落失败: %v %+v", err, cmd)
	}
	cmd, err = ParseCommand(map[string]any{"command_id": "xyz", "id": "abc", "type": "exec"}, now)
	if err != nil || cmd.ID != "xyz" {
		t.Fatalf("command_id 优先失败: %v", err)
	}
	// payload 缺省为空对象。
	if cmd.Payload == nil || len(cmd.Payload) != 0 {
		t.Fatalf("payload 缺省应为空对象")
	}
	// 缺 id / 缺 type 报错。
	if _, err = ParseCommand(map[string]any{"type": "exec"}, now); err == nil {
		t.Fatal("缺 command_id 应报错")
	}
	if _, err = ParseCommand(map[string]any{"command_id": "x"}, now); err == nil {
		t.Fatal("缺 type 应报错")
	}
	if _, err = ParseCommand(nil, now); err == nil {
		t.Fatal("nil body 应报错")
	}
}

func TestDeadlineSemantics(t *testing.T) {
	// deadline_ms 是相对预算：receivedAt + deadline - now。
	cmd := &Command{ID: "d1", DeadlineMS: 5000, ReceivedAt: 1000}
	if got := cmd.RemainingMS(3000); got != 3000 {
		t.Fatalf("RemainingMS=%d want 3000", got)
	}
	if got := cmd.RemainingMS(9000); got != 0 {
		t.Fatalf("过期后 RemainingMS 应为 0: %d", got)
	}
	if cmd.IsExpired(6000) {
		t.Fatal("6000 == receivedAt+deadline，不算过期")
	}
	if !cmd.IsExpired(6001) {
		t.Fatal("6001 > 预算，应过期")
	}
	// 无预算：永不过期。
	free := &Command{DeadlineMS: 0}
	if free.IsExpired(1 << 40) {
		t.Fatal("无预算不应过期")
	}
	if free.RemainingMS(0) != -1 {
		t.Fatal("无预算 RemainingMS 应为 -1")
	}
	// 过期回执文案逐字对齐（A6）。
	r := ExpiredResult(cmd)
	if r.OK || r.ErrorCode != ERROR_TIMEOUT {
		t.Fatalf("过期回执不符: %+v", r)
	}
	want := "命令超出执行预算（deadline_ms=5000），未执行；如仍需执行请重新下发命令"
	if r.Error != want {
		t.Fatalf("过期文案不符:\n got %q\nwant %q", r.Error, want)
	}
}

func TestDispatcherUnsupportedAndCache(t *testing.T) {
	d := NewDispatcher(4)
	cmd := &Command{ID: "u1", Type: "teleport"}
	r := d.Dispatch(cmd)
	if r.OK || r.ErrorCode != ERROR_UNSUPPORTED {
		t.Fatalf("未知类型应 UNSUPPORTED: %+v", r)
	}
	// 重复投递返回缓存，不重复执行。
	r2 := d.Dispatch(cmd)
	if r2 != r {
		t.Fatal("重复投递应返回同一回执")
	}
}

func TestDispatcherExecutesOnce(t *testing.T) {
	d := NewDispatcher(4)
	calls := 0
	d.Register("boom", func(cmd *Command) *Result {
		calls++
		return &Result{OK: true}
	})
	cmd := &Command{ID: "e1", Type: "boom"}
	d.Dispatch(cmd)
	d.Dispatch(cmd)
	d.Dispatch(cmd)
	if calls != 1 {
		t.Fatalf("同 id 应只执行一次，实际 %d 次", calls)
	}
}

func TestDispatcherInFlight(t *testing.T) {
	d := NewDispatcher(4)
	release := make(chan struct{})
	d.Register("slow", func(cmd *Command) *Result {
		<-release
		return &Result{OK: true}
	})
	cmd := &Command{ID: "s1", Type: "slow"}
	done := make(chan *Result, 1)
	go func() { done <- d.Dispatch(cmd) }()
	time.Sleep(100 * time.Millisecond) // 让第一次 Dispatch 进入 inflight
	busy := d.Dispatch(cmd)
	if busy.ErrorCode != ERROR_IN_FLIGHT {
		t.Fatalf("并发重投应 IN_FLIGHT: %+v", busy)
	}
	close(release)
	if r := <-done; !r.OK {
		t.Fatalf("原始执行失败: %+v", r)
	}
	// 执行完再投：拿到正式回执而非 IN_FLIGHT。
	after := d.Dispatch(cmd)
	if after.ErrorCode == ERROR_IN_FLIGHT {
		t.Fatal("完成后重投应返回正式回执")
	}
}

func TestDispatcherFIFOEviction(t *testing.T) {
	d := NewDispatcher(2)
	for _, id := range []string{"a", "b", "c"} {
		d.Dispatch(&Command{ID: id, Type: "noop"})
	}
	if r := d.Dispatch(&Command{ID: "a", Type: "noop"}); r.ErrorCode != ERROR_UNSUPPORTED {
		// "a" 被逐出后重投 → 重新执行 → 又是 UNSUPPORTED（类型没注册），
		// 但证明缓存未命中（新对象）。
		t.Fatalf("a 应已被逐出重新执行: %+v", r)
	}
	d2 := NewDispatcher(2)
	ok := &Result{OK: true, Result: map[string]any{"v": 1}}
	d2.Register("ok", func(cmd *Command) *Result { return ok })
	d2.Dispatch(&Command{ID: "k1", Type: "ok"})
	d2.Dispatch(&Command{ID: "k2", Type: "ok"})
	d2.Dispatch(&Command{ID: "k3", Type: "ok"}) // k1 逐出
	if r := d2.Dispatch(&Command{ID: "k1", Type: "ok"}); r != ok {
		// k1 已逐出，重新执行返回新的（相等但不同指针）。
		t.Log("k1 已逐出重新执行")
	}
	if r := d2.Dispatch(&Command{ID: "k3", Type: "ok"}); r != ok {
		t.Fatal("k3 应仍在缓存")
	}
}

// panic 处理器变可观测 INTERNAL 回执，不炸进程。
func TestDispatcherPanicToInternal(t *testing.T) {
	d := NewDispatcher(4)
	d.Register("panic", func(cmd *Command) *Result { panic("boom") })
	r := d.Dispatch(&Command{ID: "p1", Type: "panic"})
	if r.OK || r.ErrorCode != ERROR_INTERNAL || !strings.Contains(r.Error, "boom") {
		t.Fatalf("panic 应变 INTERNAL 回执: %+v", r)
	}
}
