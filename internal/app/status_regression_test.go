package app

import (
	"testing"

	"local/zte-u30air-tool/internal/jsonvalue"
)

func TestCellularStatusUsesFactoryLinkAndMode(t *testing.T) {
	for _, test := range []struct {
		raw     object
		state   string
		network string
	}{
		{object{"internet_conn": "0", "mode_info": "NR SA| old reading"}, "disconnected", ""},
		{object{"internet_conn": 2}, "connected", "4G"},
		{object{"internet_conn": "3", "mode_info": "NR SA| ssrsrp:-79"}, "connected", "5G SA"},
		{object{"internet_conn": "3", "mode_info": "NR NSA | data"}, "connected", "5G NSA"},
		{object{"internet_conn": "4"}, "wifi", ""},
		{object{"airplane_state": "1", "internet_conn": "3"}, "airplane", ""},
		{object{}, "", ""},
	} {
		state := cellularStatus(test.raw)
		if jsonvalue.Text(state["state"]) != test.state || jsonvalue.Text(state["network"]) != test.network {
			t.Errorf("incorrect cellular status for %v: %v", test.raw, state)
		}
	}
}

func TestHotspotStatusUsesActiveChannelAndPreservesSSID(t *testing.T) {
	status := parseHotspotStatus("state=ENABLED\r\nfreq=5745\nchannel=149\nssid[0]=测试设备=WiFi \nieee80211ax=1\nieee80211n=1\nieee80211ac=1\n")
	if status["state"] != "ENABLED" || status["freq"] != 5745 || status["channel"] != 149 ||
		status["ssid"] != "测试设备=WiFi " || status["standard"] != "Wi-Fi 6" {
		t.Fatalf("incorrect active Wi-Fi status: %v", status)
	}
	if disabled := parseHotspotStatus("state=DISABLED\nfreq=0\n"); disabled["state"] != "DISABLED" || disabled["freq"] != nil {
		t.Fatalf("disabled Wi-Fi should not report a frequency: %v", disabled)
	}
}

func TestHotspotSecurityDistinguishesActiveEncryptionModes(t *testing.T) {
	const header = "bssid=02:12:34:56:78:9a\nssid=测试设备\n"
	for _, test := range []struct{ config, want string }{
		{header + "wpa=2\nkey_mgmt=WPA-PSK SAE\npassphrase=ignored\n", "WPA2/WPA3"},
		{header + "wpa=2\nkey_mgmt=WPA-PSK\n", "WPA2"},
		{header + "wpa=2\nkey_mgmt=SAE\n", "WPA3"},
		{header + "wpa=3\nkey_mgmt=WPA-PSK\n", "WPA/WPA2"},
		{header + "wpa=2\nkey_mgmt=OWE\n", "OWE"},
		{header, "开放"},
		{"FAIL\n", ""},
	} {
		if got := hotspotSecurity(test.config); got != test.want {
			t.Errorf("hotspot security = %q, want %q", got, test.want)
		}
	}
}

func TestTrafficQuotaUsesOnlyActiveLimits(t *testing.T) {
	status := trafficUsage(object{
		"used_flow_today":        "1911",
		"used_flow_cur":          "512",
		"used_flow":              "2222",
		"used_flow_all":          "4022",
		"traffic_cal_start":      1706400789005,
		"daily_package_enable":   "0",
		"daily_package":          "1024",
		"monthly_package_enable": "1",
		"monthly_package":        "4194304",
	})
	if nested(status, "daily.usedMB") != 1911.0 || nested(status, "daily.unlimited") != true ||
		nested(status, "daily.limitMB") != nil || nested(status, "monthly.usedMB") != 2222.0 ||
		nested(status, "monthly.limitMB") != 4194304.0 ||
		status["totalMB"] != 4022.0 || status["startedAt"] != int64(1706400789005) {
		t.Fatalf("unexpected traffic usage data: %v", status)
	}
}

