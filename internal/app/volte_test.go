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
