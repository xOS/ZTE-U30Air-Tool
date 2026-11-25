package app

import "testing"

func TestBootDHCPGatewayPrefersSavedMiFiGateway(t *testing.T) {
	if got := bootDHCPGateway("192.168.43.1/24", "192.168.5.1"); got != "192.168.5.1/24" {
		t.Fatalf("boot gateway = %q", got)
	}
	if got := bootDHCPGateway("192.168.5.1/25", "192.168.5.1"); got != "192.168.5.1/25" {
		t.Fatalf("live prefix = %q", got)
	}
}

func TestHotspotDHCPRange(t *testing.T) {
	for _, tc := range []struct {
		name, gateway, first, last, lease, want string
	}{
		{"factory pool", "192.168.5.1/24", "192.168.5.2", "192.168.5.254", "43200", "dhcp-range=192.168.5.2,192.168.5.254,255.255.255.0,43200s"},
		{"changed subnet", "192.168.8.1/24", "192.168.5.2", "192.168.5.254", "3600", "dhcp-range=192.168.8.2,192.168.8.254,255.255.255.0,3600s"},
		{"gateway inside fallback", "192.168.8.10/25", "", "", "", "dhcp-range=192.168.8.1,192.168.8.9,255.255.255.128,3600s\ndhcp-range=192.168.8.11,192.168.8.126,255.255.255.128,3600s"},
		{"broadcast gateway", "192.168.5.255/24", "", "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := hotspotDHCPRange(tc.gateway, tc.first, tc.last, tc.lease)
			if got != tc.want || (tc.want == "") != (err != nil) {
				t.Fatalf("range = %q, error = %v", got, err)
			}
		})
	}
}
