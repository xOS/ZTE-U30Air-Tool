package powerkey

import (
	"path/filepath"
	"testing"
	"time"
)

func TestSecondaryKeyPolicyPersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "physical-keys.json")
	control := New(path)
	if state := control.Status(); state.Active || state.Secondary != reboot || !state.BlockSIMSwitch {
		t.Fatalf("initial status: %+v", state)
	}
	restart := string(reboot)
	if control.Configure(&restart, nil) == nil {
		t.Fatal("accepted configuration when the hardware wasn't available")
	}
	control.setActive(true)
	for _, mode := range []keyMode{reboot, blocked} {
		value, block := string(mode), true
		if err := control.Configure(&value, &block); err != nil {
			t.Fatal(err)
		}
		if got := New(path).Status(); got.Secondary != mode || !got.BlockSIMSwitch {
			t.Fatalf("loaded %+v, want %q with SIM switch blocked", got, mode)
		}
	}
	invalid := "invalid"
	if control.Configure(&invalid, nil) == nil {
		t.Fatal("accepted invalid policy")
	}
}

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
