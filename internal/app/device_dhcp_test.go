package app

import (
	"context"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"local/zte-u30air-tool/internal/statefile"
)

func TestBootDHCPGatewayPrefersSavedMiFiGateway(t *testing.T) {
	if got := bootDHCPGateway("192.168.43.1/24", "192.168.5.1"); got != "192.168.5.1/24" {
		t.Fatalf("boot gateway = %q", got)
	}
	if got := bootDHCPGateway("192.168.5.1/25", "192.168.5.1"); got != "192.168.5.1/25" {
		t.Fatalf("live prefix = %q", got)
	}
}

func TestNativeHotspotDHCPRequiresVerifiedPoolAndPersistedSwitch(t *testing.T) {
	settings := nativeDHCPSettings{Previous: "null", Gateway: "192.168.0.1", Mask: "255.255.255.0",
		Start: "192.168.0.100", End: "192.168.0.150", Lease: "86400"}
	if result, err := settings.rangeConfig(); err != nil || result != "dhcp-range=192.168.0.100,192.168.0.150,255.255.255.0,86400s" {
		t.Fatalf("confirmed pool was not preserved: %v (%v)", result, err)
	}
	settings.End = "192.168.49.150"
	if _, err := settings.rangeConfig(); err == nil {
		t.Fatal("a stale address pool should not replace the Android DHCP server")
	}
	if !persistedNativeDHCP([]byte(`<settings><setting name="connectivity/tether_enable_legacy_dhcp_server" value="true"/></settings>`)) ||
		persistedNativeDHCP([]byte(`<settings><setting name="connectivity/tether_enable_legacy_dhcp_server" value="false"/></settings>`)) {
		t.Fatal("incorrect persisted DeviceConfig state")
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

func TestPrepareZTEDHCPUsesSavedGatewayAndLeaseHours(t *testing.T) {
	props := map[string]string{"sGateway": "192.168.8.1", "sSubnetMask": "255.255.255.0", "DHCPLeaseTime": "4",
		"sStartIP": "192.168.8.10", "sEndIP": "192.168.8.96"}
	run := func(_ context.Context, _ string, args ...string) ([]byte, error) {
		return []byte(props[args[0][len("persist.sys.tetherconfig."):]]), nil
	}
	path := filepath.Join(t.TempDir(), "pool.conf")
	if err := prepareZTEDHCP(t.Context(), run, path); err != nil {
		t.Fatal(err)
	}
	if value := statefile.ReadText(path); value != "dhcp-range=192.168.8.10,192.168.8.96,255.255.255.0,14400s" {
		t.Fatalf("unexpected pool: %q", value)
	}
}

func TestZTEConnectedDevicesManualIPv4UsesActiveBridge(t *testing.T) {
	addr, subnet, err := net.ParseCIDR("192.168.0.1/24")
	if err != nil {
		t.Fatal(err)
	}
	subnet.IP = addr.To4()
	settings := zteStaticIPv4Settings(object{"dhcp_start": "192.168.0.2", "dhcp_end": "192.168.0.253"}, subnet)
	if settings["gateway"] != "192.168.0.1" || settings["dns"] != settings["gateway"] ||
		settings["mask"] != "255.255.255.0" || settings["poolEnd"] != "192.168.0.253" {
		t.Fatalf("unexpected manual configuration: %v", settings)
	}
	settings = zteStaticIPv4Settings(object{"dhcp_start": "192.168.43.2", "dhcp_end": "192.168.43.253"}, subnet)
	if settings["poolStart"] != nil || settings["poolEnd"] != nil {
		t.Fatalf("stale pool exposed: %v", settings)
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

func TestClearUnusedReservationsKeepsOnlineAndNamedDevices(t *testing.T) {
	prefs := map[string]clientPreference{
		"online":      {Name: "在线设备", FixedIP: "192.168.0.10"},
		"unresolved":  {FixedIP: "192.168.0.14"},
		"different":   {Name: "正在使用另一地址", FixedIP: "192.168.0.15"},
		"ip-in-use":   {Name: "地址仍在用", FixedIP: "192.168.0.11"},
		"offline":     {Name: "离线设备", FixedIP: "192.168.0.12"},
		"unnamed":     {FixedIP: "192.168.0.13"},
		"already-dyn": {Name: "自动分配"},
	}
	released := clearUnusedReservations(prefs,
		map[string]bool{"online": true, "unresolved": true, "different": true},
		map[string]bool{"online": true, "different": true}, map[string]bool{"192.168.0.10": true, "192.168.0.11": true})
	if len(released) != 3 || len(prefs) != 6 ||
		prefs["offline"] != (clientPreference{Name: "离线设备"}) || prefs["unnamed"] != (clientPreference{}) ||
		prefs["different"] != (clientPreference{Name: "正在使用另一地址"}) || prefs["unresolved"].FixedIP == "" ||
		prefs["online"].FixedIP == "" || prefs["ip-in-use"].FixedIP == "" || prefs["already-dyn"].Name != "自动分配" {
		t.Fatalf("unexpected release result: %v, %v", released, prefs)
	}
}

func TestZTEOnlineClientAddressesUseBridgeAndLiveLeases(t *testing.T) {
	const first, second, third = "02:00:00:00:00:01", "02:00:00:00:00:02", "02:00:00:00:00:03"
	neighbors := parseNeighborIPs("192.168.0.20 dev br0 lladdr " + first + " REACHABLE\n" +
		"192.168.0.22 lladdr " + first + " STALE\n" +
		"192.168.0.23 lladdr " + second + " FAILED\n" +
		"192.168.49.10 lladdr " + third + " REACHABLE")
	leases := parseHotspotLeases("1200 "+first+" 192.168.0.22 Tablet *\n"+
		"1300 "+second+" 192.168.0.24 * *\n"+
		"1000 "+third+" 192.168.0.25 old *", 1000)
	subnet := &net.IPNet{IP: net.IPv4(192, 168, 0, 1).To4(), Mask: net.CIDRMask(24, 32)}
	rows := []any{object{"mac": first}, object{"mac": second}, object{"mac": third, "ip": "0.0.0.0"}}
	applyHotspotClientIPs(rows, subnet, neighbors, leases)
	for index, address := range []string{"192.168.0.20", "192.168.0.24", ""} {
		row := asObject(rows[index])
		if row["ip"] != address || row["ipv4"] != address {
			t.Fatalf("client %d address = %v, want %q", index, row, address)
		}
	}
}
