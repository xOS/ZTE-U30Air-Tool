package app

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"local/zte-u30air-tool/internal/statefile"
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
				return []byte(zteVoLTEFirmware + "\n"), nil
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
			case "215", "213":
				if enabled {
					return []byte("Result: Parcel(00000000 00000001   '........')\n"), nil
				}
				return []byte("Result: Parcel(00000000 00000000   '........')\n"), nil
			case "216":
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

func TestWFCSMSWaitsWhenAllProfilesAreDisabled(t *testing.T) {
	ui := webUI{simDataPath: filepath.Join(t.TempDir(), "sim-data.json")}
	ui.stock.zte = &zteAPI{}
	probes := 0
	ui.command = func(context.Context, string, ...string) ([]byte, error) {
		probes++
		return []byte("ABSENT\n"), nil
	}
	path := ui.simDataPath + ".wfc"
	if err := statefile.SaveJSON(path, map[string]bool{"profile": false}); err != nil {
		t.Fatal(err)
	}
	if polling := ui.wfcSMS.reconcile(t.Context(), &ui); polling || probes != 0 || ui.wfcSMS.state != "off" {
		t.Fatalf("disabled Wi-Fi Calling still probes: polling=%v probes=%d state=%q", polling, probes, ui.wfcSMS.state)
	}
	if err := statefile.SaveJSON(path, map[string]bool{"profile": true}); err != nil {
		t.Fatal(err)
	}
	if polling := ui.wfcSMS.reconcile(t.Context(), &ui); !polling || probes != 1 {
		t.Fatalf("enabled Wi-Fi Calling must keep looking for its SIM: polling=%v probes=%d", polling, probes)
	}
}

func TestZTEWiFiCallingLiveSMSEvidence(t *testing.T) {
	profile := wfcSMSProfile{slot: 1, subscription: 4, key: "active-profile"}
	process := &wfcSMSProcess{profile: profile, pending: map[string]chan wfcSMSEvent{"submit-1": make(chan wfcSMSEvent, 1)}}
	ui := &webUI{wfcSMS: zteWFCSMS{profile: profile, process: process}}
	state := object{"slot": 1, "subscription": "4", "active": true, "enabled": true, "wifiConnected": true}
	now := time.Now()
	sample := func() object { return asObject(ui.withLiveWFCSMS(state)["wifiSMS"]) }
	apply := func(event wfcSMSEvent) { ui.wfcSMS.applyLiveEvent(process, event, now) }
	apply(wfcSMSEvent{Kind: "state", Attempt: 1, State: "connecting", Tunnel: true})
	if got := sample(); got["tunnel"] != true || got["registered"] != false || got["receivedAt"] != nil {
		t.Fatalf("a tunnel alone cannot verify registration or delivery: %v", got)
	}
	apply(wfcSMSEvent{Kind: "state", Attempt: 1, State: "ready", Tunnel: true})
	apply(wfcSMSEvent{Kind: "received", Attempt: 1})
	apply(wfcSMSEvent{Kind: "result", Attempt: 1, ID: "prior", State: "sent"})
	if got := sample(); got["receivedAt"] != now.UnixMilli() || got["sendState"] != "sent" || state["wifiSMS"] != nil {
		t.Fatalf("inbox evidence or accepted send missing, or cached state mutated: %v", got)
	}
	apply(wfcSMSEvent{Kind: "delivery", Attempt: 1, ID: "submit-1", State: "delivered"})
	apply(wfcSMSEvent{Kind: "result", Attempt: 1, ID: "submit-1", State: "sent"})
	if got := sample(); got["sendState"] != "delivered" {
		t.Fatalf("an early delivery receipt was overwritten by acceptance: %v", got)
	}
	apply(wfcSMSEvent{Kind: "downlink", State: "tcp-fault"})
	apply(wfcSMSEvent{Kind: "downlink", State: "keepalive-ok"})
	apply(wfcSMSEvent{Kind: "downlink", State: "refresh-succeeded"})
	if got := sample(); got["downlinkInterrupted"] != true || got["registered"] != true || got["receivedAt"] != int64(0) {
		t.Fatalf("a registration refresh masked a broken receive path: %v", got)
	}
	apply(wfcSMSEvent{Kind: "downlink", State: "tcp-connected"})
	if got := sample(); got["downlinkInterrupted"] != nil || got["receivedAt"] != int64(0) {
		t.Fatalf("a replacement connection inherited delivery evidence: %v", got)
	}
	state["wifiConnected"] = false
	if got := sample(); got != nil {
		t.Fatalf("a disconnected Wi-Fi network showed live SMS evidence: %v", got)
	}
	state["wifiConnected"], state["subscription"] = true, "5"
	if got := sample(); got != nil {
		t.Fatalf("a different subscription inherited live SMS evidence: %v", got)
	}
	state["subscription"] = "4"
	process.live.heartbeat = now.Add(-wfcSMSHeartbeatLimit - time.Second)
	if got := sample(); got["state"] != "checking" || got["registered"] != nil || got["receivedAt"] != nil {
		t.Fatalf("a stale engine still looked live: %v", got)
	}
	apply(wfcSMSEvent{Kind: "state", Attempt: 2, State: "ready", Tunnel: true})
	apply(wfcSMSEvent{Kind: "received", Attempt: 1})
	if got := sample(); got["receivedAt"] != int64(0) || got["sendState"] != "" {
		t.Fatalf("a new connection inherited the previous connection's results: %v", got)
	}
}

