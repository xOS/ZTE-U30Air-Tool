package app

import (
	"net/netip"
	"path/filepath"
	"strings"
	"testing"

	"local/zte-u30air-tool/internal/statefile"
)

func TestSideStoreLoopbackOnlyReflectsTheSourceClient(t *testing.T) {
	ip := netip.MustParseAddr(defaultSideStoreIP)
	plan := sideStorePlan{zteLAN, netip.MustParsePrefix("192.168.0.1/24"), ip}
	if err := plan.validate(); err != nil {
		t.Fatal(err)
	}
	tables := plan.tables()
	rules := tables[2].rules
	if len(rules) != 253 || rules[0] != "-i br0 -s 192.168.0.2/32 -d 10.7.0.1/32 -j DNAT --to-destination 192.168.0.2" ||
		rules[len(rules)-1] != "-i br0 -s 192.168.0.254/32 -d 10.7.0.1/32 -j DNAT --to-destination 192.168.0.254" {
		t.Fatalf("unexpected client NAT rules: %d", len(rules))
	}
	if !strings.Contains(tables[0].rules[0], "-i br0 -o br0") ||
		!strings.Contains(tables[1].rules[0], "--ctorigdst 10.7.0.1/32 -j SNAT --to-source 192.168.0.1") {
		t.Fatalf("unexpected forwarding or reverse NAT: %v", tables[:2])
	}
	plan.ip = netip.MustParseAddr("192.168.0.30")
	if plan.validate() == nil {
		t.Fatal("overlapping IP accepted")
	}
	for _, bad := range []string{"8.8.8.8", "::1", "127.0.0.1", "10.7.0.1/24"} {
		if _, err := sideStoreAddress(bad); err == nil {
			t.Fatalf("invalid address accepted: %s", bad)
		}
	}
	off := (sideStorePlan{}).tables()
	if off[0].hook != "PREROUTING" || len(off[0].rules)+len(off[1].rules)+len(off[2].rules) != 0 {
		t.Fatalf("unexpected disable sequence: %v", off)
	}
}

func TestSideStoreBootDefaultsAndRestore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "loopback.json")
	var fresh sideStoreLoopback
	fresh.init(path)
	if fresh.readError != nil || fresh.enabled || !fresh.config.AutoStart || fresh.config.IP.String() != defaultSideStoreIP {
		t.Fatalf("unexpected defaults: %+v", fresh.config)
	}
	for _, boot := range []bool{true, false} {
		config := sideStoreConfig{true, boot, netip.MustParseAddr("172.30.253.249")}
		if err := statefile.SaveJSON(path, config); err != nil {
			t.Fatal(err)
		}
		var restored sideStoreLoopback
		restored.init(path)
		if restored.readError != nil || restored.enabled != boot || restored.config != config {
			t.Fatalf("unexpected restored configuration: %+v", restored.config)
		}
	}
}
