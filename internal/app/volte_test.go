package app

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestVoLTEPolicyDefaultsOnAndPreservesExplicitOff(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "volte.json")
	control := &volteControl{path: path}
	enabled := false
	var writes []string
	run := func(_ context.Context, tool string, args ...string) ([]byte, error) {
		switch tool {
		case getpropPath:
			if args[0] == "ro.build.fingerprint" {
				return []byte(volteFirmware + "\n"), nil
			}
			return []byte("ABSENT,LOADED\n"), nil
		case settingsPath:
			return []byte("9\n"), nil
		case "/system/bin/content":
			return []byte("Row: 0 _id=9, sim_id=1\n"), nil
		case "/system/bin/service":
			if args[3] != "i32" || args[4] != "9" {
				t.Fatalf("unexpected SIM argument: %v", args)
			}
			switch args[2] {
			case "223", "221":
				if enabled {
					return []byte("Result: Parcel(00000000 00000001   '........')\n"), nil
				}
				return []byte("Result: Parcel(00000000 00000000   '........')\n"), nil
			case "224":
				writes = append(writes, args[6])
				enabled = args[6] == "1"
				return []byte("Result: Parcel(00000000    '....')\n"), nil
			}
		}
		t.Fatalf("unexpected command: %s %v", tool, args)
		return nil, nil
	}

	control.restore(ctx, run)
	if data, err := control.apply(ctx, run, nil, false); err != nil || data["enabled"] != true || data["imsSMS"] != true {
		t.Fatalf("default VoLTE did not enable IMS SMS: %v %v", data, err)
	}
	control.restore(ctx, run)
	off := false
	if data, err := control.apply(ctx, run, &off, false); err != nil || data["enabled"] != false {
		t.Fatalf("could not turn off VoLTE: %v %v", data, err)
	}
	enabled = true // Simulate firmware resetting its setting during boot.
	restarted := &volteControl{path: path}
	restarted.restore(ctx, run)
	if enabled || !reflect.DeepEqual(writes, []string{"1", "0", "0"}) {
		t.Fatalf("unexpected changes to VoLTE: %v, final enabled=%t", writes, enabled)
	}
}

func TestVoLTERejectsUnverifiedFirmware(t *testing.T) {
	control := &volteControl{path: filepath.Join(t.TempDir(), "volte.json")}
	run := func(_ context.Context, tool string, args ...string) ([]byte, error) {
		if tool != getpropPath || strings.Join(args, " ") != "ro.build.fingerprint" {
			t.Fatalf("attempted to query phone service on an unverified firmware: %s %v", tool, args)
		}
		return []byte("other firmware"), nil
	}
	if _, err := control.apply(context.Background(), run, nil, false); !errors.Is(err, errVoLTEUnsupported) {
		t.Fatalf("expected an unsupported-firmware error, got %v", err)
	}
}

func TestZTEWiFiCallingChecksCurrentSlotSubscription(t *testing.T) {
	var enabled bool
	ui := webUI{zteB14: true}
	ui.command = func(_ context.Context, tool string, args ...string) ([]byte, error) {
		switch tool {
		case settingsPath:
			if !reflect.DeepEqual(args, []string{"get", "global", "airplane_mode_on"}) {
				t.Fatalf("Wi-Fi Calling tried to change the radio settings: %v", args)
			}
			return []byte("0\n"), nil
		case getpropPath:
			if args[0] == "gsm.operator.alpha" {
				return []byte(",Test operator\n"), nil
			}
			return []byte("ABSENT,LOADED\n"), nil
		case "/system/bin/content":
			if args[len(args)-1] != "sim_id=1" {
				t.Fatalf("incorrect slot query: %v", args)
			}
			return []byte("Row: 0 _id=12, sim_id=1"), nil
		case "/system/bin/service":
			if reflect.DeepEqual(args, []string{"call", "ims_ex", "5", "i32", "1"}) {
				return []byte("Result: Parcel(00000000 00000000   '........')"), nil
			}
			if args[4] != "12" {
				t.Fatalf("incorrect subscription: %v", args)
			}
			switch args[2] {
			case "213":
				if !reflect.DeepEqual(args[5:], []string{"i32", "1", "i32", "1"}) {
					t.Fatalf("incorrect IMS capability query: %v", args)
				}
				return []byte("Result: Parcel(00000000 00000000   '........')"), nil
			case "219":
				if enabled {
					return []byte("Result: Parcel(00000000 00000001   '........')"), nil
				}
				return []byte("Result: Parcel(00000000 00000000   '........')"), nil
			case "220":
				enabled = args[6] == "1"
				return []byte("Result: Parcel(00000000    '....')"), nil
			}
		case "/system/bin/cmd":
			if reflect.DeepEqual(args, []string{"wifi", "status"}) {
				return []byte("Wifi is disabled\n"), nil
			}
		}
		t.Fatalf("unexpected command: %s %v", tool, args)
		return nil, nil
	}
	ctx := context.Background()
	if _, err := ui.zteWiFiCalling(ctx, object{"slot": 1, "subscription": "9", "enabled": true}); err == nil || enabled {
		t.Fatalf("accepted a stale subscription: %v", err)
	}
	state, err := ui.zteWiFiCalling(ctx, object{"slot": 1, "subscription": "12", "enabled": true})
	if err != nil || state["enabled"] != true || state["wifiVoiceAvailable"] != false ||
		state["wifiConnected"] != false || state["state"] != "wifi-required" || stockText(state, "operator") != "" {
		t.Fatalf("Wi-Fi Calling preference and capability must be reported separately: %v, %v", state, err)
	}
	state, err = ui.zteWiFiCalling(ctx, object{"slot": 0})
	if err != nil || state["active"] != false {
		t.Fatalf("expected an inactive slot: %v, %v", state, err)
	}
}

func TestZTEWiFiCallingNeedsActualTunnelAndRegistration(t *testing.T) {
	state := object{"wifiVoiceAvailable": true, "wifiConnected": true, "tunnelAttached": false, "imsRegistered": false}
	if got := zteWFCConnectionState(state); got != "tunnel-pending" {
		t.Fatalf("voice available without a tunnel reported %q", got)
	}
	state["carrierTunnelEngineMissing"] = true
	if got := zteWFCConnectionState(state); got != "tunnel-unavailable" {
		t.Fatalf("missing firmware tunnel engine reported %q", got)
	}
	delete(state, "carrierTunnelEngineMissing")
	state["imsRegistered"], state["tunnelAttached"] = true, true
	if got := zteWFCConnectionState(state); got != "ready" {
		t.Fatalf("confirmed Wi-Fi registration reported %q", got)
	}
}

func TestZTEWiFiCallingKeepsExplicitProfileSettingsAndDefaultsOff(t *testing.T) {
	ui := webUI{simDataPath: filepath.Join(t.TempDir(), "sim-data.json")}
	run := func(context.Context, string, ...string) ([]byte, error) {
		return []byte("Row: 0 icc_id=89123456789000000001, wfc_ims_enabled=1\n" +
			"Row: 1 icc_id=89123456789000000002, wfc_ims_enabled=-1\n"), nil
	}
	policy, err := ui.loadWiFiCallingPolicies(context.Background(), run)
	if err != nil || !policy[zteSIMKey("89123456789000000001")] || policy[zteSIMKey("89123456789000000002")] ||
		policy[zteSIMKey("89123456789000000003")] {
		t.Fatalf("incorrect migrated profile settings: %v, %v", policy, err)
	}
}
