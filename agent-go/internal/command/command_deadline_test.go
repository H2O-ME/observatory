package command

import (
	"encoding/json"
	"testing"
)

func TestParseCommandDeadlineTolerance(t *testing.T) {
	now := int64(1000)
	cases := []struct {
		name string
		raw  any
		want int64
	}{
		{"positive int", 30000, 30000},
		{"positive int64", int64(4500), 4500},
		{"integral float", json.Number("30000.0"), 30000},
		{"scientific integral", json.Number("1e4"), 10000},
		{"numeric string ignored", "30000", 0},
		{"fractional ignored", 30000.5, 0},
		{"negative ignored", -5, 0},
		{"zero ignored", 0, 0},
		{"bool ignored", true, 0},
		{"object ignored", map[string]any{"v": 1}, 0},
		{"null ignored", nil, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := map[string]any{
				"command_id":  "deadline-" + tc.name,
				"type":        "files",
				"deadline_ms": tc.raw,
			}
			cmd, err := ParseCommand(body, now)
			if err != nil {
				t.Fatalf("字段类型不符不应让 ParseCommand 失败: %v", err)
			}
			if cmd.DeadlineMS != tc.want {
				t.Fatalf("DeadlineMS=%d want %d", cmd.DeadlineMS, tc.want)
			}
		})
	}
	// 缺省 deadline_ms 也不报错且为 0（无预算）。
	cmd, err := ParseCommand(map[string]any{"command_id": "missing", "type": "sysinfo"}, now)
	if err != nil || cmd.DeadlineMS != 0 {
		t.Fatalf("缺省 deadline_ms 应为 0: cmd=%+v err=%v", cmd, err)
	}
}

func TestCommandBudgetRequiresReceivedAt(t *testing.T) {
	// 有预算但未记录接收时刻（ReceivedAt<=0）：视为无预算（commands.py:91-97）。
	for _, receivedAt := range []int64{0, -1} {
		cmd := &Command{ID: "no-received", DeadlineMS: 5000, ReceivedAt: receivedAt}
		if got := cmd.RemainingMS(1000); got != -1 {
			t.Fatalf("ReceivedAt=%d RemainingMS=%d want -1", receivedAt, got)
		}
		if cmd.IsExpired(1 << 40) {
			t.Fatalf("ReceivedAt=%d 不应判过期", receivedAt)
		}
	}
	// 无预算（DeadlineMS<=0）即使 ReceivedAt 有效也不过期。
	free := &Command{ID: "free", DeadlineMS: 0, ReceivedAt: 1000}
	if free.RemainingMS(2000) != -1 || free.IsExpired(1<<40) {
		t.Fatalf("无预算语义异常: rem=%d", free.RemainingMS(2000))
	}
	// 正常预算仍按 ReceivedAt+DeadlineMS 判定。
	cmd := &Command{ID: "ok", DeadlineMS: 5000, ReceivedAt: 1000}
	if got := cmd.RemainingMS(3000); got != 3000 {
		t.Fatalf("RemainingMS=%d want 3000", got)
	}
	if cmd.IsExpired(6000) || !cmd.IsExpired(6001) {
		t.Fatalf("预算过期边界异常")
	}
}
