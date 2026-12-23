package command

import "testing"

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

	_, percent, used, total, avail, _, _, ok := quickCPUMem()
	if calls != 2 {
		t.Fatalf("心跳应重新采样内存（不能复用启动快照），实际调用 %d 次", calls)
	}
	if !ok || total != 4000*1024*1024 || avail != 500*1024*1024 || used != 3500*1024*1024 || percent != 87.5 {
		t.Fatalf("心跳内存指标未更新: total=%d avail=%d used=%d pct=%v ok=%v", total, avail, used, percent, ok)
	}
}