func TestTrafficDoesNotUseLegacyOrSentinelCountersForCalendarUsage(t *testing.T) {
	status := trafficUsage(object{
		"used_flow_cur":          "320",
		"used_flow_today":        "2147483647",
		"used_flow_all":          "-1",
		"monthly_package_enable": "1",
		"monthly_package":        "0",
	})
	if nested(status, "monthly.usedMB") != nil || nested(status, "daily.usedMB") != nil ||
		nested(status, "monthly.limitMB") != nil || status["totalMB"] != nil {
		t.Fatalf("invalid or differently scoped counters were shown as calendar usage: %v", status)
	}
}

func TestConnectionDetailsUsesTheActiveHotspotBand(t *testing.T) {
	for _, tt := range []struct {
		wifi object
		want int
	}{
		{object{"freq": 5745, "state": "ENABLED"}, 2},
		{object{"freq": 2412, "state": "ENABLED"}, 1},
		{object{"freq": 5745, "state": "DISABLED"}, 0},
		{object{"state": "ENABLED"}, 0},
	} {
		raw := object{"band": "78", "wifi_hz": 3 - tt.want}
		updateZTEDashboardBand(raw, tt.wifi)
		view := dashboard(raw, object{})
		if stockInt(view, "wifi_hz") != tt.want || nested(view, "wifi.band") != tt.want || view["band"] != "78" {
			t.Fatalf("inconsistent Wi-Fi and cellular bands for %v: %v", tt.wifi, view)
		}
	}
}

func TestDashboardBatteryDistinguishesChargingAndPower(t *testing.T) {
	for _, test := range []struct {
		state    string
		charging bool
	}{
		{"Charging", true},
		{"Full", false},
		{"Discharging", false},
		{"Not charging", false},
	} {
		view := dashboard(object{"e_q": 42, "charge_state": "1"}, object{
			"percent": 100.0, "state": test.state, "power": []string{"usb"},
		})
		if nested(view, "battery.charging") != test.charging ||
			nested(view, "battery.state") != test.state || view["e_q"] != 100.0 {
			t.Errorf("incorrect state for %s: %v", test.state, view["battery"])
		}
	}
}

func TestReconcileAuthorizedHotspotStations(t *testing.T) {
	const phone = "42:6c:e1:9e:18:ef"
	const watch = "fa:aa:dd:73:81:27"
	const unknown = "5a:79:a1:d0:ab:44"
	report := phone + "\nflags=[AUTH][ASSOC][AUTHORIZED]\n" + watch +
		"\nflags=[AUTH][ASSOC]\n" + unknown + "\nflags=[AUTH][ASSOC][AUTHORIZED]\n"
	history := []any{object{"name": "Phone", "mac": phone}, object{"name": "Watch", "mac": watch}}
	current := []any{object{"name": "Watch", "mac": watch, "iface": hotspotAP}}
	online, offline := reconcileStations(current, history, authorizedStations(report), map[string]string{
		phone: "192.168.43.52", watch: "192.168.43.156",
	})
	if len(online) != 2 || len(offline) != 1 || asObject(online[0])["name"] != "Phone" ||
		asObject(online[0])["ipv4"] != "192.168.43.52" || asObject(online[1])["ipv4"] != "" ||
		asObject(offline[0])["mac"] != watch {
		t.Fatalf("inconsistent device lists: %v / %v", online, offline)
	}
}

func TestHotspotStatusDecodesEscapedSSIDBytes(t *testing.T) {
	for _, test := range []struct{ value, want string }{
		{`\xe5\x96\xb5\xe5\x96\xb5`, "喵喵"},
		{`WiFi=\\"\x41 `, "WiFi=\\\"A "},
		{`WiFi\\x41`, `WiFi\x41`},
		{`Wifi\xc3\xzz`, `Wifi\xc3\xzz`},
	} {
		status := parseHotspotStatus("state=ENABLED\nssid[0]=" + test.value + "\n")
		if status["ssid"] != test.want {
			t.Errorf("SSID for %q = %q; want %q", test.value, status["ssid"], test.want)
		}
	}
}
