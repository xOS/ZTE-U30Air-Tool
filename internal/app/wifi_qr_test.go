package app

import "testing"

func TestHotspotQRContent(t *testing.T) {
	cases := []struct{ config, want string }{
		{"ssid=Home\nwpa=0", "WIFI:T:nopass;S:Home;;"},
		{"ssid2=486f6d653b57694669\nwpa=2\nwpa_key_mgmt=WPA-PSK SAE\nwpa_passphrase=a;b:c,d\\e\"\nignore_broadcast_ssid=1",
			`WIFI:T:WPA;S:Home\;WiFi;P:a\;b\:c\,d\\e\";H:true;;`},
		{"ssid=Office\nwpa=2\nwpa_key_mgmt=SAE\nsae_password=demo-secret", "WIFI:T:SAE;S:Office;P:demo-secret;;"},
	}
	for _, test := range cases {
		if _, got, err := hotspotQRContent("interface=ap0\n" + test.config); err != nil || got != test.want {
			t.Fatalf("QR = %q, %v; want %q", got, err, test.want)
		}
	}
	if _, _, err := hotspotQRContent("interface=ap0\nssid=Enterprise\nwpa=2\nwpa_key_mgmt=WPA-EAP"); err == nil {
		t.Fatal("unsupported encryption was assigned a QR code")
	}
}
