package app

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestIMEICommands(t *testing.T) {
	for _, command := range []string{"AT+CGSN", "AT+EGMR=?", "AT+EGMR=0,7", "AT+EGMR=0,10"} {
		if !radioQuery.MatchString(command) {
			t.Errorf("read command rejected: %s", command)
		}
	}
	ui := &webUI{}
	for _, command := range []string{`AT+EGMR=1,7,"123456789012345"`, `AT+EGMR=1,10,"123456789012345"`} {
		if !radioIMEIWrite.MatchString(command) || radioQuery.MatchString(command) {
			t.Fatal("write command was not classified separately")
		}
		if _, err := ui.atQuery(context.Background(), command, 1000, false); err == nil || err.Error() != "请在页面确认本次 IMEI 写入" {
			t.Fatalf("write command reached the transport without confirmation: %v", err)
		}
	}
	for _, command := range []string{`AT+EGMR=1,8,"123456789012345"`, `AT+EGMR=1,7,"1234567"`, `AT+EGMR=1,7,"123456789012345";AT`} {
		if radioIMEIWrite.MatchString(command) {
			t.Errorf("invalid write command accepted: %s", command)
		}
	}
}

func TestBatteryAlertsThresholdsAndDeduplication(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request map[string]string
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		if r.URL.Path != "/push" || request["group"] != "ZTE-U30Air-Tool 电量" ||
			!strings.Contains(request["body"], "电池温度") || !strings.Contains(request["body"], "电压") {
			t.Errorf("incomplete battery push: %v", request)
		}
		calls.Add(1)
		writeJSON(w, http.StatusOK, object{"code": 200})
	}))
	defer server.Close()

	a := &app{client: server.Client(), dir: t.TempDir(), config: settings{
		Server: server.URL, Key: "fixture", Device: "测试设备", Battery: defaultBatteryPolicy,
	}}
	var state batteryCheckpoint
	check := func(level float64, pushes int32) {
		t.Helper()
		var err error
		state, err = a.batteryCycle(object{"percent": level, "mv": 4050.0, "celsius": 27.8}, a.config, state)
		if err != nil || calls.Load() != pushes {
			t.Fatalf("%.0f%%: %d pushes, expected %d, err=%v", level, calls.Load(), pushes, err)
		}
	}
	check(19, 0)
	if err := a.saveBatteryPolicy(object{"enabled": true, "low": 20, "high": 100}); err != nil {
		t.Fatal(err)
	}
	if a.config.Enabled {
		t.Fatal("battery alert enabled SMS forwarding")
	}
	check(20, 0)
	check(19, 1)
	check(18, 1)
	check(20, 1)
	check(19, 2)
	check(100, 3)
	check(100, 3)
	if err := a.saveBatteryPolicy(object{"enabled": true, "low": 20, "high": 80}); err != nil {
		t.Fatal(err)
	}
	check(79, 3)
	check(80, 4)
	if err := a.saveBatteryPolicy(object{"enabled": true, "low": 95, "high": 80}); err == nil {
		t.Fatal("invalid thresholds accepted")
	}
}

func TestWiFiChannelMatchesSelectedBand(t *testing.T) {
	for _, check := range []struct {
		band, channel int
		ok            bool
	}{{1, 0, true}, {1, 13, true}, {1, 36, false}, {2, 0, true}, {2, 149, true}, {2, 13, false}, {2, 165, false}} {
		if got := validWiFiChannel(object{"band": check.band, "channel": check.channel}); got != check.ok {
			t.Errorf("band %d channel %d: %v", check.band, check.channel, got)
		}
	}
}

func TestQoSPresetsAreReadOnly(t *testing.T) {
	for _, command := range []string{"AT+CGEQOSRDP", "AT+CGEQOSRDP=1", "AT+C5GQOSRDP=?", "AT+C5GREG?"} {
		if !radioQuery.MatchString(command) {
			t.Errorf("read-only preset rejected: %s", command)
		}
	}
	for _, command := range []string{"AT+C5GQOS=1,9", "AT+CGDCONT=1", "AT+CSQ;AT+CFUN=0"} {
		if radioQuery.MatchString(command) {
			t.Errorf("write command allowed: %s", command)
		}
	}
}

func TestMediaTekQoSResponse(t *testing.T) {
	rows := parseATQoS("+C5GEQOSRDP: 1,9,,,,,2000000,200000\n+C5GEQOSRDP: 2,5,,,,,30000,30000\nOK")
	if len(rows) != 2 || rows[0]["kind"] != "5QI" || rows[0]["context"] != "1" || rows[0]["value"] != 9 || rows[1]["value"] != 5 {
		t.Fatalf("unexpected QoS response: %v", rows)
	}
}

