package powerkey

import (
	"testing"
	"time"
)

func TestReleasedAfter(t *testing.T) {
	cases := []struct {
		held time.Duration
		want powerAction
	}{
		{100 * time.Millisecond, tap},
		{2999 * time.Millisecond, tap},
		{3 * time.Second, shutdown},
		{4999 * time.Millisecond, shutdown},
		{5 * time.Second, restart},
		{6 * time.Second, restart},
	}
	for _, test := range cases {
		if got := releasedAfter(test.held); got != test.want {
			t.Errorf("release after %s = %v, want %v", test.held, got, test.want)
		}
	}
}

func TestBlockSIMSwitchKeepsFirstPowerTap(t *testing.T) {
	var taps powerTaps
	for _, tc := range []struct {
		at   time.Duration
		want bool
	}{
		{time.Second, true},
		{1300 * time.Millisecond, false},
		{1500 * time.Millisecond, false},
		{2500 * time.Millisecond, true},
	} {
		if got := taps.forward(tc.at, true); got != tc.want {
			t.Errorf("power tap at %s: got %v, want %v", tc.at, got, tc.want)
		}
	}
	if !taps.forward(2600*time.Millisecond, false) {
		t.Fatal("native double tap was suppressed")
	}
}