func TestZTEWiFiCallingPreservesCarrierRetryDeadline(t *testing.T) {
	now := time.Now()
	for _, slot := range []int{0, -1} {
		profile := wfcSMSProfile{slot: slot, key: "active-profile"}
		process := &wfcSMSProcess{profile: profile, live: wfcSMSLive{attempt: 2, heartbeat: now, tunnel: true}}
		session := zteWFCSMS{profile: profile, process: process, state: "ready"}

		session.applyLiveEvent(process, wfcSMSEvent{Kind: "state", State: "connecting", Retry: 180}, now)
		session.applyLiveEvent(process, wfcSMSEvent{Kind: "state", State: "connecting", Retry: 30}, now.Add(time.Second))
		session.applyLiveEvent(process, wfcSMSEvent{Kind: "state", State: "connecting", Retry: 600, Attempt: 1}, now)
		if want := now.Add(180 * time.Second); !session.retryAt.Equal(want) {
			t.Fatalf("slot %d: shorter or stale delay replaced the carrier deadline: got %v, want %v", slot, session.retryAt, want)
		}
		session.applyLiveEvent(process, wfcSMSEvent{Kind: "state", State: "connecting", Retry: 240}, now)
		if want := now.Add(240 * time.Second); !session.retryAt.Equal(want) {
			t.Fatalf("slot %d: longer delay was discarded: got %v, want %v", slot, session.retryAt, want)
		}
		if session.state != "ready" || !process.live.tunnel || process.live.attempt != 2 {
			t.Fatalf("slot %d: retry notice changed the live session", slot)
		}
	}
}

func TestGoWFCAuthenticationUsesLogicalChannelAndPreservesAUTS(t *testing.T) {
	commands := []string{
		`AT+CCHO="A0000000871002"`,
		`AT+CGLA=1,78,"018800812210` + strings.Repeat("00", 16) + "10" + strings.Repeat("00", 16) + `"`,
		`AT+CGLA=1,10,"01C0000010"`,
		"AT+CCHC=1",
	}
	replies := []string{"+CCHO: 1\r\nOK", `+CGLA: 4,"6110"` + "\r\nOK",
		`+CGLA: 36,"DC0E` + strings.Repeat("A5", 14) + `9000"` + "\r\nOK", "OK"}
	count := 0
	send := func(_ context.Context, command string) (string, error) {
		if count >= len(commands) || command != commands[count] {
			t.Fatalf("unexpected APDU command %q at step %d", command, count)
		}
		result := replies[count]
		count++
		return result, nil
	}
	result := wfcCardAKA(t.Context(), send, "A0000000871002", make([]byte, 32))
	if count != len(commands) || len(result) != 4 || result[0] != "" || result[3] != strings.Repeat("\xa5", 14) {
		t.Fatalf("AKA resynchronization evidence lost: %v after %d steps", result, count)
	}
}

