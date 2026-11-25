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
