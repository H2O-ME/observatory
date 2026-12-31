package app

import (
	"testing"
	"time"
)

func TestEvaluateLiveness(t *testing.T) {
	cases := []struct {
		name      string
		active    bool
		inbound   time.Duration
		captureOn bool
		captureIn time.Duration
		maint     bool
		wantStall bool
	}{
		{"healthy ws", true, 30 * time.Second, true, time.Second, false, false},
		{"offline network is not deadlock", false, 30 * time.Minute, true, time.Second, false, false},
		{"silent online carrier beyond threshold", true, 15 * time.Minute, true, time.Second, false, true},
		{"capture stalled", true, time.Minute, true, 6 * time.Minute, false, true},
		{"capture disabled ignores capture heartbeat", true, time.Minute, false, time.Hour, false, false},
		{"maintenance exempts stall", true, time.Hour, true, time.Hour, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := evaluateLiveness(tc.active, tc.inbound, 20, tc.captureOn, tc.captureIn, tc.maint)
			if got.stall != tc.wantStall {
				t.Fatalf("stall=%v want %v (reason=%s)", got.stall, tc.wantStall, got.reason)
			}
		})
	}
}
