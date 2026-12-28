package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestZTEInformationHardwareVersion(t *testing.T) {
	var cards []struct {
		ID      string     `json:"id"`
		Display [][]string `json:"display"`
	}
	if err := json.Unmarshal(advancedJSON, &cards); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range cards {
		if c.ID != "information" {
			continue
		}
		for _, pair := range c.Display {
			if pair[0] == "base.hardware_version" && pair[1] == "硬件版本" {
				found = true
			}
		}
	}
	wasm, err := os.ReadFile("../../module/web/pkg/zte_ui_bg.wasm")
	if err != nil {
		t.Fatal(err)
	}
	if !found || !bytes.Contains(wasm, []byte(`"base.hardware_version"`)) || !bytes.Contains(wasm, []byte("硬件版本")) {
		t.Fatal("hardware version missing in device information")
	}
	for _, version := range []string{"ZTE-B14", ""} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("cmd") == zteIdentityFields {
				_ = json.NewEncoder(w).Encode(object{"cr_version": "B14", "hardware_version": version})
				return
			}
			fmt.Fprint(w, "{}")
		}))
		z := &zteAPI{base: server.URL, client: server.Client(), cookie: []*http.Cookie{{Name: "zte", Value: "test"}}, proof: sha256.Sum256([]byte("test")), until: time.Now().Add(time.Minute)}
		ui := webUI{stock: stockAPI{zte: z}, command: func(_ context.Context, cmd string, args ...string) ([]byte, error) {
			if version != "" || cmd != getpropPath || strings.Join(args, " ") != "ro.vendor.build.hardware_version" {
				t.Errorf("unexpected command %s %v", cmd, args)
			}
			return []byte("m6gA\n"), nil
		}}
		view, err := ui.advanced(t.Context(), "test", "系统工具")
		server.Close()
		want := version
		if want == "" {
			want = "m6gA"
		}
		if err != nil || nested(view, "information.base.hardware_version") != want {
			t.Errorf("version %q: %v %v", version, nested(view, "information.base.hardware_version"), err)
		}
	}
}

func TestZTESambaListener(t *testing.T) {
	for _, tc := range []struct {
		output           string
		err              error
		listening, known bool
	}{
		{`LISTEN 0 50 *:445 *:* users:(("smbd",pid=42,fd=5))`, nil, true, true},
		{`LISTEN 0 50 *:445 *:* users:(("other",pid=42,fd=5))`, nil, false, true},
		{"LISTEN 0 50 *:445 *:*", nil, false, false},
		{"", nil, false, true}, {"", errors.New("unavailable"), false, false},
	} {
		listening, known := zteSambaListening(t.Context(), func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name != "/system/bin/ss" || strings.Join(args, " ") != "-H -lntp sport = :445" {
				t.Fatal(name, args)
			}
			return []byte(tc.output), tc.err
		})
		if listening != tc.listening || known != tc.known {
			t.Errorf("%q: %t %t", tc.output, listening, known)
		}
	}
}

func TestZTEFileSharing(t *testing.T) {
	var enabled, ignore atomic.Bool
	var writes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Error(err)
			return
		}
		if cookie, err := r.Cookie("zte"); err != nil || cookie.Value != "test" {
			t.Error("missing session")
		}
		switch r.Form.Get("cmd") {
		case "samba_switch":
			_ = json.NewEncoder(w).Encode(object{"samba_switch": toggleValue(enabled.Load())})
		case "lan_ipaddr":
			fmt.Fprint(w, `{"lan_ipaddr":"192.168.77.1"}`)
		case "wa_inner_version,cr_version":
			fmt.Fprint(w, `{"wa_inner_version":"web","cr_version":"device"}`)
		case "RD":
			fmt.Fprint(w, `{"RD":"nonce"}`)
		default:
			if r.Method != "POST" || r.Form.Get("goformId") != "SAMBA_SETTING" || r.Form.Get("AD") != zteHash(zteHash("webdevice")+"nonce") {
				t.Error("wrong factory operation")
			}
			writes.Add(1)
			if !ignore.Load() {
				enabled.Store(r.Form.Get("samba_switch") == "1")
			}
			fmt.Fprint(w, `{"result":"success"}`)
		}
	}))
	defer server.Close()
	z := &zteAPI{base: server.URL, client: server.Client(), cookie: []*http.Cookie{{Name: "zte", Value: "test"}}, proof: sha256.Sum256([]byte("test")), until: time.Now().Add(time.Minute)}
	run := func(context.Context, string, ...string) ([]byte, error) { return nil, nil }
	for _, input := range []object{{"action": "save", "enabled": true}, {"action": "save", "enabled": "1", "confirmed": true}, {"action": "invalid"}} {
		if _, err := z.fileSharing(t.Context(), "test", input, run); err == nil {
			t.Error("invalid input accepted")
		}
	}
	status, err := z.fileSharing(t.Context(), "test", nil, run)
	if err != nil || status["enabled"] != false || status["host"] != "192.168.77.1" || writes.Load() != 0 {
		t.Fatal(status, err)
	}
	for _, on := range []bool{true, true, false} {
		result, err := z.fileSharing(t.Context(), "test", object{"action": "save", "confirmed": true, "enabled": on}, run)
		if err != nil || result["enabled"] != on || result["listening"] != false {
			t.Fatal(result, err)
		}
	}
	if writes.Load() != 2 {
		t.Fatal("idempotent request sent an extra write")
	}
	ignore.Store(true)
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	if _, err := z.fileSharing(ctx, "test", object{"action": "save", "confirmed": true, "enabled": true}, run); err == nil || writes.Load() != 3 {
		t.Fatal("missing readback check", err)
	}
}
