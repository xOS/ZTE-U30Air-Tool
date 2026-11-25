package app

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestZTEHangupConfirmsIdleAfterModemAction(t *testing.T) {
	parcel := func(answer string) []byte {
		var b strings.Builder
		fmt.Fprintf(&b, "Result: Parcel(00000000 %08x", len(answer))
		if len(answer)%2 != 0 {
			answer += "\x00"
		}
		for index := 0; index < len(answer); index += 2 {
			fmt.Fprintf(&b, " %08x", uint32(answer[index])|uint32(answer[index+1])<<16)
		}
		b.WriteByte(')')
		return []byte(b.String())
	}
	active, hangups := true, 0
	ui := webUI{stock: stockAPI{zte: &zteAPI{}}, command: func(_ context.Context, cmd string, args ...string) ([]byte, error) {
		if cmd == "/system/bin/dumpsys" && args[len(args)-1] == "telecom" {
			return []byte("CallsManager:\n  mCalls:\n  mCallAudioManager:\n"), nil
		}
		if cmd == "/system/bin/dumpsys" && !active {
			return []byte("last known state:\nPhone Id=0\nmCallState=0\nmPreciseCallState=Ringing call state: 0, Foreground call state: 8, Background call state: 0\nlocal logs:\n"), nil
		}
		if cmd == "/system/bin/service" {
			switch args[len(args)-1] {
			case "sendAt 0 AT+CLCC":
				if active {
					return parcel("+CLCC: 1,0,0,0,0\r\nOK"), nil
				}
				return parcel("OK"), nil
			case "sendAt 0 ATH":
				active, hangups = false, hangups+1
				return parcel("OK"), nil
			}
		}
		return nil, fmt.Errorf("unexpected call command: %s %v", cmd, args)
	}}
	result, err := ui.hangUpZTEPhone(t.Context(), false)
	if err != nil || hangups != 1 || result["ended"] != true || result["state"] != "idle" {
		t.Fatalf("hangup was not confirmed by the modem and Android: %v (%v), sends=%d", result, err, hangups)
	}
}

func TestDialNumber(t *testing.T) {
	for _, tc := range []struct{ input, region, want string }{
		{"(020) 7946-0123", "GB", "+442079460123"},
		{"02 1234 5678", "IT", "+390212345678"},
		{"010-5555-0123", "CN", "+861055550123"},
		{"+1 (202) 555-0123", "CN", "+12025550123"},
		{"10086", "", "10086"},
		{"12;kill", "CN", ""},
		{"*123#", "", ""},
		{"0123456789", "ZZ", ""},
		{"+0012345678", "CN", ""},
	} {
		got, err := dialNumber(object{"number": tc.input, "region": tc.region})
		if got != tc.want || (err != nil) != (tc.want == "") {
			t.Errorf("dialNumber(%q, %q) = %q, %v; want %q", tc.input, tc.region, got, err, tc.want)
		}
	}
}

func TestPhoneRegionsDefaultsToSIM(t *testing.T) {
	data := phoneRegions(t.Context(), func(_ context.Context, command string, args ...string) ([]byte, error) {
		if command != getpropPath || !slices.Equal(args, []string{"gsm.sim.operator.iso-country"}) {
			return nil, fmt.Errorf("unexpected region probe")
		}
		return []byte("cn,\n"), nil
	})
	regions := data["regions"].([]dialRegion)
	if data["preferred"] != "CN" || len(regions) < 200 ||
		!slices.Contains(regions, dialRegion{ISO: "CN", Code: 86}) ||
		!slices.Contains(regions, dialRegion{ISO: "GB", Code: 44}) {
		t.Fatal("SIM region or international calling codes unavailable")
	}
}

func TestParsePhoneState(t *testing.T) {
	for _, tc := range []struct {
		generic, ring, foreground, background int
		want                                  string
	}{
		{0, 0, 0, -1, "idle"},
		{2, 0, 3, 0, "dialing"},
		{2, 0, 4, 0, "alerting"},
		{2, 0, 1, 2, "active"},
		{2, 0, 0, 2, "held"},
		{1, 5, 0, 0, "incoming"},
		{2, 0, -1, -1, "offhook"},
		{2, 0, 8, 0, "ending"},
	} {
		dump := fmt.Sprintf("last known state:\nPhone Id=0\nmCallState=%d\n"+
			"mPreciseCallState=Ringing call state: %d, Foreground call state: %d, Background call state: %d\n"+
			"local logs:\nmCallState=1\n", tc.generic, tc.ring, tc.foreground, tc.background)
		if got, ok := parsePhoneState(dump); !ok || got != tc.want {
			t.Errorf("parsePhoneState(%q) = %q, %v; want %q", dump, got, ok, tc.want)
		}
	}
}

func TestHangUpPhone(t *testing.T) {
	for _, entry := range []struct {
		result string
		ended  bool
		valid  bool
	}{
		{"Result: Parcel(00000000 00000001   '........')", true, true},
		{"Result: Parcel(00000000 00000000   '........')", false, true},
		{"Result: Parcel(fffffffa 00000000   '........')", false, false},
	} {
		run := func(_ context.Context, command string, args ...string) ([]byte, error) {
			want := []string{"call", "telecom", "31", "s16", "com.android.shell"}
			if command != "/system/bin/service" || !slices.Equal(args, want) {
				t.Fatalf("unexpected hang-up command: %s %v", command, args)
			}
			return []byte(entry.result), nil
		}
		result, err := hangUpPhone(t.Context(), run)
		if (err == nil) != entry.valid || entry.valid && result["ended"] != entry.ended {
			t.Fatalf("unexpected hanger result: %v, %v", result, err)
		}
	}
}
