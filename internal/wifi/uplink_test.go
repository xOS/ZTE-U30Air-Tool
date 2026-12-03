package wifi

import (
	"reflect"
	"testing"
)

func TestWifiUplinkStatus(t *testing.T) {
	got := wifiInfo("Wifi is enabled\nWifi is connected to \"测试网络\"\n" +
		"WifiInfo: SSID: \"测试网络\", IP: /192.168.7.5, RSSI: -61, Link speed: 433Mbps, Frequency: 5180MHz, Net ID: 19, Metered hint: false\n" +
		"WifiInfo: SSID: <unknown ssid>, Net ID: -1, Metered hint: false\n")
	want := map[string]any{"enabled": true, "connected": true, "ssid": "测试网络", "ip": "192.168.7.5",
		"rssi": -61, "linkSpeed": 433, "frequency": 5180, "networkID": "19"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("status = %#v, want %#v", got, want)
	}
}

func TestWifiUplinkDoesNotExposeStaleDetailsWhenDisconnected(t *testing.T) {
	for _, output := range []string{
		"Wifi is disabled\nWifi is connected to \"Old AP\"\nWifiInfo: RSSI: -60, Frequency: 5180MHz",
		"Wifi is enabled\nWifi is not connected\nWifiInfo: RSSI: -60, Frequency: 5180MHz, Net ID: 19, Metered hint: false",
	} {
		state := wifiInfo(output)
		if state["connected"] != false || state["ssid"] != nil || state["frequency"] != nil || state["rssi"] != nil || state["networkID"] != nil {
			t.Fatalf("stale connection state: %v", state)
		}
	}
	state := wifiInfo("Wifi is enabled\n")
	if state["connected"] != nil {
		t.Fatalf("missing association status should remain unknown: %v", state)
	}
}

func TestSavedWiFiPassphraseMatchesWPA3TransitionNetwork(t *testing.T) {
	data := []byte(`<WifiConfigStoreData><NetworkList><Network><WifiConfiguration>
<string name="ConfigKey">"Test &amp; Lab"WPA_PSK</string>
<string name="SSID">"Test &amp; Lab"</string>
<string name="PreSharedKey">"example-password"</string>
<SecurityParamsList><SecurityParams><int name="SecurityType" value="4"/></SecurityParams></SecurityParamsList>
</WifiConfiguration></Network></NetworkList></WifiConfigStoreData>`)
	if key := savedWiFiPassphrase(data, "Test & Lab", "wpa3"); key != "example-password" {
		t.Fatal("could not read the connected WPA3 transition credential")
	}
	if key := savedWiFiPassphrase(data, "Another network", "wpa3"); key != "" {
		t.Fatal("a request for another SSID exposed the saved credential")
	}
}

func TestWifiUplinkScan(t *testing.T) {
	got := wifiNetworks(`BSSID              Frequency      RSSI           Age(sec)     SSID                                 Flags
5c:00:00:00:00:01       2412       -72            0.123        家里 Wi-Fi                       [WPA2-PSK-CCMP][ESS]
5c:00:00:00:00:02       5745       -43            0.123        家里 Wi-Fi                       [WPA2-PSK-CCMP][RSN-PSK+SAE-CCMP][ESS]
5c:00:00:00:00:03       2462       -81            0.123        Guest                            [ESS]
5c:00:00:00:00:04       5180       -65            0.123        WPA3 Only                        [RSN-SAE-CCMP][ESS]
5c:00:00:00:00:05       2432       -98            0.123        Office                           [WPA2-EAP-CCMP][ESS]
5c:00:00:00:00:06       5785       -91            0.123                                         [ESS]`)
	want := []availableWifi{
		{SSID: "家里 Wi-Fi", Security: "wpa2", Frequency: 5745, RSSI: -43},
		{SSID: "WPA3 Only", Security: "wpa3", Frequency: 5180, RSSI: -65},
		{SSID: "Guest", Security: "open", Frequency: 2462, RSSI: -81},
		{SSID: "Office", Security: "unsupported", Frequency: 2432, RSSI: -98},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("scan = %#v, want %#v", got, want)
	}
}

func TestWifiUplinkConnectArgs(t *testing.T) {
	for _, tt := range []struct {
		input map[string]any
		want  []string
	}{
		{map[string]any{"ssid": "Guest", "security": "open"}, []string{"connect-network", "Guest", "open"}},
		{map[string]any{"ssid": "本地 AP", "security": "wpa2", "passphrase": "secure-key"},
			[]string{"connect-network", "本地 AP", "wpa2", "secure-key"}},
		{map[string]any{"ssid": "x", "security": "wpa3", "passphrase": "short"}, nil},
		{map[string]any{"ssid": "x", "security": "eap"}, nil},
	} {
		got, err := wifiConnectArgs(tt.input)
		if !reflect.DeepEqual(got, tt.want) || (err == nil) != (tt.want != nil) {
			t.Fatalf("args = %#v, error = %v, want %#v", got, err, tt.want)
		}
	}
}

func TestSupplicantNetworksDecodesAndDeduplicatesResults(t *testing.T) {
	scan := "bssid / frequency / signal level / flags / ssid\n" +
		"5c:00:00:00:00:01\t2412\t-80\t[WPA2-PSK-CCMP][ESS]\tHome\n" +
		"5c:00:00:00:00:02\t5200\t-42\t[WPA2-PSK-CCMP][ESS]\tHome\n" +
		"5c:00:00:00:00:03\t2437\t-59\t[ESS]\t" + `\xe5\xae\xa2\xe4\xba\xba`
	want := []availableWifi{{"Home", "wpa2", 5200, -42}, {"客人", "open", 2437, -59}}
	if got := supplicantNetworks(scan); !reflect.DeepEqual(got, want) {
		t.Fatalf("supplicant scan = %#v, want %#v", got, want)
	}
}
func TestSavedNetworksKeepOneEntryPerAndroidProfile(t *testing.T) {
	out := "Network Id      SSID                         Security type\n" +
		"0               Home network                 wpa2-psk\n" +
		"0               Home network                 wpa3-sae\n" +
		"1               Guest network                open\n"
	profiles := savedNetworks(out)
	if len(profiles) != 2 || profiles[0] != (savedNetwork{"0", "Home network", "wpa3"}) || profiles[1].ID != "1" {
		t.Fatalf("unexpected profile listing: %#v", profiles)
	}
}
