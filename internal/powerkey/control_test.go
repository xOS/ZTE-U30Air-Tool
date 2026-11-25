package powerkey

import (
	"path/filepath"
	"testing"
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
