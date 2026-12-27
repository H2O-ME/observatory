package command

import (
	"math"
	"testing"
	"time"
)

func TestMemoryIsSampledLiveOnEveryCollect(t *testing.T) {
	original := readMemoryStatus
	t.Cleanup(func() { readMemoryStatus = original })
	calls := 0
	readMemoryStatus = func() (int64, int64, error) {
		calls++
		if calls == 1 {
			return 4000, 1000, nil // 第一次：已用 3000MB（75%）
		}
		return 4000, 500, nil // 第二次：已用 3500MB（87.5%）
	}

	info := CollectSysinfo("test")
	if calls != 1 {
		t.Fatalf("CollectSysinfo 应采样一次内存，实际 %d", calls)
	}
	if info.MemTotal != 4000*1024*1024 || info.MemAvailable != 1000*1024*1024 || info.MemPercent != 75 {
		t.Fatalf("首次内存快照异常: total=%d avail=%d pct=%v", info.MemTotal, info.MemAvailable, info.MemPercent)
	}

	_, _, percent, used, total, avail, _, _, ok := quickCPUMem()
	if calls != 2 {
		t.Fatalf("心跳应重新采样内存（不能复用启动快照），实际调用 %d 次", calls)
	}
	if !ok || total != 4000*1024*1024 || avail != 500*1024*1024 || used != 3500*1024*1024 || percent != 87.5 {
		t.Fatalf("心跳内存指标未更新: total=%d avail=%d used=%d pct=%v ok=%v", total, avail, used, percent, ok)
	}
}

func TestCPUSamplerWindowAndFailure(t *testing.T) {
	original := readSystemTimes
	t.Cleanup(func() { readSystemTimes = original })

	// GetSystemTimes 失败 → ok=false。
	readSystemTimes = func() (int64, int64, bool) { return 0, 0, false }
	sampler := newCPUSampler()
	if pct, ok := sampler.sample(); ok || pct != 0 {
		t.Fatalf("采样失败应返回 (0,false): pct=%v ok=%v", pct, ok)
	}

	// 首次成功但没有窗口差值 → 无有效样本 ok=false；超过 1s 后按差值计算。
	calls := 0
	readSystemTimes = func() (int64, int64, bool) {
		calls++
		if calls == 1 {
			return 100, 1000, true
		}
		return 400, 2000, true // dIdle=300 / dTotal=1000 → 70%
	}
	sampler = newCPUSampler()
	if pct, ok := sampler.sample(); ok || pct != 0 {
		t.Fatalf("首次采样无有效差值应 ok=false: pct=%v ok=%v", pct, ok)
	}
	sampler.mu.Lock()
	sampler.lastAt = time.Now().Add(-2 * time.Second)
	sampler.mu.Unlock()
	pct, ok := sampler.sample()
	if !ok || math.Abs(pct-70) > 0.001 {
		t.Fatalf("CPU 差值采样异常: pct=%v ok=%v", pct, ok)
	}
}

func TestCPUPercentUnavailableDegradesToNil(t *testing.T) {
	originalTimes := readSystemTimes
	originalSampler := cpuSample
	t.Cleanup(func() {
		readSystemTimes = originalTimes
		cpuSample = originalSampler
	})
	readSystemTimes = func() (int64, int64, bool) { return 0, 0, false }
	cpuSample = newCPUSampler()

	payload := QuickPayload("test")
	value, present := payload["cpu_percent"]
	if !present || value != nil {
		t.Fatalf("CPU 采样失败时心跳应显式输出 cpu_percent=null: %#v", payload)
	}

	info := CollectSysinfo("test")
	if info.CPUPercent != nil {
		t.Fatalf("CPU 采样失败时 CPUPercent 应为 nil: %v", *info.CPUPercent)
	}
	m := info.ToMap()
	if v, ok := m["cpu_percent"]; !ok || v != nil {
		t.Fatalf("ToMap 应输出 cpu_percent=null: %#v", m["cpu_percent"])
	}
}

func TestCollectSysinfoSessionsShape(t *testing.T) {
	info := CollectSysinfo("test")
	if info.Sessions == nil {
		t.Fatal("Sessions 不应为 nil（JSON 必须是空数组而非 null）")
	}
	m := info.ToMap()
	raw, ok := m["sessions"].([]any)
	if !ok {
		t.Fatalf("ToMap sessions 应为 JSON 数组: %#v", m["sessions"])
	}
	for _, itemRaw := range raw {
		item, ok := itemRaw.(map[string]any)
		if !ok {
			t.Fatalf("session 条目应为对象: %#v", itemRaw)
		}
		for _, key := range []string{"session_id", "username", "state", "station", "is_console", "capturable"} {
			if _, exists := item[key]; !exists {
				t.Fatalf("session 缺少字段 %q: %#v", key, item)
			}
		}
	}
}
