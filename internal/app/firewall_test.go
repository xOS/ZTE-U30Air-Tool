package app

import (
	"net/netip"
	"strings"
	"testing"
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