func TestZTEESIMRequiresFreshModemAndAndroidProfile(t *testing.T) {
	const target = "8912345678900000001"
	const previous = "8912345678900000002"
	for _, tc := range []struct {
		name, state, android, modem string
		matched, locked             bool
	}{
		{"same profile", "LOADED", target, target, true, false},
		{"modem adds BCD padding", "LOADED", target, target + "F", true, false},
		{"stale Android subscription", "LOADED", previous, target, false, false},
		{"stale modem", "READY", target, previous, false, false},
		{"missing SIM", "ABSENT", target, target, false, false},
		{"SIM PIN required", "PIN_REQUIRED", "", target, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := func(_ context.Context, tool string, args ...string) ([]byte, error) {
				switch tool {
				case getpropPath:
					return []byte(tc.state + ",ABSENT\n"), nil
				case "/system/bin/content":
					return fmt.Appendf(nil, "Row: 0 icc_id=%s", tc.android), nil
				case "/system/bin/service":
					if args[len(args)-1] != "sendAt 0 AT+CCID" {
						t.Fatalf("unexpected modem command: %v", args)
					}
					answer := "+CCID: \"" + tc.modem + "\"\r\nOK"
					parcel := fmt.Appendf(nil, "Result: Parcel(00000000 %08x", len(answer))
					for i := 0; i < len(answer); i += 2 {
						word := uint32(answer[i])
						if i+1 < len(answer) {
							word |= uint32(answer[i+1]) << 16
						}
						parcel = fmt.Appendf(parcel, " %08x", word)
					}
					return append(parcel, ')'), nil
				}
				return nil, fmt.Errorf("unexpected tool %s", tool)
			}
			matched, locked := zteESIMSubscriptionMatches(context.Background(), run, 0, target)
			if matched != tc.matched || locked != tc.locked {
				t.Fatalf("matched=%t locked=%t, want %t %t", matched, locked, tc.matched, tc.locked)
			}
		})
	}
}

func TestZTEESIMRestoresDefaultSIMSelection(t *testing.T) {
	settings := map[string]string{"multi_sim_data_call": "2", "multi_sim_voice_call": "2", "multi_sim_sms": "2"}
	run := func(_ context.Context, tool string, args ...string) ([]byte, error) {
		switch tool {
		case settingsPath:
			return []byte(settings[args[2]]), nil
		case "/system/bin/service":
			if args[1] != "isub" {
				t.Fatalf("unexpected Binder service: %v", args)
			}
			for _, pref := range zteESIMDefaultSettings {
				if args[2] == pref.transaction {
					settings[pref.setting] = args[4]
					return []byte("Result: Parcel(00000000    '....')"), nil
				}
			}
		}
		return nil, fmt.Errorf("unexpected command: %s %v", tool, args)
	}
	if err := restoreZTEESIMDefaults(context.Background(), run, "11", "15", [3]string{"11", "-1", "2"}); err != nil {
		t.Fatal(err)
	}
	if settings["multi_sim_data_call"] != "15" || settings["multi_sim_voice_call"] != "-1" || settings["multi_sim_sms"] != "2" {
		t.Fatalf("selected slot or independent defaults were not restored: %#v", settings)
	}
}

func TestZTEESIMRecoveryTracksOnlyManagedSlots(t *testing.T) {
	ui := &webUI{simDataPath: filepath.Join(t.TempDir(), "sim-data.json")}
	if err := ui.rememberZTEESIM(0, true); err != nil {
		t.Fatal(err)
	}
	if err := ui.rememberZTEESIM(1, true); err != nil {
		t.Fatal(err)
	}
	if err := ui.rememberZTEESIM(0, false); err != nil {
		t.Fatal(err)
	}
	var slots [2]bool
	if err := statefile.ReadJSON(ui.simDataPath+".esim-slots", &slots); err != nil || slots != [2]bool{false, true} {
		t.Fatalf("managed slots = %v, %v", slots, err)
	}
	for _, state := range []string{"READY", "LOADED", "PIN_REQUIRED", "PUK_REQUIRED", "UNKNOWN", ""} {
		if zteESIMMissing(state) {
			t.Fatalf("automatic recovery should not treat %q as missing", state)
		}
	}
}

func TestNativeWFCAutoReportsTheActualExtensionRoute(t *testing.T) {
	profile := wfcSMSProfile{slot: 0, subscription: 7, key: "active", underlay: "external"}
	u := webUI{wfcSMS: zteWFCSMS{profile: profile, state: "ready", underlay: "external",
		process: &wfcSMSProcess{profile: profile, live: wfcSMSLive{heartbeat: time.Now(), tunnel: true}}}}
	state := object{"slot": 0, "subscription": "7", "active": true, "enabled": true, "underlay": "auto", "wifiConnected": false}
	got := u.withLiveWFCSMS(state)
	if got["underlay"] != "auto" || got["activeUnderlay"] != "external" ||
		got["underlayAvailable"] != true || got["state"] != "ready" || nested(got, "wifiSMS.registered") != true {
		t.Fatalf("the extension was masked by the inactive Wi-Fi link: %+v", got)
	}
	state["underlay"] = "wifi"
	if got := u.withLiveWFCSMS(state); got["activeUnderlay"] != nil || got["wifiSMS"] != nil {
		t.Fatalf("the old extension session leaked into a new explicit Wi-Fi choice: %+v", got)
	}
}