func TestInternetQoSUsesActiveAPN(t *testing.T) {
	qos := parseATQoS("+C5GQOSRDP:11,5,0,0,0,0,314000,104000,0\r\n" +
		"+C5GQOSRDP:1,9,0,0,0,0,4000000,4000000,0\r\nOK")
	if len(qos) != 2 {
		t.Fatalf("unexpected modem response: %v", qos)
	}
	qos[0]["apn"], qos[1]["apn"] = "ims", "ctiot"
	got := internetQoS(object{"c_apn": "CTIOT", "5qi": "5"}, qos, "NR")
	if got["value"] != 9 || got["ambrDownKbps"] != uint64(4_000_000) || got["ambrUpKbps"] != uint64(4_000_000) {
		t.Fatalf("incorrect Internet QoS: %v", got)
	}
	if otherAPN := internetQoS(object{"c_apn": "new-internet"}, qos, "NR"); otherAPN != nil {
		t.Fatalf("old QoS was reported for a different APN: %v", otherAPN)
	}
	got = internetQoS(object{"c_apn": "ctiot", "qci": "8"}, qos, "LTE")
	if got["kind"] != "QCI" || got["value"] != 8 || got["ambrDownKbps"] != nil {
		t.Fatalf("invalid fallback from NR to LTE: %v", got)
	}
}

func TestQoSBitRatesPreserveDirectionAndIgnoreUnknownValues(t *testing.T) {
	qos := parseATQoS("+CGEQOSRDP:3,8,0,0,0,0,140000,21000\n" +
		"+CGEQOSRDP:4,7,100,200,300,400,0,4294967295\n" +
		"+C5GQOSRDP:5,255\nOK")
	if len(qos) != 3 || qos[0]["kind"] != "QCI" ||
		qos[0]["ambrDownKbps"] != uint64(140000) || qos[0]["ambrUpKbps"] != uint64(21000) {
		t.Fatalf("incorrect AMBR conversion: %v", qos)
	}
	for _, bearer := range qos[1:] {
		if bearer["ambrDownKbps"] != nil || bearer["ambrUpKbps"] != nil {
			t.Fatalf("guessed an AMBR value: %v", bearer)
		}
	}
}

func TestBatteryTemperatureNoticesEscalateAndRearm(t *testing.T) {
	var titles []string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var message object
		if err := json.NewDecoder(r.Body).Decode(&message); err != nil {
			t.Error(err)
		}
		titles = append(titles, stockText(message, "title"))
		writeJSON(w, http.StatusOK, object{"code": 200})
	}))
	defer server.Close()
	a := &app{client: server.Client()}
	config := settings{Device: "U30 Air", Key: "fixture", Server: server.URL}
	policy := defaultBatteryIndicator
	policy.Enabled = false // Turning off the LED does not disable Bark.
	var current batteryCheckpoint
	for _, temp := range []float64{44, 45, 47, 50, 49, 48, 44, 43, 45} {
		next, err := a.temperatureCycle(object{"celsius": temp}, config, policy, current)
		if err != nil {
			t.Fatal(err)
		}
		current = next
	}
	if len(titles) != 3 || !strings.Contains(titles[0], "高温") || !strings.Contains(titles[1], "临界") ||
		!strings.Contains(titles[2], "高温") || current.TemperatureLastSent == 0 {
		t.Fatalf("unexpected heat alerts: %v", titles)
	}
}

func TestClientHostsFile(t *testing.T) {
	c := clientSettings{path: filepath.Join(t.TempDir(), "dhcp-hosts")}
	state := map[string]clientPreference{"02:01:02:03:04:05": {Name: "客厅设备", FixedIP: "192.168.43.50"}}
	legacy := "02:01:02:03:04:05,192.168.43.50\n# ZTE-U30Air-Tool 02:01:02:03:04:05 {\"name\":\"客厅设备\",\"fixedIP\":\"192.168.43.50\"}\n"
	if err := os.WriteFile(c.path, []byte(legacy), 0644); err != nil {
		t.Fatal(err)
	}
	if got := c.read()["02:01:02:03:04:05"]; got != state["02:01:02:03:04:05"] {
		t.Fatalf("legacy reservation lost: %+v", got)
	}
	if err := c.write(state); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(c.path)
	if err != nil || !strings.Contains(string(raw), "02:01:02:03:04:05,192.168.43.50\n") || !strings.Contains(string(raw), clientRecordPrefix) || c.read()["02:01:02:03:04:05"] != state["02:01:02:03:04:05"] {
		t.Fatalf("unexpected reservations file: %v", err)
	}
	subnet := &net.IPNet{IP: net.ParseIP("192.168.43.1"), Mask: net.CIDRMask(24, 32)}
	for ip, want := range map[string]bool{"192.168.43.0": false, "192.168.43.1": false, "192.168.43.50": true, "192.168.43.255": false, "192.168.44.50": false} {
		if got := validClientIP(netip.MustParseAddr(ip), subnet); got != want {
			t.Errorf("%s: %v", ip, got)
		}
	}
}
