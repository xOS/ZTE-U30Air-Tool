package app

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestFirewallRulesScope(t *testing.T) {
	network := firewallNetwork{
		gateway: netip.MustParsePrefix("192.168.0.1/24"),
		wan:     []firewallLink{{"sipa_eth0", netip.MustParseAddr("198.19.0.1")}},
	}
	config := firewallConfig{
		Enabled: true,
		IP:      []firewallIPRule{{Destination: "2001:db8::1"}},
		Ports:   []firewallPort{{"tcp", 62088, "192.168.0.2", 61234}},
		DMZ:     "192.168.0.3",
	}
	if err := config.normalize(network); err != nil {
		t.Fatal(err)
	}
	tables := firewallRules(config, network)
	if len(tables[1].rules) != 1 || !strings.Contains(tables[1].rules[0], "-i br0 ! -o br0 -d 2001:db8::1/128") {
		t.Fatalf("IPv6 filtering lost LAN scope: %v", tables[1].rules)
	}
	nat := strings.Join(tables[2].rules, "\n")
	if !strings.HasPrefix(nat, "-i sipa_eth0 -d 198.19.0.1/32 -p tcp --dport 62088 -j DNAT --to-destination 192.168.0.2:61234") ||
		!strings.Contains(nat, "--dport 8899 -j RETURN") || !strings.Contains(nat, "-p udp -j DNAT --to-destination 192.168.0.3") {
		t.Fatalf("inbound scope or DMZ exclusions lost: %s", nat)
	}
	config.Ports[0].External = 5555
	if err := config.normalize(network); err == nil {
		t.Fatal("reserved ADB port was accepted")
	}
	if network.lanHost(netip.MustParseAddr("192.168.0.255")) {
		t.Fatal("broadcast address was accepted as a LAN target")
	}
}

func TestFirewallCleanupOnlyTouchesItsChain(t *testing.T) {
	table := firewallRules(firewallConfig{}, firewallNetwork{})[0]
	existing := "-P FORWARD ACCEPT\n-N fw_FORWARD\n-N ZTU30_FILTER\n-A FORWARD -j fw_FORWARD\n-A FORWARD -j ZTU30_FILTER\n"
	script := table.script(existing)
	expected := "*filter\n-D FORWARD -j ZTU30_FILTER\n-F ZTU30_FILTER\n-X ZTU30_FILTER\nCOMMIT\n"
	if script != expected {
		t.Fatalf("unexpected cleanup script %q", script)
	}
}

func TestUPnPLeaseScope(t *testing.T) {
	n := firewallNetwork{gateway: netip.MustParsePrefix("192.168.0.1/24")}
	now := time.Now()
	static := firewallPort{Protocol: "tcp", External: 62000, IP: "192.168.0.8", Internal: 62000}
	c := firewallConfig{Enabled: true, UPnP: true, Ports: []firewallPort{static}}
	valid := upnpLease{firewallPort: firewallPort{Protocol: "udp", External: 62001, IP: "192.168.0.5", Internal: 62001}, Expires: now.Add(time.Minute)}
	rows := []upnpLease{valid, {firewallPort: static}, {firewallPort: valid.firewallPort, Expires: now.Add(-time.Minute)}}
	checked := c.validUPnPLeases(rows, n, now)
	if len(checked) != 1 || checked[0] != valid {
		t.Fatalf("unexpected effective leases %v", checked)
	}
	if merged := c.withUPnPLeases(checked); len(merged.Ports) != 2 || len(c.Ports) != 1 || merged.Ports[0] != static {
		t.Fatal("UPnP changed configured static rules")
	}
}

func TestUPnPControlRejectsExternalAndReboundRequests(t *testing.T) {
	f := firewallSettings{}
	handler := f.upnpHandler(nil, netip.MustParsePrefix("192.168.0.1/24"), "192.168.0.1:49154", upnpIDs("fixture"))
	for _, pair := range [][2]string{{"192.168.0.8:42000", "other.example:49154"}, {"198.51.100.8:42000", "192.168.0.1:49154"}} {
		r := httptest.NewRequest(http.MethodGet, "/root.xml", nil)
		r.RemoteAddr, r.Host = pair[0], pair[1]
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != http.StatusForbidden {
			t.Fatalf("expected request to be denied, got %d", w.Code)
		}
	}
	r := httptest.NewRequest(http.MethodGet, "/root.xml", nil)
	r.RemoteAddr, r.Host = "192.168.0.8:42000", "192.168.0.1:49154"
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), wanIPService) {
		t.Fatal("LAN clients could not read the gateway description")
	}
}
