package link

import (
	"testing"
	"time"
)

// CarrierPolicy 纯状态机的两条例行断言（link.py:19 注释原文）：
// 2,5,10,20,30,60,120 与 120,240,480,960,1800。
func TestReconnectDelaySequence(t *testing.T) {
	p := NewCarrierPolicy(nil, 0, 0)
	want := []time.Duration{2, 5, 10, 20, 30, 60, 120, 120}
	for i, w := range want {
		if got := p.NextReconnectDelay(); got != w*time.Second {
			t.Fatalf("第 %d 次失败: want %v got %v", i, w*time.Second, got)
		}
	}
	p.ResetAfterConnect()
	if got := p.NextReconnectDelay(); got != 2*time.Second {
		t.Fatalf("重置后应回到最短退避: %v", got)
	}
}

func TestProbeDelaySequence(t *testing.T) {
	p := NewCarrierPolicy(nil, ProbeBaseS, ProbeMaxS)
	want := []time.Duration{120, 240, 480, 960, 1800, 1800}
	for i, w := range want {
		if got := p.NextProbeDelay(); got != w*time.Second {
			t.Fatalf("第 %d 次探测: want %v got %v", i, w*time.Second, got)
		}
	}
	p.ResetProbe()
	if got := p.NextProbeDelay(); got != 120*time.Second {
		t.Fatalf("重置后应回到探测基数: %v", got)
	}
}

func TestCustomReconnectDelays(t *testing.T) {
	p := NewCarrierPolicy([]time.Duration{time.Second, 3 * time.Second}, 0, 0)
	if got := p.NextReconnectDelay(); got != time.Second {
		t.Fatalf("自定义序列第一项不符: %v", got)
	}
	if got := p.NextReconnectDelay(); got != 3*time.Second {
		t.Fatalf("自定义序列第二项不符: %v", got)
	}
	if got := p.NextReconnectDelay(); got != 3*time.Second {
		t.Fatalf("应封顶在最后一项: %v", got)
	}
}
