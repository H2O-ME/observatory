package link

import (
	"testing"
	"time"
)

func TestWSReadTimeout(t *testing.T) {
	cases := []struct {
		heartbeat time.Duration
		want      time.Duration
	}{
		{0, 90 * time.Second},
		{2 * time.Second, 90 * time.Second},
		{20 * time.Second, 90 * time.Second},
		{30 * time.Second, 90 * time.Second},
		{120 * time.Second, 360 * time.Second},
	}
	for _, tc := range cases {
		if got := wsReadTimeout(tc.heartbeat); got != tc.want {
			t.Fatalf("wsReadTimeout(%s)=%s, want %s", tc.heartbeat, got, tc.want)
		}
	}
}
