package app

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf16"

	"local/zte-u30air-tool/internal/statefile"
)

func TestZTEStandbyResumesSavedTimeoutAfterServiceRestart(t *testing.T) {
	parcel := []uint32{0, 1}
	class := append(utf16.Encode([]rune("android.net.wifi.WifiSsid")), 0)
	parcel = append(parcel, uint32(len(class)-1))
	for i := 0; i < len(class); i += 2 {
		parcel = append(parcel, uint32(class[i])|uint32(class[i+1])<<16)
	}
	parcel = append(parcel, 4, 0x496d6f48, ^uint32(0), ^uint32(0), 0, 1, 2, 149, 0, 12, 1, 3600000, 0, 0, 0)
	original := slices.Clone(parcel)
	reply := func(values []uint32) []byte {
		var result strings.Builder
		result.WriteString("Result: Parcel(")
		for _, word := range values {
			fmt.Fprintf(&result, "%08x ", word)
		}
		result.WriteByte(')')
		return []byte(result.String())
	}
	run := func(_ context.Context, _ string, args ...string) ([]byte, error) {
		if args[2] == "76" {
			return reply(parcel), nil
		}
		if args[2] != "78" || !slices.Equal(args[len(args)-2:], []string{"s16", "com.android.shell"}) {
			t.Fatalf("unexpected Wi-Fi command %v", args[:3])
		}
		for i := 3; i < len(args)-2; i += 2 {
			value, err := strconv.ParseInt(args[i+1], 10, 32)
			if err != nil || args[i] != "i32" {
				t.Fatal("invalid parcel encoding")
			}
			parcel[1+(i-3)/2] = uint32(value)
		}
		return reply([]uint32{0, 1}), nil
	}
	path := filepath.Join(t.TempDir(), "standby.json")
	control := &zteStandbyControl{path: path, run: run}
	if err := control.apply(t.Context(), true, nil); err != nil {
		t.Fatal(err)
	}
	offset, effective, ok := zteB14Timeout(parcel)
	if !ok || effective.Enabled || effective.Millis != 3600000 || !control.applied {
		t.Fatalf("timeout while on external power: %+v", effective)
	}
	preference := zteHotspotTimeout{Enabled: true, Millis: 1200000}
	if err := control.apply(t.Context(), true, &preference); err != nil {
		t.Fatal(err)
	}
	restarted := &zteStandbyControl{path: path, run: run}
	if err := statefile.ReadJSON(path, &restarted.resume); err != nil || restarted.resume == nil || *restarted.resume != preference {
		t.Fatal("saved preference did not survive restart")
	}
	if err := restarted.apply(t.Context(), false, nil); err != nil {
		t.Fatal(err)
	}
	original[offset+1] = uint32(preference.Millis)
	if !slices.Equal(original, parcel) || restarted.resume != nil || restarted.applied {
		t.Fatal("timeout was not restored, or unrelated parcel fields changed")
	}
}

func TestActiveAndroidInternetAPNSkipsIMS(t *testing.T) {
	const dump = "NetworkAgentInfo{ ni{MOBILE[NR] CONNECTED extra: ims} nc{[ Transports: CELLULAR Capabilities: IMS&TRUSTED ]} }\n" +
		"NetworkAgentInfo{ ni{MOBILE[NR] CONNECTED extra: ctiot} nc{[ Transports: CELLULAR Capabilities: SUPL&INTERNET&TRUSTED ]} }"
	if got := activeAndroidInternetAPN(dump); got != "ctiot" {
		t.Fatalf("APN = %q", got)
	}
}
